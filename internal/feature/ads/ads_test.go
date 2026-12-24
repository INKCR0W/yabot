package ads

import (
	"cmp"
	"context"
	"database/sql"
	"errors"
	"fmt"
	"log/slog"
	"math/rand/v2"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/go-telegram/bot/models"

	"github.com/INKCR0W/yabot/internal/platform/classifier"
	"github.com/INKCR0W/yabot/internal/platform/dispatch"
	"github.com/INKCR0W/yabot/internal/platform/store"
	"github.com/INKCR0W/yabot/internal/platform/store/storetest"
	"github.com/INKCR0W/yabot/internal/tenant/authz"
	"github.com/INKCR0W/yabot/internal/tenant/chats"
	"github.com/INKCR0W/yabot/internal/tenant/contract"
)

func requireEqual(t *testing.T, what string, got, want []string) {
	t.Helper()
	if !slices.Equal(got, want) {
		t.Errorf("%s = %q, want %q", what, got, want)
	}
}

const passedRows = `SELECT chat_id || ' ' || user_id FROM ad_passed ORDER BY chat_id, user_id`

func TestChecksEndAfterTheConfiguredNumber(t *testing.T) {
	f := newFixture(t)
	f.classifier.review = classifier.Unsure
	f.configure(group, `{"messages":2,"on_adult":"record"}`)
	for _, text := range []string{"buy this", "nsfw", "broken", "one", "maybe", "too late"} {
		f.say(group, newcomer, text)
	}
	f.settle()
	// What is not allowed and a failed check do not count.
	requireEqual(t, "checked", f.classifier.texts(), []string{"buy this", "nsfw", "broken", "one", "maybe"})
	requireEqual(t, "passed", f.rows(passedRows), []string{fmt.Sprint(group, " ", newcomer)})
}

func TestEveryoneIsChecked(t *testing.T) {
	f := newFixture(t)
	f.say(group, regular, "a member from before")
	f.join(group, newcomer)
	f.say(group, newcomer, "a new member")
	f.say(otherGroup, regular, "the feature is off here")
	f.settle()
	texts := f.classifier.texts()
	slices.Sort(texts)
	requireEqual(t, "checked", texts, []string{"a member from before", "a new member"})
	requireEqual(t, "passed", f.rows(passedRows), nil)
}

func TestAdministratorsPassWithTheirFirstFinding(t *testing.T) {
	f := newFixture(t)
	f.members.set(newcomer, authz.Member{Admin: true, Present: true})
	for _, text := range []string{"hello", "maybe", "buy"} {
		f.say(group, newcomer, text)
	}
	f.settle()
	requireEqual(t, "checked", f.classifier.texts(), []string{"hello", "maybe"})
	requireEqual(t, "reviewed", f.classifier.reviewed, nil)
	requireEqual(t, "records", f.records(), nil)
	requireEqual(t, "passed", f.rows(passedRows), []string{fmt.Sprint(group, " ", newcomer)})
}

func TestAdministratorsPassWhileTheNumberIsRaised(t *testing.T) {
	f := newFixture(t)
	f.members.set(newcomer, authz.Member{Admin: true, Present: true})
	release := f.held("buy")
	f.configure(group, `{"messages":20}`)
	release()
	f.settle()
	requireEqual(t, "passed", f.rows(passedRows), []string{fmt.Sprint(group, " ", newcomer)})
}

func TestNothingIsRecordedWithoutKnowingTheSender(t *testing.T) {
	f := newFixture(t)
	f.configure(group, `{"messages":1}`)
	f.members.fail(authz.ErrUnavailable)
	f.say(group, newcomer, "buy")
	f.say(group, newcomer, "maybe")
	f.settle()
	requireEqual(t, "reviewed", f.classifier.reviewed, nil)
	requireEqual(t, "records", f.records(), nil)
	requireEqual(t, "reports", f.reports, []string{"ad_check true", "ad_check true"})
	f.members.fail(nil)
	f.members.set(newcomer, authz.Member{}) // Known not to be in the group, like a commenter.
	f.say(group, newcomer, "buy again")
	f.settle()
	requireEqual(t, "records", f.records(), []string{"7001 ad model kept none buy again"})
}

