package commands

import (
	"bytes"
	"cmp"
	"context"
	"errors"
	"io"
	"log/slog"
	"net/http"
	"slices"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/go-telegram/bot"
	"github.com/go-telegram/bot/models"

	"github.com/INKCR0W/yabot/internal/platform/i18n"
	"github.com/INKCR0W/yabot/internal/platform/sender"
	"github.com/INKCR0W/yabot/internal/platform/store"
	"github.com/INKCR0W/yabot/internal/platform/telegram"
	"github.com/INKCR0W/yabot/internal/tenant/authz"
	"github.com/INKCR0W/yabot/internal/tenant/chats"
	"github.com/INKCR0W/yabot/internal/tenant/moderation"
	"github.com/INKCR0W/yabot/internal/tenant/peerlist"
)

const (
	moderationChatID   int64  = -10098
	moderationActorID  int64  = 41
	moderationBotID    int64  = 42
	moderationTargetID int64  = 43
	moderationEpoch    uint64 = 7

	ownerResponse       = `{"ok":true,"result":{"status":"creator","user":{"id":41},"is_anonymous":false}}`
	restrictingAdmin    = `{"ok":true,"result":{"status":"administrator","user":{"id":41},"can_restrict_members":true}}`
	nonRestrictingAdmin = `{"ok":true,"result":{"status":"administrator","user":{"id":41},"can_restrict_members":false}}`
	ordinaryMember      = `{"ok":true,"result":{"status":"member","user":{"id":41}}}`
	migration           = `{"ok":false,"error_code":400,"description":"Bad Request: group chat was upgraded to a supergroup chat","parameters":{"migrate_to_chat_id":-10012345}}`
	missingMember       = `{"ok":false,"error_code":400,"description":"Bad Request: user not found"}`
	unavailableMember   = `{"ok":false,"error_code":502,"description":"Bad Gateway"}`
)

func TestCommandAccess(t *testing.T) {
	for _, access := range []string{"admins", "owner"} {
		for _, tc := range []struct {
			name, actorBody                     string
			isOwner, whitelisted, admins, owner bool
			adminsQueries, ownerQueries         int
		}{
			{name: "owner", actorBody: ownerResponse, isOwner: true, admins: true, owner: true, adminsQueries: 1, ownerQueries: 1},
			{name: "owner lookup fails", actorBody: unavailableMember, isOwner: true, adminsQueries: 1, ownerQueries: 1},
			{name: "former owner", actorBody: ordinaryMember, isOwner: true, adminsQueries: 1, ownerQueries: 1},
			{name: "former owner can still restrict members", actorBody: restrictingAdmin, isOwner: true, admins: true, adminsQueries: 1, ownerQueries: 1},
			{name: "administrator can restrict members", actorBody: restrictingAdmin, admins: true, adminsQueries: 1},
			{name: "administrator cannot restrict members", actorBody: nonRestrictingAdmin, adminsQueries: 1},
			{name: "whitelisted ordinary member", actorBody: ordinaryMember, whitelisted: true, admins: true, owner: true},
			{name: "ordinary member", actorBody: ordinaryMember, adminsQueries: 1},
			{name: "other user lookup fails", actorBody: unavailableMember, adminsQueries: 1},
		} {
			t.Run(access+"/"+tc.name, func(t *testing.T) {
				f := newModerationFixture(t)
				f.access = access
				f.operator = tc.whitelisted
				f.actorResponse = tc.actorBody
				if !tc.isOwner {
					f.snapshot.OwnerID = moderationActorID + 10
				}
				wantAllowed, wantQueries := tc.admins, tc.adminsQueries
				if access == "owner" {
					wantAllowed, wantQueries = tc.owner, tc.ownerQueries
				}
				if _, allowed := f.commands.authorize(t.Context(), moderationChatID, moderationActorID, moderationEpoch); allowed != wantAllowed {
					t.Errorf("allowed = %t, want %t", allowed, wantAllowed)
				}
				if len(f.calls) != wantQueries {
					t.Fatalf("Telegram calls = %v, want %d member lookups", f.calls, wantQueries)
				}
				for _, call := range f.calls {
					if call.method != "getChatMember" || call.UserID != moderationActorID || call.ChatID != moderationChatID {
						t.Errorf("Telegram request = %+v, want actor lookup", call)
					}
				}
			})
		}
	}
}

