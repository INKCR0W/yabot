package console

import (
	"context"
	"encoding/base64"
	"encoding/binary"
	"errors"
	"fmt"
	"net/http"
	"path"
	"slices"
	"strings"
	"testing"
	"testing/synctest"
	"time"

	"github.com/go-telegram/bot"
	"github.com/go-telegram/bot/models"

	"github.com/INKCR0W/yabot/internal/platform/sender"
	"github.com/INKCR0W/yabot/internal/platform/store"
	"github.com/INKCR0W/yabot/internal/platform/telegram"
	"github.com/INKCR0W/yabot/internal/tenant/contract"
	"github.com/INKCR0W/yabot/internal/tenant/peerlist"
)

const applicantPath = detailPath + "/applicants/"

// applicantTransport answers getChatMember in the fixture chat and getChat for the user.
func applicantTransport(t *testing.T, member, chat memberReply) transportFunc {
	return func(r *http.Request) (*http.Response, error) {
		if err := r.ParseMultipartForm(1024); err != nil {
			return nil, err
		}
		var reply memberReply
		switch method := path.Base(r.URL.Path); {
		case method == "getChatMember" && r.FormValue("chat_id") == fmt.Sprint(fixtureChatID) && r.FormValue("user_id") == "5":
			reply = member
		case method == "getChat" && r.FormValue("chat_id") == "5":
			reply = chat
		default:
			t.Errorf("Telegram request = %s %v, want the applicant's membership or profile", method, r.Form)
			return nil, errors.New("unexpected request")
		}
		response := telegramTestResponse(reply.body)
		response.StatusCode = reply.status
		return response, nil
	}
}

// testFileID encodes a file_id the way the Bot API does: type and data center as little-endian 32-bit integers,
// more payload, zero bytes run-length encoded, then URL-safe base64 without padding.
func testFileID(dc uint32) string {
	payload := binary.LittleEndian.AppendUint32(nil, 2|1<<25)
	payload = binary.LittleEndian.AppendUint32(payload, dc)
	payload = append(payload, 0, 0, 0, 7, 9, 0, 4)
	var encoded []byte
	for i := 0; i < len(payload); i++ {
		if payload[i] != 0 {
			encoded = append(encoded, payload[i])
			continue
		}
		run := 0
		for i < len(payload) && payload[i] == 0 {
			run, i = run+1, i+1
		}
		i--
		encoded = append(encoded, 0, byte(run))
	}
	return base64.RawURLEncoding.EncodeToString(encoded)
}

var (
	applicantMember = memberReply{http.StatusOK, `{"ok":true,"result":{"status":"restricted","is_member":true,"until_date":1800003600,` +
		`"user":{"id":5,"is_bot":false,"first_name":"Ann","last_name":"Lee","username":"ann","language_code":"zh-hans","is_premium":true}}}`}
	applicantChat = memberReply{http.StatusOK, `{"ok":true,"result":{"id":5,"type":"private","first_name":"Ann","last_name":"Lee",` +
		`"username":"ann","active_usernames":["ann","ann_two"],"bio":"Private bio","birthdate":{"day":14,"month":3},` +
		`"personal_chat":{"id":-1001,"type":"channel","title":"Ann's notes","username":"ann_notes"},` +
		`"rating":{"level":0,"rating":10,"current_level_rating":0},` +
		`"photo":{"small_file_id":"x","small_file_unique_id":"y","big_file_id":"` + testFileID(4) + `","big_file_unique_id":"z"},` +
		`"accent_color_id":1,"max_reaction_count":11,"accepted_gift_types":{}}}`}
	applicantRecords = []contract.Application{
		{UserID: 5, Status: "verifying", RequestedAt: time.UnixMilli(1700000000123), Mode: "private"},
		{UserID: 5, Status: "declined", Reason: "timeout", RequestedAt: time.UnixMilli(1699990000000), Mode: "query"},
	}
)

const applicantRecordsJSON = `"applications":[
	{"id":5,"status":"verifying","reason":"","requested_at":1700000000123,"mode":"private"},
	{"id":5,"status":"declined","reason":"timeout","requested_at":1699990000000,"mode":"query"}
],"retention_days":30,"blacklisted":false`

func applicantHistory(asked *[]int64) func(context.Context, int64, int64) ([]contract.Application, error) {
	return func(_ context.Context, chatID, userID int64) ([]contract.Application, error) {
		if asked != nil {
			*asked = append(*asked, userID)
		}
		if chatID == fixtureChatID && userID == 5 {
			return applicantRecords, nil
		}
		return nil, nil
	}
}