func TestVerdicts(t *testing.T) {
	for name, test := range map[string]struct {
		text, configure string
		review          classifier.Verdict
		reviewErr       error
		want            []string
		reviewed        bool
		reports         []string // Of the review, in addition to a check that worked.
	}{
		"normal":                    {text: "hello"},
		"ad":                        {text: "buy", want: []string{"ad model"}},
		"adult is allowed":          {text: "nsfw"},
		"adult is recorded":         {text: "nsfw", configure: `{"on_adult":"record"}`, want: []string{"adult model"}},
		"ad before adult":           {text: "buy nsfw", configure: `{"on_adult":"record"}`, want: []string{"ad model"}},
		"unsure becomes ad":         {text: "maybe", review: classifier.Yes, want: []string{"ad review"}, reviewed: true, reports: []string{"ad_review true"}},
		"unsure becomes normal":     {text: "maybe", review: classifier.No, reviewed: true, reports: []string{"ad_review true"}},
		"unsure stays unsure":       {text: "maybe", review: classifier.Unsure, want: []string{"unsure review"}, reviewed: true, reports: []string{"ad_review true"}},
		"review is turned off":      {text: "maybe", configure: `{"review":false}`, want: []string{"unsure model"}},
		"review fails":              {text: "maybe", reviewErr: errors.New("status 502"), want: []string{"unsure model"}, reviewed: true, reports: []string{"ad_review false"}},
		"review takes too long":     {text: "maybe", reviewErr: fmt.Errorf("review: %w", context.DeadlineExceeded), want: []string{"unsure model"}, reviewed: true, reports: []string{"ad_review false"}},
		"no AI service":             {text: "maybe", reviewErr: classifier.ErrReviewDisabled, want: []string{"unsure model"}, reviewed: true},
		"adult when review fails":   {text: "maybe nsfw", configure: `{"on_adult":"record"}`, reviewErr: errors.New("status 502"), want: []string{"adult model"}, reviewed: true, reports: []string{"ad_review false"}},
		"classifier does not work":  {text: "broken"},
		"unsure adult that is fine": {text: "maybe nsfw", configure: `{"review":false}`, want: []string{"unsure model"}},
	} {
		t.Run(name, func(t *testing.T) {
			f := newFixture(t)
			f.classifier.review, f.classifier.reviewErr = test.review, test.reviewErr
			if test.configure != "" {
				f.configure(group, test.configure)
			}
			f.say(group, newcomer, test.text)
			f.settle()
			requireEqual(t, "records", f.rows(`SELECT kind || ' ' || source FROM ad_records`), test.want)
			var reviewed []string
			if test.reviewed {
				reviewed = []string{test.text + "|Mika Lind|see my channel"}
			}
			requireEqual(t, "reviewed", f.classifier.reviewed, reviewed)
			requireEqual(t, "reports", f.reports, append([]string{fmt.Sprintf("ad_check %t", test.text != "broken")}, test.reports...))
			if log := f.log.String(); strings.Contains(log, test.text) || strings.Contains(log, "Mika") {
				t.Errorf("log contains the message or the sender: %s", log)
			}
		})
	}
}

func TestReviewWithoutBio(t *testing.T) {
	f := newFixture(t)
	f.telegram.fail = true
	f.say(group, newcomer, "maybe")
	f.settle()
	requireEqual(t, "reviewed", f.classifier.reviewed, []string{"maybe|Mika Lind|"})
}

func TestRecordKeepsTheMessage(t *testing.T) {
	f := newFixture(t)
	long := "buy " + strings.Repeat("字", 1000)
	f.say(group, newcomer, long)
	f.settle()
	requireEqual(t, "record", f.rows(`SELECT chat_id || ' ' || user_id || ' ' || message_id || ' ' || sent_at || ' ' || name || ' ' || username ||
		' ' || message_state || ' ' || member_state || ' ' || dismissed || ' ' || text FROM ad_records`),
		[]string{fmt.Sprintf("%d %d %d %d Mika Lind mika_example kept none 0 %s", group, newcomer, f.nextID-1, start.Unix(), string([]rune(long)[:1000]))})
}

func TestJoinedOrLeft(t *testing.T) {
	banned := models.ChatMember{Type: models.ChatMemberTypeBanned, Banned: &models.ChatMemberBanned{User: user(1)}}
	owner := models.ChatMember{Type: models.ChatMemberTypeOwner, Owner: &models.ChatMemberOwner{User: user(1)}}
	for name, test := range map[string]struct {
		before, after models.ChatMember
		want          bool
	}{
		"joins":                     {outside(1), member(1), true},
		"joins with restrictions":   {restricted(1, false), restricted(1, true), true},
		"joins as an administrator": {outside(1), admin(1), true},
		"leaves":                    {member(1), outside(1), true},
		"leaves with restrictions":  {restricted(1, true), restricted(1, false), true},
		"leaves as the owner":       {owner, outside(1), true},
		"is banned":                 {member(1), banned, true},
		"is unbanned":               {banned, outside(1), false},
		"is restricted":             {member(1), restricted(1, true), false},
		"becomes an administrator":  {member(1), admin(1), false},
	} {
		change := &models.ChatMemberUpdated{Chat: models.Chat{Type: models.ChatTypeSupergroup}, OldChatMember: test.before, NewChatMember: test.after}
		if got := joinedOrLeft(change); got != test.want {
			t.Errorf("%s: joinedOrLeft = %t, want %t", name, got, test.want)
		}
		change.Chat.Type = models.ChatTypeChannel
		if joinedOrLeft(change) {
			t.Errorf("%s: joinedOrLeft in a channel = true", name)
		}
	}
}