func TestCommandAccessRequiresCurrentGroupAndLiveContext(t *testing.T) {
	for _, tc := range []struct {
		name   string
		change func(*moderationFixture)
		cancel bool
	}{
		{name: "missing group", change: func(f *moderationFixture) { f.snapshot.State = chats.NoRecord }},
		{name: "onboarding", change: func(f *moderationFixture) { f.snapshot.State = chats.Onboarding }},
		{name: "removed group", change: func(f *moderationFixture) { f.snapshot.State = chats.Removed }},
		{name: "different generation", change: func(f *moderationFixture) { f.snapshot.MemberEpoch++ }},
		{name: "canceled", cancel: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := newModerationFixture(t)
			f.operator = true
			if tc.change != nil {
				tc.change(f)
			}
			ctx, cancel := context.WithCancel(t.Context())
			defer cancel()
			if tc.cancel {
				cancel()
			}
			if _, allowed := f.commands.authorize(ctx, moderationChatID, moderationActorID, moderationEpoch); allowed || len(f.calls) != 0 {
				t.Errorf("allowed = %t, Telegram calls = %v, want rejection before lookup", allowed, f.calls)
			}
		})
	}
}

func TestNonOwnerAdministratorChangesBlacklist(t *testing.T) {
	for _, state := range []chats.ChatState{chats.Active, chats.Degraded} {
		t.Run(string(state), func(t *testing.T) {
			f := newModerationFixture(t)
			f.snapshot.State = state
			f.snapshot.OwnerID = moderationActorID + 10
			f.actorResponse = restrictingAdmin
			for _, tc := range []struct {
				name   commandName
				listed bool
			}{{banCommand, true}, {unbanCommand, false}} {
				message := messageCommand{
					name: tc.name, chatID: moderationChatID, chatType: models.ChatTypeSupergroup,
					userID: moderationActorID, replyID: moderationTargetID, messageID: 5,
				}
				if got := f.commands.process(t.Context(), message, moderationEpoch); got != "ok" || f.blacklisted != tc.listed {
					t.Errorf("%s outcome = %q, listed = %t, want ok and %t", tc.name, got, f.blacklisted, tc.listed)
				}
			}
		})
	}
}

func TestDeniedCommandIgnoresInvalidTarget(t *testing.T) {
	f := newModerationFixture(t)
	f.access = "owner"
	f.snapshot.OwnerID++
	message := messageCommand{
		name: banCommand, chatID: moderationChatID, chatType: models.ChatTypeSupergroup,
		userID: moderationActorID, args: "invalid", messageID: 5,
	}
	if got := f.commands.process(t.Context(), message, moderationEpoch); got != "denied" {
		t.Errorf("command outcome = %q, want denied", got)
	}
	if len(f.events) != 0 || f.logs.Len() != 0 {
		t.Errorf("denied command produced operations %v and log %q", f.events, f.logs.String())
	}
}

func TestCommandUsesOwnerSnapshotFromBeforeMemberLookup(t *testing.T) {
	for _, access := range []string{"admins", "owner"} {
		t.Run(access, func(t *testing.T) {
			f := newModerationFixture(t)
			f.access = access
			f.blacklisted = true
			f.onActorLookup = func() { f.snapshot.OwnerID++ }
			message := messageCommand{
				name: unbanCommand, chatID: moderationChatID, chatType: models.ChatTypeSupergroup,
				userID: moderationActorID, replyID: moderationTargetID, messageID: 5,
			}
			if got := f.commands.process(t.Context(), message, moderationEpoch); got != "denied" {
				t.Errorf("command outcome = %q after owner transfer, want denied", got)
			}
			if !f.blacklisted {
				t.Error("previous owner removed the blacklist entry")
			}
			for _, request := range f.requests {
				if request.Method != "getChatMember" {
					t.Errorf("unexpected Telegram request %s after owner transfer", request.Method)
				}
			}
		})
	}
}