func TestApplicantDetailCombinesRecordsWithTheLiveProfile(t *testing.T) {
	var requests []sender.Request
	f := newConsoleFixture(t, fixtureOptions{transport: applicantTransport(t, applicantMember, applicantChat)}, func(d *Deps) {
		d.Applications = fixtureApplications{days: 30, history: applicantHistory(nil)}
		outbound := d.Sender
		d.Sender = enqueueFunc(func(req sender.Request) error {
			requests = append(requests, req)
			return outbound.Enqueue(req)
		})
	})
	response := f.get(t, applicantPath+"5", signedAuthorization(ownerID, "en", f.now), "en")
	assertResponse(t, response, http.StatusOK, `{"id":5,`+applicantRecordsJSON+`,"profile":{
		"first_name":"Ann","last_name":"Lee","usernames":["ann","ann_two"],"is_premium":true,"language":"zh-hans",
		"status":"restricted","until":1800003600000,"bio":"Private bio","birthdate":{"day":14,"month":3},
		"personal_chat":{"title":"Ann's notes","username":"ann_notes"},"rating":0,"dc":4}}`)
	if len(requests) != 2 {
		t.Fatalf("lookups = %d, want getChatMember and getChat", len(requests))
	}
	// A 429 pauses the chat a request names, so the profile lookup must not name the group.
	scope := map[string]int64{"getChatMember": fixtureChatID, "getChat": 5}
	for _, req := range requests {
		if req.Class != sender.Interactive || !req.NoRetry || req.ChatID != scope[req.Method] || req.Deadline.IsZero() {
			t.Errorf("%s lookup = class %v, retries %t, chat %d, deadline %v; want one Interactive attempt for chat %d with a deadline",
				req.Method, req.Class, !req.NoRetry, req.ChatID, req.Deadline, scope[req.Method])
		}
	}
	if logs := f.logs.String(); strings.Contains(logs, "Ann") || strings.Contains(logs, "Private bio") {
		t.Errorf("logs contain the looked-up profile: %s", logs)
	}
}

func TestApplicantDetailReportsOnlyTheBlacklistOfTheChat(t *testing.T) {
	for _, tc := range []struct {
		name   string
		chatID int64
		want   bool
	}{
		{"this chat", fixtureChatID, true},
		{"another chat", -8, false},
		{"global", peerlist.Global, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			lists := startConsoleLists(t, openConsoleTestStore(t, peerlist.Migrations()), nil)
			if err := lists.Add(t.Context(), peerlist.Blacklist, tc.chatID, 5, func() bool { return true }); err != nil {
				t.Fatal(err)
			}
			f := newConsoleFixture(t, fixtureOptions{transport: applicantTransport(t, applicantMember, applicantChat)}, func(d *Deps) {
				d.Applications = fixtureApplications{days: 30, history: applicantHistory(nil)}
				d.Lists = lists
			})
			response := f.get(t, applicantPath+"5", signedAuthorization(ownerID, "en", f.now), "en")
			if want := fmt.Sprintf(`"blacklisted":%t`, tc.want); response.Code != http.StatusOK || !strings.Contains(response.Body.String(), want) {
				t.Errorf("response = %d %s, want %s", response.Code, response.Body, want)
			}
		})
	}
}

func TestApplicantDetailAnswersOnlyForApplicantsOfTheChat(t *testing.T) {
	for _, tc := range []struct {
		name, userID string
		status       int
		body         string
		asked        bool
	}{
		{"no application", "6", http.StatusNotFound, errorJSON("not_found", "Not found."), true},
		{"zero", "0", http.StatusBadRequest, errorJSON("bad_request", "Invalid request."), false},
		{"negative", "-5", http.StatusBadRequest, errorJSON("bad_request", "Invalid request."), false},
		{"not a number", "x5", http.StatusBadRequest, errorJSON("bad_request", "Invalid request."), false},
		{"beyond user IDs", "9007199254740992", http.StatusBadRequest, errorJSON("bad_request", "Invalid request."), false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var asked []int64
			f := newReadFixture(t, func(d *Deps) {
				d.Applications = fixtureApplications{days: 30, history: applicantHistory(&asked)}
			})
			response := f.get(t, applicantPath+tc.userID, signedAuthorization(ownerID, "en", f.now), "en")
			assertResponse(t, response, tc.status, tc.body)
			if (len(asked) > 0) != tc.asked || f.enqueues.Load() != 0 {
				t.Errorf("history reads %v, Telegram requests %d; want a read only for a valid ID and no Telegram call",
					asked, f.enqueues.Load())
			}
		})
	}
}