func TestUncheckableMessages(t *testing.T) {
	valid := func() *models.Message {
		return &models.Message{Chat: models.Chat{Type: models.ChatTypeGroup}, From: user(1), Text: "text"}
	}
	for name, test := range map[string]struct {
		change func(*models.Message)
		want   bool
	}{
		"text":              {func(*models.Message) {}, true},
		"caption":           {func(m *models.Message) { m.Text, m.Caption = "", "caption" }, true},
		"no text":           {func(m *models.Message) { m.Text = "" }, false},
		"private chat":      {func(m *models.Message) { m.Chat.Type = models.ChatTypePrivate }, false},
		"bot":               {func(m *models.Message) { m.From.IsBot = true }, false},
		"sent as a channel": {func(m *models.Message) { m.SenderChat = &models.Chat{ID: -1} }, false},
		"no sender":         {func(m *models.Message) { m.From = nil }, false},
	} {
		m := valid()
		test.change(m)
		if got := isCheckable(m); got != test.want {
			t.Errorf("%s: isCheckable = %t, want %t", name, got, test.want)
		}
	}
	if isCheckable(nil) {
		t.Error("isCheckable(nil) = true")
	}
}

// held starts a check of the text and returns once the classifier works on it. release lets it answer after
// the updates accepted so far have reached their handlers.
func (f *fixture) held(text string) (release func()) {
	f.t.Helper()
	return f.heldAt(&f.classifier.checks, text, newcomer)
}

func (f *fixture) heldAt(point *checkpoint, text string, sender int64) (release func()) {
	f.t.Helper()
	gate, arrived := point.close()
	f.say(group, sender, text)
	select {
	case <-arrived:
	case <-time.After(10 * time.Second):
		f.t.Fatal("the check did not get there")
	}
	point.open()
	return func() {
		f.barrier()
		close(gate)
	}
}

func TestMembershipIsNotHeldUpByAFullMailbox(t *testing.T) {
	f := newFixture(t)
	f.configure(group, `{"messages":2}`)
	f.say(group, newcomer, "one")
	f.settle()
	release := f.held("two")
	for range 30 {
		f.say(group, newcomer, "buy")
	}
	f.leave(group, newcomer)
	release()
	f.settle()
	f.say(group, newcomer, "after")
	f.settle()
	if texts := f.classifier.texts(); texts[len(texts)-1] != "after" {
		t.Errorf("the checks did not start over after the departure: %q", texts)
	}
	if dropped := f.counter(`yabot_ads_dropped_total{reason="sender_busy"}`); dropped != 14 {
		t.Errorf("%d messages dropped, want 14", dropped)
	}
}

func TestLeavingOneGroupKeepsTheOthers(t *testing.T) {
	f := newFixture(t)
	f.configure(group, `{"messages":1}`)
	f.configure(otherGroup, `{"enabled":true,"messages":1}`)
	f.say(group, newcomer, "one")
	f.say(otherGroup, newcomer, "one")
	f.settle()
	f.leave(group, newcomer)
	f.settle()
	requireEqual(t, "passed", f.rows(passedRows), []string{fmt.Sprint(otherGroup, " ", newcomer)})
}

func TestAdvertisementNeverPasses(t *testing.T) {
	f := newFixture(t)
	f.say(group, newcomer, "one")
	f.say(group, newcomer, "two")
	f.settle()
	f.configure(group, `{"messages":1}`)
	f.say(group, newcomer, "buy")
	f.settle()
	requireEqual(t, "passed", f.rows(passedRows), nil)
}

func TestMembershipCountsWhileTurnedOff(t *testing.T) {
	f := newFixture(t)
	f.configure(group, `{"messages":1}`)
	f.say(group, newcomer, "one")
	f.settle()
	f.configure(group, `{"enabled":false}`)
	f.leave(group, newcomer)
	f.join(group, newcomer)
	f.settle()
	f.configure(group, `{"enabled":true}`)
	f.say(group, newcomer, "two")
	f.settle()
	requireEqual(t, "checked", f.classifier.texts(), []string{"one", "two"})
}