func TestCommandsRecheckAuthorizationAtWrite(t *testing.T) {
	for _, name := range []commandName{banCommand, unbanCommand} {
		for _, tc := range []struct {
			name   string
			setup  func(*moderationFixture)
			change func(*moderationFixture)
		}{
			{name: "generation", change: func(f *moderationFixture) { f.snapshot.MemberEpoch++ }},
			{name: "group state", change: func(f *moderationFixture) { f.snapshot.State = chats.Removed }},
			{name: "access set to owner", change: func(f *moderationFixture) { f.access = "owner" }},
			{
				name:   "operator removed",
				setup:  func(f *moderationFixture) { f.operator = true },
				change: func(f *moderationFixture) { f.operator = false },
			},
			{
				name:   "owner replaced in admins mode",
				change: func(f *moderationFixture) { f.snapshot.OwnerID++ },
			},
			{
				name:   "owner replaced in owner mode",
				setup:  func(f *moderationFixture) { f.access = "owner" },
				change: func(f *moderationFixture) { f.snapshot.OwnerID++ },
			},
		} {
			t.Run(string(name)+"/"+tc.name, func(t *testing.T) {
				f := newModerationFixture(t)
				wasListed := name == unbanCommand
				f.blacklisted = wasListed
				if tc.setup != nil {
					tc.setup(f)
				}
				f.beforeWrite = func() { tc.change(f) }
				ctx, cancel := context.WithTimeout(t.Context(), 30*time.Second)
				defer cancel()
				message := messageCommand{
					name: name, chatID: moderationChatID, chatType: models.ChatTypeSupergroup,
					userID: moderationActorID, replyID: moderationTargetID, messageID: 5,
				}
				if got := f.commands.process(ctx, message, moderationEpoch); got != "denied" {
					t.Errorf("command outcome = %q, want denied", got)
				}
				if f.writes != 1 || f.blacklisted != wasListed {
					t.Errorf("list after write precondition: attempts = %d, listed = %t, want one attempt and listed = %t",
						f.writes, f.blacklisted, wasListed)
				}
				for _, request := range f.requests {
					if request.Method != "getChatMember" {
						t.Errorf("unexpected Telegram request %s after stale authorization", request.Method)
					}
				}
				if f.logs.Len() != 0 {
					t.Errorf("stale authorization logged %q", f.logs.String())
				}
			})
		}
	}
}