func TestApplicantDetailRouteAuthorization(t *testing.T) {
	var asked []int64
	f := newReadFixture(t, func(d *Deps) {
		d.Applications = fixtureApplications{days: 30, history: applicantHistory(&asked)}
	})
	for _, tc := range []struct {
		name, chatPath, code, message string
		userID                        int64
		status                        int
	}{
		{"anonymous", detailPath, "unauthorized", "Authentication failed.", 0, http.StatusUnauthorized},
		{"non-owner", detailPath, "forbidden", "Access denied.", otherUserID, http.StatusForbidden},
		{"owner of another chat", "/api/v1/chats/-9", "forbidden", "Access denied.", ownerID, http.StatusForbidden},
	} {
		t.Run(tc.name, func(t *testing.T) {
			authorization := ""
			if tc.userID != 0 {
				authorization = signedAuthorization(tc.userID, "en", f.now)
			}
			response := f.get(t, tc.chatPath+"/applicants/5", authorization, "en")
			assertResponse(t, response, tc.status, errorJSON(tc.code, tc.message))
		})
	}
	if len(asked) != 0 || f.enqueues.Load() != 0 {
		t.Errorf("denied requests read history %v or sent %d Telegram requests", asked, f.enqueues.Load())
	}
}

func TestApplicantDetailKeepsWhatEachLookupFound(t *testing.T) {
	failed := memberReply{http.StatusBadRequest, `{"ok":false,"error_code":400,"description":"Bad Request: chat not found"}`}
	for _, tc := range []struct {
		name         string
		member, chat memberReply
		profile      string
	}{
		{"both failed", missingMember, failed, `null`},
		{"membership only", applicantMember, telegramDown,
			`{"first_name":"Ann","last_name":"Lee","usernames":["ann"],"is_premium":true,"language":"zh-hans","status":"restricted","until":1800003600000}`},
		{"profile only", missingMember, applicantChat,
			`{"first_name":"Ann","last_name":"Lee","usernames":["ann","ann_two"],"bio":"Private bio","birthdate":{"day":14,"month":3},` +
				`"personal_chat":{"title":"Ann's notes","username":"ann_notes"},"rating":0,"dc":4}`},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := newConsoleFixture(t, fixtureOptions{transport: applicantTransport(t, tc.member, tc.chat)}, func(d *Deps) {
				d.Applications = fixtureApplications{days: 30, history: applicantHistory(nil)}
			})
			response := f.get(t, applicantPath+"5", signedAuthorization(ownerID, "en", f.now), "en")
			assertResponse(t, response, http.StatusOK, `{"id":5,`+applicantRecordsJSON+`,"profile":`+tc.profile+`}`)
		})
	}
}

func TestApplicantDetailReportsMigration(t *testing.T) {
	migrated := memberReply{http.StatusBadRequest, `{"ok":false,"error_code":400,` +
		`"description":"Bad Request: group chat was upgraded to a supergroup chat","parameters":{"migrate_to_chat_id":-10055}}`}
	var log *migrationLog
	f := newConsoleFixture(t, fixtureOptions{transport: applicantTransport(t, migrated, applicantChat)}, func(d *Deps) {
		log = &migrationLog{fixtureChats: d.Chats.(fixtureChats)}
		d.Chats = log
		d.Applications = fixtureApplications{days: 30, history: applicantHistory(nil)}
	})
	f.get(t, applicantPath+"5", signedAuthorization(ownerID, "en", f.now), "en")
	if want := [][2]int64{{fixtureChatID, -10055}}; !slices.Equal(log.reports, want) {
		t.Errorf("migration reports = %v, want %v", log.reports, want)
	}
}

func TestApplicantDetailHistoryErrors(t *testing.T) {
	f := newReadFixture(t, func(d *Deps) {
		d.Applications = fixtureApplications{history: func(context.Context, int64, int64) ([]contract.Application, error) {
			return nil, store.ErrBusy
		}}
	})
	response := f.get(t, applicantPath+"5", signedAuthorization(ownerID, "en", f.now), "en")
	assertResponse(t, response, http.StatusServiceUnavailable, errorJSON("busy", "The server is busy. Try again later."))
	if f.enqueues.Load() != 0 {
		t.Errorf("Telegram requests = %d after the history read failed, want none", f.enqueues.Load())
	}
}