func TestRestart(t *testing.T) {
	dir := storetest.TempDir(t)
	start := func(name string, hasClassifier bool, run func(*fixture)) {
		t.Run(name, func(t *testing.T) { run(newFixtureIn(t, dir, hasClassifier)) })
	}
	const messages = 3 // The default.
	start("before", true, func(f *fixture) {
		for i := range messages {
			f.say(group, newcomer, fmt.Sprint(i))
		}
		f.say(group, regular, "first")
		f.say(group, regular, "buy")
		f.settle()
	})
	start("after", true, func(f *fixture) {
		f.say(group, newcomer, "passed")
		f.say(group, regular, "not passed")
		f.settle()
		requireEqual(f.t, "checked", f.classifier.texts(), []string{"not passed"})
	})
	start("without a classifier service", false, func(f *fixture) {
		if _, shown := f.ads.Summary(f.t.Context(), group, "en"); shown {
			f.t.Error("a summary is shown without a classifier service")
		}
		if kinds := f.router.AllowedUpdates(); len(kinds) != 0 {
			f.t.Errorf("subscribed to %q without a classifier service", kinds)
		}
		requireEqual(f.t, "passed", f.rows(passedRows), nil)
		if err := f.ads.DeleteUser(f.t.Context(), newcomer); err != nil {
			f.t.Error(err)
		}
		requireEqual(f.t, "records", f.records(), []string{"7002 ad model kept none buy"})
		f.clock.advance(8 * 24 * time.Hour)
		f.sweepRecords()
		requireEqual(f.t, "records", f.records(), nil)
	})
}

func TestQueuedMessagesAfterLeavingAreStillChecked(t *testing.T) {
	f := newFixture(t)
	release := f.held("one")
	f.say(group, newcomer, "buy")
	f.leave(group, newcomer)
	release()
	f.settle()
	requireEqual(t, "records", f.records(), []string{"7001 ad model kept none buy"})
}

func TestTurningOffSkipsQueuedMessages(t *testing.T) {
	f := newFixture(t)
	release := f.held("one")
	f.say(group, newcomer, "two")
	if err := f.db.WriteWait(t.Context(), func(*sql.Tx) error { return nil }); err != nil {
		t.Fatal(err)
	}
	f.configure(group, `{"enabled":false}`)
	release()
	f.settle()
	requireEqual(t, "checked", f.classifier.texts(), []string{"one"})
}

func TestTurningOffPreventsTheReview(t *testing.T) {
	for _, change := range []string{`{"enabled":false}`, `{"review":false}`} {
		f := newFixture(t)
		f.configure(group, `{"messages":1}`)
		release := f.heldAt(&f.classifier.slots, "maybe", newcomer)
		f.configure(group, change)
		release()
		f.settle()
		requireEqual(t, "reviewed after "+change, f.classifier.reviewed, nil)
		requireEqual(t, "reports after "+change, f.reports, []string{"ad_check true"})
		requireEqual(t, "records after "+change, f.records(), []string{"7001 unsure model kept none maybe"})
		requireEqual(t, "passed after "+change, f.rows(passedRows), []string{fmt.Sprint(group, " ", newcomer)})
		if n := f.counter(`yabot_ads_reviews_total{outcome="canceled"}`); n != 1 {
			t.Errorf("%d canceled reviews after %s, want 1", n, change)
		}
	}
}

func TestChecksInFlightAreBounded(t *testing.T) {
	f := newFixture(t)
	gate, arrived := f.classifier.checks.close()
	const limit, extra = 256, 5
	for i := range int64(limit + extra) {
		f.say(group, 10_000+i, "text")
		if i%16 == 0 { // The inbox is small.
			f.barrier()
		}
	}
	for range limit {
		<-arrived
	}
	overload := func() uint64 { return f.counter(`yabot_ads_dropped_total{reason="overload"}`) }
	for deadline := time.Now().Add(10 * time.Second); overload() < extra && time.Now().Before(deadline); {
		time.Sleep(time.Millisecond)
	}
	if n := overload(); n != extra || len(arrived) != 0 {
		t.Errorf("%d checks dropped, want %d", n, extra)
	}
	close(gate)
	f.settle()
}

func TestChecksLeaveTicketsForJoinRequests(t *testing.T) {
	f := newFixture(t)
	var tickets []dispatch.Ticket
	taken := make(chan struct{})
	if err := f.dispatcher.Submit(keyOf(group, newcomer), func(_ context.Context, sh *dispatch.Shard) {
		defer close(taken)
		for ticket, ok := sh.AdmitDeferrable(); ok; ticket, ok = sh.AdmitDeferrable() {
			tickets = append(tickets, ticket)
		}
	}); err != nil {
		t.Fatal(err)
	}
	<-taken
	f.say(group, newcomer, "one")
	f.settle()
	for _, ticket := range tickets {
		ticket.Complete(func(context.Context, *dispatch.Shard) {})
	}
	f.barrier()
	f.say(group, newcomer, "two")
	f.settle()
	requireEqual(t, "checked", f.classifier.texts(), []string{"two"})
}