func TestBanExecution(t *testing.T) {
	const (
		absentMember    = `{"ok":true,"result":{"status":"left","user":{"id":43}}}`
		kickedMember    = `{"ok":true,"result":{"status":"kicked","user":{"id":43}}}`
		permissionError = `{"ok":false,"error_code":400,"description":"Bad Request: CHAT_ADMIN_REQUIRED"}`
	)
	for _, tc := range []struct {
		name       string
		target     int64
		memberBody string
		kickBody   string
		basicGroup bool
		writeError error
		enqueueErr error
		want       commandResult
		events     []string
		listed     bool
	}{
		{name: "bot itself", target: moderationBotID, want: resultUsage},
		{name: "zero", want: resultUsage},
		{name: "negative", target: -1, want: resultUsage},
		{name: "out of range", target: 1 << 52, want: resultUsage},
		{name: "group owner", target: moderationTargetID, memberBody: ownerResponse, want: resultTargetAdmin, events: []string{"getChatMember"}},
		{name: "other administrator", target: moderationTargetID, memberBody: nonRestrictingAdmin, want: resultTargetAdmin, events: []string{"getChatMember"}},
		{name: "lookup unavailable", target: moderationTargetID, memberBody: unavailableMember, want: resultUnavailable, events: []string{"getChatMember"}},
		{name: "supergroup member", target: moderationTargetID, want: resultBanRemoved, events: []string{"getChatMember", "add", "unbanChatMember"}, listed: true},
		{name: "basic group member", target: moderationTargetID, basicGroup: true, want: resultBanRemoved, events: []string{"getChatMember", "add", "banChatMember"}, listed: true},
		{name: "absent with largest usable ID", target: 1<<52 - 1, memberBody: absentMember, want: resultBanAbsent, events: []string{"getChatMember", "add"}, listed: true},
		{name: "unknown user", target: moderationTargetID, memberBody: missingMember, want: resultBanAbsent, events: []string{"getChatMember", "add"}, listed: true},
		{name: "manually banned", target: moderationTargetID, memberBody: kickedMember, want: resultBanAbsent, events: []string{"getChatMember", "add"}, listed: true},
		{name: "user missing when kicking", target: moderationTargetID, kickBody: missingMember, want: resultBanAbsent, events: []string{"getChatMember", "add", "unbanChatMember"}, listed: true},
		{name: "missing ban permission", target: moderationTargetID, kickBody: permissionError, want: resultBanNoPermission, events: []string{"getChatMember", "add", "unbanChatMember"}, listed: true},
		{name: "migrated chat", target: moderationTargetID, kickBody: migration, want: resultBanNotRemoved, events: []string{"getChatMember", "add", "unbanChatMember"}, listed: true},
		{name: "migrated basic group", target: moderationTargetID, basicGroup: true, kickBody: migration, want: resultBanNotRemoved, events: []string{"getChatMember", "add", "banChatMember"}, listed: true},
		{name: "sender rejects kick", target: moderationTargetID, enqueueErr: sender.ErrBusy, want: resultBanNotRemoved, events: []string{"getChatMember", "add", "unbanChatMember"}, listed: true},
		{name: "list full", target: moderationTargetID, writeError: &store.OpError{Err: peerlist.ErrFull}, want: resultFull, events: []string{"getChatMember", "add"}},
		{name: "stale write", target: moderationTargetID, writeError: &store.OpError{Err: peerlist.ErrStale}, want: resultDenied, events: []string{"getChatMember", "add"}},
		{name: "write queue full", target: moderationTargetID, writeError: store.ErrBusy, want: resultUnavailable, events: []string{"getChatMember", "add"}},
		{name: "write fails", target: moderationTargetID, writeError: errors.New("private write failure"), want: resultUnavailable, events: []string{"getChatMember", "add"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := newModerationFixture(t)
			f.operator = true
			f.writeError, f.kickEnqueueErr = tc.writeError, tc.enqueueErr
			if tc.memberBody != "" {
				f.targetResponse = tc.memberBody
			}
			if tc.kickBody != "" {
				f.kickResponse = tc.kickBody
			}
			if tc.basicGroup {
				f.snapshot.Type = models.ChatTypeGroup
			}
			now := time.Now()
			f.commands.deps.Now = func() time.Time { return now }
			deadline := now.Add(3 * time.Second)
			ctx, cancel := context.WithDeadline(t.Context(), deadline)
			defer cancel()
			basis, ok := f.commands.authorize(ctx, moderationChatID, moderationActorID, moderationEpoch)
			if !ok {
				t.Fatal("whitelisted actor was denied")
			}
			if got := f.commands.execBan(ctx, basis, f.snapshot.Type, tc.target); got != tc.want {
				t.Errorf("ban result = %q, want %q", got, tc.want)
			}
			if f.blacklisted != tc.listed || !slices.Equal(f.events, tc.events) {
				t.Errorf("listed = %t, operations = %v, want %t and %v", f.blacklisted, f.events, tc.listed, tc.events)
			}
			if declined := slices.Equal(f.declined, [][2]int64{{moderationChatID, tc.target}}); declined != tc.listed {
				t.Errorf("declined applications = %v, want the target only if listed", f.declined)
			}
			if migrated := tc.kickBody == migration; (len(f.migrations) == 1) != migrated ||
				migrated && f.migrations[0] != [2]int64{moderationChatID, -10012345} {
				t.Errorf("migration reports = %v", f.migrations)
			}
			for _, request := range f.requests {
				if request.Method == "getChatMember" {
					continue
				}
				if request.Class != sender.Interactive || !request.NoRetry || !request.Deadline.Equal(deadline) {
					t.Errorf("kick request = %+v, want interactive, no retry and deadline %v", request, deadline)
				}
			}
			for _, call := range f.calls {
				if call.UserID != tc.target || call.ChatID != moderationChatID ||
					call.RevokeMessages || call.OnlyIfBanned {
					t.Errorf("Telegram payload = %+v for target %d", call, tc.target)
				}
			}
			if tc.listed {
				if f.listTarget != tc.target {
					t.Errorf("changed target = %d, want %d", f.listTarget, tc.target)
				}
				f.checkNoPeerLog(t, tc.target)
			}
			if tc.name == "write queue full" && !strings.Contains(f.logs.String(), `"level":"INFO"`) {
				t.Errorf("unexpected backpressure log = %q", f.logs.String())
			}
			if tc.name == "write fails" && (!strings.Contains(f.logs.String(), `"level":"ERROR"`) ||
				strings.Contains(f.logs.String(), tc.writeError.Error())) {
				t.Errorf("unexpected write error log = %q", f.logs.String())
			}
		})
	}
}