func TestMemberStatus(t *testing.T) {
	user := &models.User{ID: 5}
	for _, tc := range []struct {
		name   string
		member models.ChatMember
		status string
		until  int64
		title  string
	}{
		{"owner", models.ChatMember{Type: models.ChatMemberTypeOwner, Owner: &models.ChatMemberOwner{User: user, CustomTitle: "boss"}}, "creator", 0, ""},
		{"administrator", models.ChatMember{Type: models.ChatMemberTypeAdministrator,
			Administrator: &models.ChatMemberAdministrator{User: *user, CustomTitle: "mod"}}, "administrator", 0, "mod"},
		{"member", models.ChatMember{Type: models.ChatMemberTypeMember, Member: &models.ChatMemberMember{User: user, UntilDate: 99}}, "member", 0, ""},
		{"restricted in the chat", models.ChatMember{Type: models.ChatMemberTypeRestricted,
			Restricted: &models.ChatMemberRestricted{User: user, IsMember: true, UntilDate: 1800000000}}, "restricted", 1800000000000, ""},
		{"restricted forever", models.ChatMember{Type: models.ChatMemberTypeRestricted,
			Restricted: &models.ChatMemberRestricted{User: user, IsMember: true}}, "restricted", 0, ""},
		{"restricted outside the chat", models.ChatMember{Type: models.ChatMemberTypeRestricted,
			Restricted: &models.ChatMemberRestricted{User: user, UntilDate: 1800000000}}, "left", 0, ""},
		{"left", models.ChatMember{Type: models.ChatMemberTypeLeft, Left: &models.ChatMemberLeft{User: user}}, "left", 0, ""},
		{"banned until", models.ChatMember{Type: models.ChatMemberTypeBanned, Banned: &models.ChatMemberBanned{User: user, UntilDate: 1800000000}},
			"kicked", 1800000000000, ""},
		{"banned forever", models.ChatMember{Type: models.ChatMemberTypeBanned, Banned: &models.ChatMemberBanned{User: user}}, "kicked", 0, ""},
		{"unknown", models.ChatMember{Type: "future"}, "", 0, ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			status, until, title := memberStatus(&tc.member)
			if status != tc.status || until != tc.until || title != tc.title {
				t.Errorf("memberStatus = %q, %d, %q; want %q, %d, %q", status, until, title, tc.status, tc.until, tc.title)
			}
		})
	}
}

func TestFileDC(t *testing.T) {
	for dc := uint32(1); dc <= maxDC; dc++ {
		if got := fileDC(testFileID(dc)); got != int(dc) {
			t.Errorf("fileDC(DC%d) = %d", dc, got)
		}
	}
	short := base64.RawURLEncoding.EncodeToString([]byte{2, 0, 2, 4})
	for _, tc := range []struct{ name, id string }{
		{"data center 0", testFileID(0)},
		{"unknown data center", testFileID(6)},
		{"huge data center", testFileID(1 << 24)},
		{"too short", short},
		{"truncated zero run", base64.RawURLEncoding.EncodeToString([]byte{2, 0})},
		{"not base64", "a$b"},
		{"empty", ""},
	} {
		if got := fileDC(tc.id); got != 0 {
			t.Errorf("fileDC(%s) = %d, want 0", tc.name, got)
		}
	}
	if got := fileDC(testFileID(3) + "=="); got != 3 {
		t.Errorf("fileDC with padding = %d, want 3", got)
	}
}

// heldQueue accepts requests without running them, so a test decides when each one finishes.
type heldQueue chan sender.Request

func (q heldQueue) Enqueue(req sender.Request) error {
	q <- req
	return nil
}

func (q heldQueue) take(t *testing.T) map[string]sender.Request {
	t.Helper()
	requests := map[string]sender.Request{}
	for range 2 {
		select {
		case req := <-q:
			requests[req.Method] = req
		case <-time.After(5 * time.Second):
			t.Fatal("lookups were not submitted")
		}
	}
	return requests
}

type lookupResult struct {
	member *models.ChatMember
	info   *models.ChatFullInfo
}

func startLookup(ctx context.Context, q heldQueue) <-chan lookupResult {
	out := make(chan lookupResult, 1)
	go func() {
		member, info, _ := lookupApplicant(ctx, q, fixtureChatID, 5)
		out <- lookupResult{member, info}
	}()
	return out
}