func TestPanicEndsOnlyTheCheck(t *testing.T) {
	f := newFixture(t)
	f.configure(group, `{"messages":1}`)
	f.say(group, newcomer, "panic about something private")
	f.say(group, newcomer, "buy")
	f.settle()
	requireEqual(t, "records", f.records(), []string{"7001 ad model kept none buy"})
	if log := f.log.String(); !strings.Contains(log, "ad check panicked") || strings.Contains(log, "private") {
		t.Errorf("log = %s", log)
	}
}

func TestStopWaitsForChecks(t *testing.T) {
	f := newFixture(t)
	f.members.mu.Lock() // The lookup does not notice the cancellation.
	f.say(group, newcomer, "buy")
	f.barrier()
	stop := func(patience time.Duration) error {
		ctx, cancel := context.WithTimeout(t.Context(), patience)
		defer cancel()
		return f.ads.Stop(ctx)
	}
	if err := stop(50 * time.Millisecond); !errors.Is(err, context.DeadlineExceeded) {
		t.Errorf("Stop during a check = %v", err)
	}
	f.members.mu.Unlock()
	if err := stop(5 * time.Second); err != nil {
		t.Errorf("Stop after the check = %v", err)
	}
	requireEqual(t, "records", f.records(), []string{"7001 ad model kept none buy"})
}

func TestStopCancelsChecksAndKeepsFindings(t *testing.T) {
	f := newFixture(t)
	release := f.held("one")
	defer release()
	f.say(group, newcomer, "queued")
	releaseReview := f.heldAt(&f.classifier.reviews, "maybe", regular)
	defer releaseReview()
	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()
	if err := f.ads.Stop(ctx); err != nil {
		t.Fatalf("Stop = %v", err)
	}
	f.settle()
	requireEqual(t, "reports", f.reports, []string{"ad_check true"}) // Canceled requests say nothing about the service.
	requireEqual(t, "checked", f.classifier.texts(), []string{"one", "maybe"})
	for _, step := range []string{"checks", "reviews"} {
		if n := f.counter(fmt.Sprintf(`yabot_ads_%s_total{outcome="canceled"}`, step)); n != 1 {
			t.Errorf("%d canceled %s, want 1", n, step)
		}
	}
	// A verdict that arrived just before the stop is still recorded.
	requireEqual(t, "records", f.records(), []string{"7002 unsure model kept none maybe"})
	chat, _ := f.chats.State(group)
	f.ads.record(job{message: message{chatID: group, userID: newcomer, id: 1, text: "buy", sentAt: start}, epoch: chat.MemberEpoch, mark: f.gate.Mark()}, ad, classifier.Text, byModel, handled{messageKept, memberUntouched})
	requireEqual(t, "records", f.records(), []string{"7002 unsure model kept none maybe", "7001 ad model kept none buy"})
}

func TestGivingUpTheWaitIsNoFailureOfTheService(t *testing.T) {
	f := newFixture(t)
	ctx, cancel := context.WithTimeout(t.Context(), 0)
	defer cancel()
	f.ads.failed(ctx, "review", ctx.Err())
	requireEqual(t, "reports", f.reports, nil)
}

func TestSendersAreJudgedWithTheirMessages(t *testing.T) {
	const bioReviewed, nameReviewed = "hello|Mika|maybe not", "hello|maybe Mika|maybe not"
	for name, test := range map[string]struct {
		text, firstName, configure string
		review                     classifier.Verdict
		part                       classifier.Part // Of the review.
		reviewErr                  error
		want                       []string
		reviewed                   []string
	}{
		"bio is ad":      {text: "hello", review: classifier.Yes, part: classifier.Bio, want: []string{"ad bio review deleted"}, reviewed: []string{bioReviewed}},
		"review differs": {text: "hello", review: classifier.Yes, part: classifier.Name, want: []string{"ad name review deleted"}, reviewed: []string{bioReviewed}},
		"harmless":       {text: "hello", review: classifier.No, reviewed: []string{bioReviewed}},
		"no review":      {text: "hello", configure: `{"review":false}`, want: []string{"unsure bio model kept"}},
		"name, no review": {text: "hello", firstName: "maybe Mika", configure: `{"review":false}`,
			want: []string{"unsure name model kept"}},
		"name, review fails": {text: "hello", firstName: "maybe Mika", reviewErr: errors.New("status 502"),
			want: []string{"unsure name model kept"}, reviewed: []string{nameReviewed}},
		"message is ad": {text: "buy", want: []string{"ad text model deleted"}},
		"adult content": {text: "nsfw", configure: `{"on_adult":"record","review":false}`, want: []string{"adult text model kept"}},
	} {
		t.Run(name, func(t *testing.T) {
			f := newFixture(t)
			f.telegram.bio = "maybe not"
			f.classifier.review, f.classifier.reviewErr, f.classifier.part = test.review, test.reviewErr, test.part
			f.configure(group, `{"on_ad":"delete"}`)
			if test.configure != "" {
				f.configure(group, test.configure)
			}
			f.nextID++
			f.accept(&models.Update{Message: &models.Message{
				ID: f.nextID, Chat: models.Chat{ID: group, Type: models.ChatTypeSupergroup}, Date: int(f.clock.Now().Unix()),
				From: &models.User{ID: newcomer, FirstName: cmp.Or(test.firstName, "Mika")}, Text: test.text,
			}})
			f.settle()
			requireEqual(t, "records", f.rows(`SELECT kind || ' ' || part || ' ' || source || ' ' || message_state FROM ad_records`), test.want)
			requireEqual(t, "reviewed", f.classifier.reviewed, test.reviewed)
			if f.telegram.bios != 1 {
				t.Errorf("%d bio lookups, want one", f.telegram.bios)
			}
			if log := f.log.String(); strings.Contains(log, "maybe") {
				t.Errorf("log contains the name or the bio: %s", log)
			}
		})
	}
}