func TestUnbanExecution(t *testing.T) {
	for _, tc := range []struct {
		name   string
		target int64
		listed bool
		err    error
		want   commandResult
		writes int
	}{
		{name: "present in list", target: moderationTargetID, listed: true, want: resultUnbanRemoved, writes: 1},
		{name: "not listed", target: moderationTargetID, want: resultNotListed, writes: 1},
		{name: "stale", target: moderationTargetID, listed: true, err: &store.OpError{Err: peerlist.ErrStale}, want: resultDenied, writes: 1},
		{name: "write fails", target: moderationTargetID, listed: true, err: errors.New("write failed"), want: resultUnavailable, writes: 1},
		{name: "bot itself", target: moderationBotID, want: resultUsage},
		{name: "too large", target: 1 << 52, want: resultUsage},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := newModerationFixture(t)
			f.operator = true
			f.blacklisted, f.writeError = tc.listed, tc.err
			basis, ok := f.commands.authorize(t.Context(), moderationChatID, moderationActorID, moderationEpoch)
			if !ok {
				t.Fatal("whitelisted actor was denied")
			}
			if got := f.commands.execUnban(t.Context(), basis, tc.target); got != tc.want {
				t.Errorf("unban result = %q, want %q", got, tc.want)
			}
			if len(f.requests) != 0 || f.writes != tc.writes || f.blacklisted != (tc.listed && tc.err != nil) {
				t.Errorf("Telegram requests = %v, writes = %d, listed = %t", f.requests, f.writes, f.blacklisted)
			}
			if tc.want == resultUnbanRemoved {
				f.checkNoPeerLog(t, tc.target)
			}
		})
	}
}

type moderationCall struct {
	method         string
	ChatID         int64
	UserID         int64
	OnlyIfBanned   bool
	RevokeMessages bool
}

type moderationFixture struct {
	t                             *testing.T
	commands                      *Commands
	bot                           *bot.Bot
	logs                          bytes.Buffer
	snapshot                      chats.ChatSnapshot
	access                        string
	operator, blacklisted         bool
	actorResponse, targetResponse string
	kickResponse, replyResponse   string
	onActorLookup                 func()
	beforeWrite                   func()
	writeError, kickEnqueueErr    error
	writes                        int
	listTarget                    int64
	events                        []string
	migrations, declined          [][2]int64
	requests                      []sender.Request
	calls                         []moderationCall
}

func newModerationFixture(t *testing.T) *moderationFixture {
	t.Helper()
	f := &moderationFixture{
		t: t, access: "admins", actorResponse: ownerResponse, targetResponse: ordinaryMember,
		kickResponse: `{"ok":true,"result":true}`,
		snapshot: chats.ChatSnapshot{
			ChatID: moderationChatID, OwnerID: moderationActorID, MemberEpoch: moderationEpoch,
			State: chats.Active, Type: models.ChatTypeSupergroup,
		},
	}
	var err error
	f.bot, err = bot.New("123:testing", bot.WithSkipGetMe(), bot.WithHTTPClient(time.Second, f))
	if err != nil {
		t.Fatal(err)
	}
	z, err := authz.New(authz.Deps{Chats: f, Reporter: f, Sender: f})
	if err != nil {
		t.Fatal(err)
	}
	catalog := i18n.New(i18n.Deps{})
	if err := catalog.Register("commands", translations); err != nil {
		t.Fatal(err)
	}
	bans, err := moderation.New(moderation.Deps{Authz: z, Lists: f, Chats: f, Sender: f, Now: func() time.Time { return f.commands.deps.Now() },
		DeclinePending: func(chatID, userID int64) { f.declined = append(f.declined, [2]int64{chatID, userID}) }})
	if err != nil {
		t.Fatal(err)
	}
	f.commands = &Commands{
		deps: Deps{
			Chats: f, Authz: z, Lists: f, Moderation: bans, Sender: f, Catalog: catalog,
			UserLanguage: func(int64) string { return "" },
			BotID:        moderationBotID,
			Now:          time.Now, Log: slog.New(slog.NewJSONHandler(&f.logs, nil)),
		},
		settings: f,
	}
	return f
}

func (f *moderationFixture) State(chatID int64) (chats.ChatSnapshot, bool) {
	return f.snapshot, chatID == moderationChatID && f.snapshot.State != chats.NoRecord
}

func (*moderationFixture) OwnedBy(int64) []chats.ChatRef { return nil }

func (*moderationFixture) ReportOwnerStale(int64) {}

func (f *moderationFixture) ReportMigrated(oldID, newID int64) {
	f.migrations = append(f.migrations, [2]int64{oldID, newID})
}