func TestApplicantLookupsShareOneDeadline(t *testing.T) {
	q := make(heldQueue, 2)
	before := time.Now()
	done := startLookup(t.Context(), q)
	requests := q.take(t)
	after := time.Now()
	member, chat := requests["getChatMember"], requests["getChat"]
	if !member.Deadline.Equal(chat.Deadline) || member.Deadline.Before(before.Add(peerlist.NameTimeout)) ||
		member.Deadline.After(after.Add(peerlist.NameTimeout)) {
		t.Errorf("deadlines %v and %v, want one deadline %v after the call", member.Deadline, chat.Deadline, peerlist.NameTimeout)
	}
	for _, req := range requests {
		req.Done(sender.Result{Outcome: telegram.Outcome{Class: telegram.Retry}})
	}
	select {
	case <-done:
	case <-time.After(5 * time.Second):
		t.Fatal("lookup did not return after both requests finished")
	}
}

func TestApplicantLookupReturnsWhatFinishedWhenCanceled(t *testing.T) {
	q := make(heldQueue, 2)
	ctx, cancel := context.WithCancel(t.Context())
	done := startLookup(ctx, q)
	requests := q.take(t)
	finishRequest(t, requests["getChatMember"], applicantSDK(t))
	cancel()
	var got lookupResult
	select {
	case got = <-done:
	case <-time.After(time.Second):
		t.Fatal("lookup kept waiting after the request was canceled")
	}
	if got.member == nil || got.member.Type != models.ChatMemberTypeRestricted || got.info != nil {
		t.Errorf("lookup = member %v, profile %v; want the finished membership and no profile", got.member, got.info)
	}
	late := make(chan struct{})
	go func() {
		requests["getChat"].Done(sender.Result{Outcome: telegram.Outcome{Class: telegram.OK}})
		close(late)
	}()
	select {
	case <-late:
	case <-time.After(time.Second):
		t.Fatal("a Done after the lookup returned blocked the sender")
	}
}

func applicantSDK(t *testing.T) *bot.Bot {
	t.Helper()
	sdk, err := bot.New(testToken, bot.WithSkipGetMe(), bot.WithHTTPClient(time.Second, &http.Client{
		Transport: applicantTransport(t, applicantMember, applicantChat)}))
	if err != nil {
		t.Fatal(err)
	}
	return sdk
}

func finishRequest(t *testing.T, req sender.Request, sdk *bot.Bot) {
	t.Helper()
	err := req.Do(t.Context(), sdk)
	req.Done(sender.Result{Outcome: telegram.Classify(err), Err: err, Attempts: 1})
}

func TestApplicantLookupStopsWaitingAtItsDeadline(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		sdk := applicantSDK(t)
		q := make(heldQueue, 2)
		done := startLookup(t.Context(), q)
		requests := q.take(t)
		finishRequest(t, requests["getChatMember"], sdk)
		time.Sleep(peerlist.NameTimeout - time.Nanosecond)
		synctest.Wait()
		select {
		case <-done:
			t.Fatal("lookup returned before its deadline while getChat was pending")
		default:
		}
		time.Sleep(time.Nanosecond)
		synctest.Wait()
		select {
		case got := <-done:
			if got.member == nil || got.info != nil {
				t.Errorf("lookup = member %v, profile %v; want the finished membership only", got.member, got.info)
			}
		default:
			t.Fatal("lookup kept waiting past its deadline for a request the sender never finished")
		}
		requests["getChat"].Done(sender.Result{Outcome: telegram.Outcome{Class: telegram.Retry}})
	})
}

// finishThenCancel finishes getChatMember as soon as it is queued and cancels the lookup while getChat is queued,
// so the finished result and the cancellation are both ready when the lookup starts waiting.
type finishThenCancel struct {
	t      *testing.T
	sdk    *bot.Bot
	cancel context.CancelFunc
}

func (q finishThenCancel) Enqueue(req sender.Request) error {
	if req.Method == "getChatMember" {
		finishRequest(q.t, req, q.sdk)
	} else {
		q.cancel()
	}
	return nil
}

func TestApplicantLookupKeepsReadyResultsWhenCanceled(t *testing.T) {
	sdk := applicantSDK(t)
	for range 100 {
		ctx, cancel := context.WithCancel(t.Context())
		member, _, _ := lookupApplicant(ctx, finishThenCancel{t, sdk, cancel}, fixtureChatID, 5)
		cancel()
		if member == nil {
			t.Fatal("lookup dropped a membership that finished before it was canceled")
		}
	}
}