func TestUpgradeKeepsRecords(t *testing.T) {
	dir := storetest.TempDir(t)
	log := slog.New(slog.DiscardHandler)
	insert := `INSERT INTO ad_records (chat_id, user_id, message_id, sent_at, name, username, text, kind, source, message_state, member_state%s)
		VALUES (1, 2, %d, 3, '', '', 'buy', 'ad', 'model', 'kept', 'none'%s)`
	exec := func(db *store.Store, query string) error {
		return db.WriteWait(t.Context(), func(tx *sql.Tx) error {
			_, err := tx.Exec(query)
			return err
		})
	}
	old := openStore(t, dir, log, Migrations()[:1])
	if err := exec(old, fmt.Sprintf(insert, "", 1, "")); err != nil {
		t.Fatal(err)
	}
	if err := old.Stop(t.Context()); err != nil {
		t.Fatal(err)
	}
	db := openStore(t, dir, log, Migrations())
	var part string
	if err := db.Read().QueryRowContext(t.Context(), `SELECT part FROM ad_records`).Scan(&part); err != nil || part != "text" {
		t.Errorf("part of an old record = %q, %v, want text", part, err)
	}
	if err := exec(db, fmt.Sprintf(insert, ", part", 2, ", 'photo'")); err == nil {
		t.Error("an unknown part was stored")
	}
}

func TestNothingIsStoredAfterDeletion(t *testing.T) {
	stages := map[string]func(*fixture) *checkpoint{
		"check":  func(f *fixture) *checkpoint { return &f.classifier.checks },
		"lookup": func(f *fixture) *checkpoint { return &f.telegram.lookups },
		"wait":   func(f *fixture) *checkpoint { return &f.classifier.slots },
		"review": func(f *fixture) *checkpoint { return &f.classifier.reviews },
	}
	for name, test := range map[string]struct {
		during func(*fixture)
		keeps  bool
	}{
		"nothing happens": {func(*fixture) {}, true},
		"the sender deletes their data": {func(f *fixture) {
			end := f.gate.Begin(newcomer)
			if err := f.ads.DeleteUser(f.t.Context(), newcomer); err != nil {
				f.t.Fatal(err)
			}
			end()
		}, false},
		"the bot loses a right": {func(f *fixture) {
			f.chats.set(group, func(c *chats.ChatSnapshot) { c.State = chats.Degraded })
		}, true},
		"the bot leaves": {func(f *fixture) { f.chats.set(group, func(c *chats.ChatSnapshot) { c.State = chats.Removed }) }, false},
		"the bot leaves and returns": {func(f *fixture) {
			f.chats.set(group, func(c *chats.ChatSnapshot) { c.MemberEpoch++ })
		}, false},
	} {
		for stage, point := range stages {
			t.Run(name+" during the "+stage, func(t *testing.T) {
				f := newFixture(t)
				f.configure(group, `{"messages":1}`)
				f.classifier.review = classifier.Unsure
				release := f.heldAt(point(f), "maybe", newcomer)
				f.say(group, newcomer, "maybe later")
				f.barrier()
				test.during(f)
				release()
				f.settle()
				var records, passed, reviewed []string
				if test.keeps {
					records, passed = []string{"7001 unsure review kept none maybe"}, []string{fmt.Sprint(group, " ", newcomer)}
				}
				if test.keeps || stage == "review" {
					reviewed = []string{"maybe|Mika Lind|see my channel"}
				}
				requireEqual(t, "records", f.records(), records)
				requireEqual(t, "passed", f.rows(passedRows), passed)
				requireEqual(t, "reviewed", f.classifier.reviewed, reviewed)
			})
		}
	}
}