func (f *moderationFixture) Get(chatID int64) commandSettings {
	if chatID != moderationChatID {
		return commandSettings{}
	}
	return commandSettings{Enabled: true, Access: f.access}
}

func (f *moderationFixture) Operator(chatID, userID int64) bool {
	return chatID == moderationChatID && userID == moderationActorID && f.operator
}

func (f *moderationFixture) Add(_ context.Context, kind peerlist.Kind, chatID, target int64, valid func() bool) error {
	f.events = append(f.events, "add")
	if err := f.listWrite(kind, chatID, target, valid); err != nil {
		return err
	}
	f.blacklisted = true
	return nil
}

func (f *moderationFixture) Remove(_ context.Context, kind peerlist.Kind, chatID, target int64, valid func() bool) (bool, error) {
	f.events = append(f.events, "remove")
	if err := f.listWrite(kind, chatID, target, valid); err != nil {
		return false, err
	}
	wasListed := f.blacklisted
	f.blacklisted = false
	return wasListed, nil
}

func (f *moderationFixture) listWrite(kind peerlist.Kind, chatID, target int64, valid func() bool) error {
	f.writes++
	f.listTarget = target
	if kind != peerlist.Blacklist || chatID != moderationChatID {
		f.t.Errorf("wrong list changed: kind = %q, chat = %d", kind, chatID)
	}
	if f.beforeWrite != nil {
		f.beforeWrite()
	}
	if !valid() {
		return &store.OpError{Err: peerlist.ErrStale}
	}
	return f.writeError
}

// checkNoPeerLog asserts that a list change leaves the operator and target user IDs out of the logs.
func (f *moderationFixture) checkNoPeerLog(t *testing.T, target int64) {
	t.Helper()
	log := f.logs.String()
	for _, id := range []int64{moderationActorID, target} {
		if strings.Contains(log, strconv.FormatInt(id, 10)) {
			t.Errorf("log %q contains user ID %d", log, id)
		}
	}
}

func (f *moderationFixture) Enqueue(r sender.Request) error {
	f.requests = append(f.requests, r)
	f.events = append(f.events, r.Method)
	if (r.Method == "banChatMember" || r.Method == "unbanChatMember") && f.kickEnqueueErr != nil {
		return f.kickEnqueueErr
	}
	err := r.Do(f.t.Context(), f.bot)
	r.Done(sender.Result{Outcome: telegram.Classify(err), Err: err, Attempts: 1})
	return nil
}

func (f *moderationFixture) Do(r *http.Request) (*http.Response, error) {
	_, method, _ := strings.Cut(r.URL.Path, "/bot123:testing/")
	if err := r.ParseMultipartForm(1 << 20); err != nil {
		return nil, err
	}
	chatID, err := strconv.ParseInt(r.PostForm.Get("chat_id"), 10, 64)
	if err != nil {
		return nil, err
	}
	call := moderationCall{
		method: method, ChatID: chatID,
		OnlyIfBanned:   r.PostForm.Get("only_if_banned") == "true",
		RevokeMessages: r.PostForm.Get("revoke_messages") == "true",
	}
	if method != "sendMessage" {
		call.UserID, err = strconv.ParseInt(r.PostForm.Get("user_id"), 10, 64)
		if err != nil {
			return nil, err
		}
	}
	f.calls = append(f.calls, call)
	var response string
	switch method {
	case "getChatMember":
		response = f.targetResponse
		if call.UserID == moderationActorID {
			response = f.actorResponse
			if f.onActorLookup != nil {
				f.onActorLookup()
			}
		}
	case "banChatMember", "unbanChatMember":
		response = f.kickResponse
	case "sendMessage":
		response = cmp.Or(f.replyResponse, `{"ok":true,"result":{"message_id":1}}`)
	default:
		return nil, errors.New("unexpected Telegram method")
	}
	return &http.Response{StatusCode: http.StatusOK, Body: io.NopCloser(strings.NewReader(response))}, nil
}

func TestReplyReportsMigration(t *testing.T) {
	f := newModerationFixture(t)
	f.replyResponse = migration
	if f.commands.reply(t.Context(), messageCommand{chatID: moderationChatID}, "text", nil) {
		t.Error("reply to a migrated chat succeeded")
	}
	if want := [][2]int64{{moderationChatID, -10012345}}; !slices.Equal(f.migrations, want) {
		t.Errorf("migration reports = %v, want %v", f.migrations, want)
	}
}