func TestAdministratorsWhoDeleteTheirDataDoNotPass(t *testing.T) {
	f := newFixture(t)
	f.members.set(newcomer, authz.Member{Admin: true, Present: true})
	release := f.held("buy")
	end := f.gate.Begin(newcomer)
	if err := f.ads.DeleteUser(t.Context(), newcomer); err != nil {
		t.Fatal(err)
	}
	end()
	release()
	f.settle()
	requireEqual(t, "passed", f.rows(passedRows), nil)
}

func TestLateRecordIsChecked(t *testing.T) {
	t.Parallel() // It waits until a check gives up on the write.
	f := newFixture(t)
	written := make(chan struct{})
	if err := f.db.Write(func(*sql.Tx) error { <-written; return nil }, func(error) {}); err != nil {
		t.Fatal(err)
	}
	f.say(group, newcomer, "buy")
	f.barrier()
	f.waitForChecks()
	f.chats.set(group, func(c *chats.ChatSnapshot) { c.MemberEpoch++ })
	close(written)
	f.settle()
	requireEqual(t, "records", f.records(), nil)
}

func TestDeletedUsersStartOver(t *testing.T) {
	f := newFixture(t)
	f.configure(group, `{"messages":1}`)
	for _, id := range []int64{newcomer, regular} {
		f.say(group, id, "buy")
		f.say(group, id, fmt.Sprint(id))
	}
	f.settle()
	if err := f.ads.DeleteUser(t.Context(), newcomer); err != nil {
		t.Fatal(err)
	}
	requireEqual(t, "records", f.records(), []string{"7002 ad model kept none buy"})
	requireEqual(t, "passed", f.rows(passedRows), []string{fmt.Sprint(group, " ", regular)})
	f.say(group, newcomer, "buy again")
	f.say(group, regular, "buy again")
	f.settle()
	requireEqual(t, "records", f.records(), []string{"7002 ad model kept none buy", "7001 ad model kept none buy again"})
}

func TestPurgeChat(t *testing.T) {
	f := newFixture(t)
	f.configure(group, `{"messages":1}`)
	f.configure(otherGroup, `{"enabled":true,"messages":1}`)
	for _, chat := range []int64{group, otherGroup} {
		f.say(chat, newcomer, "buy")
		f.say(chat, newcomer, "one")
	}
	f.settle()
	if err := f.ads.PurgeChat(t.Context(), group, func() bool { return false }); !errors.Is(err, contract.ErrAborted) {
		t.Errorf("PurgeChat of a chat that is back = %v, want ErrAborted", err)
	}
	if n := len(f.records()); n != 2 {
		t.Errorf("%d records after an aborted purge, want 2", n)
	}
	speak := func(text string) {
		f.say(group, newcomer, text)
		f.say(otherGroup, newcomer, text)
		f.settle()
	}
	speak("aborted")
	if err := f.ads.PurgeChat(t.Context(), group, func() bool { return true }); err != nil {
		t.Fatal(err)
	}
	rest := []string{fmt.Sprint(otherGroup, " ", newcomer)}
	requireEqual(t, "passed", f.rows(passedRows), rest)
	requireEqual(t, "records", f.rows(`SELECT chat_id || ' ' || user_id FROM ad_records`), rest)
	speak("purged")
	texts := f.classifier.texts()
	slices.Sort(texts)
	requireEqual(t, "checked", texts, []string{"buy", "buy", "one", "one", "purged"})
}

func TestDeletionInBatches(t *testing.T) {
	const rows = 2*batchRows + 1
	const remaining = `SELECT (SELECT COUNT(*) FROM ad_passed) || ' ' || COUNT(*) || ' ' || COUNT(NULLIF(handled_by, 0)) FROM ad_records`
	for name, test := range map[string]struct {
		run     func(*fixture) error
		wantErr error
		want    string
	}{
		"user":    {func(f *fixture) error { return f.ads.DeleteUser(f.t.Context(), newcomer) }, nil, fmt.Sprint(rows-1, " 0 0")},
		"handler": {func(f *fixture) error { return f.ads.DeleteUser(f.t.Context(), handlerID) }, nil, fmt.Sprint(rows-1, " ", rows, " 0")},
		"chat": {func(f *fixture) error {
			return f.ads.PurgeChat(f.t.Context(), group, func() bool { return true })
		}, nil, "0 0 0"},
		"chat that is back halfway": {func(f *fixture) error {
			return f.ads.PurgeChat(f.t.Context(), group, func() bool {
				return f.rows(`SELECT CAST(COUNT(*) AS TEXT) FROM ad_passed`)[0] == fmt.Sprint(rows)
			})
		}, contract.ErrAborted, fmt.Sprint(rows-batchRows, " ", rows, " ", rows)},
	} {
		t.Run(name, func(t *testing.T) {
			f := newFixture(t)
			if err := f.db.WriteWait(t.Context(), func(tx *sql.Tx) error {
				for i := range rows {
					if err := savePassed(keyOf(group, newcomer+int64(i)))(tx); err != nil {
						return err
					}
					if err := insertRecord(insertFor(group, i, start), func() bool { return true })(tx); err != nil {
						return err
					}
				}
				_, err := tx.Exec(`UPDATE ad_records SET handled_by = ?`, handlerID)
				return err
			}); err != nil {
				t.Fatal(err)
			}
			if err := test.run(f); !errors.Is(err, test.wantErr) {
				t.Errorf("error = %v, want %v", err, test.wantErr)
			}
			requireEqual(t, "remaining rows", f.rows(remaining), []string{test.want})
		})
	}
}

func insertFor(chatID int64, id int, sentAt time.Time) record {
	return record{message: message{chatID: chatID, userID: newcomer, id: id, sentAt: sentAt, text: "buy"},
		kind: ad, part: classifier.Text, source: byModel, handled: handled{messageKept, memberUntouched}}
}

func TestRecordsAreBounded(t *testing.T) {
	f := newFixture(t)
	valid := func() bool { return true }
	if err := f.db.WriteWait(t.Context(), func(tx *sql.Tx) error {
		for i := range maxRecordsPerChat {
			if err := insertRecord(insertFor(group, i, start.Add(time.Duration(i)*time.Second)), valid)(tx); err != nil {
				return err
			}
		}
		return insertRecord(insertFor(otherGroup, 1, start.Add(-time.Hour)), valid)(tx)
	}); err != nil {
		t.Fatal(err)
	}
	summary := func() []string {
		return f.rows(`SELECT chat_id || ' ' || count(*) || ' ' || min(message_id) FROM ad_records GROUP BY chat_id ORDER BY chat_id DESC`)
	}
	requireEqual(t, "records", summary(), []string{fmt.Sprint(group, " 2000 0"), fmt.Sprint(otherGroup, " 1 1")})
	for range 2 { // Delivered twice.
		if err := f.db.WriteWait(t.Context(), insertRecord(insertFor(group, maxRecordsPerChat, start.Add(time.Hour)), valid)); err != nil {
			t.Fatal(err)
		}
	}
	requireEqual(t, "records", summary(), []string{fmt.Sprint(group, " 2000 1"), fmt.Sprint(otherGroup, " 1 1")})

	f.clock.advance(7 * 24 * time.Hour)
	f.sweepRecords()
	requireEqual(t, "records of the other group", f.rows(`SELECT 'x' FROM ad_records WHERE chat_id = ?`, otherGroup), nil)
	requireEqual(t, "first record", f.rows(`SELECT CAST(min(message_id) AS TEXT) FROM ad_records WHERE chat_id = ?`, group), []string{"1"})
}

func TestProgressModel(t *testing.T) {
	for seed := range uint64(20) {
		t.Run(fmt.Sprint(seed), func(t *testing.T) {
			random := rand.New(rand.NewPCG(seed, 1))
			f := newFixture(t)
			const messages = 2
			f.configure(group, fmt.Sprintf(`{"messages":%d}`, messages))
			// Whoever joins or leaves starts over, at any time. Nobody is checked after they passed.
			type person struct {
				present, admin, passed bool
				counted                int
			}
			model := map[int64]*person{newcomer: {}, newcomer + 1: {}, newcomer + 2: {present: true}}
			enabled := true
			var want []string
			for step := range 150 {
				id := newcomer + random.Int64N(3)
				p, text := model[id], fmt.Sprint(id, " ", step)
				isAd := false
				switch random.IntN(9) {
				case 0, 1:
					if p.present {
						f.leave(group, id)
					} else {
						f.join(group, id)
					}
					*p = person{present: !p.present}
					f.members.set(id, authz.Member{Present: p.present})
				case 2:
					if p.present && !p.admin {
						f.change(group, member(id), admin(id))
						p.admin = true
						f.members.set(id, authz.Member{Present: true, Admin: true})
					}
				case 3:
					enabled = !enabled
					f.configure(group, fmt.Sprintf(`{"enabled":%t}`, enabled))
				case 4, 5:
					text, isAd = "buy "+text, true
					fallthrough
				default:
					f.say(group, id, text)
					if !enabled || p.passed {
						break
					}
					want = append(want, text)
					if !isAd {
						p.counted++
					}
					p.passed = p.counted == messages || isAd && p.admin
				}
				f.settle()
			}
			requireEqual(t, "checked", f.classifier.texts(), want)
			var rows []string
			for id := newcomer; id < newcomer+3; id++ {
				if model[id].passed {
					rows = append(rows, fmt.Sprint(group, " ", id))
				}
			}
			requireEqual(t, "passed", f.rows(passedRows), rows)
		})
	}
}
