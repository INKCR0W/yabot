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

	"github.com/a0love/yabot/internal/platform/classifier"
	"github.com/a0love/yabot/internal/platform/dispatch"
	"github.com/a0love/yabot/internal/platform/store"
	"github.com/a0love/yabot/internal/platform/store/storetest"
	"github.com/a0love/yabot/internal/tenant/authz"
	"github.com/a0love/yabot/internal/tenant/chats"
	"github.com/a0love/yabot/internal/tenant/contract"
)

func requireEqual(t *testing.T, what string, got, want []string) {
	t.Helper()
	if !slices.Equal(got, want) {
		t.Errorf("%s = %q, want %q", what, got, want)
	}
}

const exemptRows = `SELECT chat_id || ' ' || user_id FROM ad_exempt ORDER BY chat_id, user_id`

func TestEveryMessageIsChecked(t *testing.T) {
	f := newFixture(t)
	f.classifier.review = classifier.Unsure
	want := []string{"buy this", "maybe", "broken"}
	for i := range 40 {
		want = append(want, fmt.Sprint("hello ", i))
	}
	want = append(want, "buy that")
	for _, text := range want {
		f.say(group, newcomer, text)
		f.settle()
	}
	requireEqual(t, "checked", f.classifier.texts(), want)
	requireEqual(t, "records", f.records(), []string{
		"7001 ad model kept none buy this", "7001 unsure review kept none maybe", "7001 ad model kept none buy that",
	})
}

func TestEditedMessagesAreCheckedAgain(t *testing.T) {
	f := newFixture(t)
	f.classifier.review = classifier.Unsure
	id := f.nextID + 1
	release := f.held("hello")
	f.clock.advance(time.Hour)
	edit := func(text string) { f.edit(group, user(newcomer), id, text) }
	edit("buy this")
	f.barrier()
	f.ads.mu.Lock()
	running := f.ads.inFlight
	f.ads.mu.Unlock()
	if running != 1 {
		t.Errorf("%d checks are running, want the edit to wait for the message", running)
	}
	release()
	f.settle()
	requireEqual(t, "checked", f.classifier.texts(), []string{"hello", "buy this"})
	requireEqual(t, "records", f.records(), []string{"7001 ad model kept none buy this"})

	f.configure(group, `{"on_ad":"ban"}`)
	edit("buy this") // Delivered again after a crash.
	f.settle()
	for _, text := range []string{"hello again", "maybe that", "buy this"} {
		f.clock.advance(time.Second)
		edit(text)
		f.settle()
	}
	requireEqual(t, "records of every version", f.records(), []string{
		"7001 ad model kept none buy this", "7001 unsure review kept none maybe that", "7001 ad model deleted banned buy this",
	})
	requireEqual(t, "message", f.rows(`SELECT DISTINCT message_id || ' ' || sent_at FROM ad_records`), []string{fmt.Sprint(id, " ", start.Unix())})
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
}

func TestAdministratorsAreNotReviewed(t *testing.T) {
	f := newFixture(t)
	f.members.set(newcomer, authz.Member{Admin: true, Present: true})
	for _, text := range []string{"hello", "maybe", "buy", "see my bio"} {
		f.say(group, newcomer, text)
	}
	f.settle()
	requireEqual(t, "reviewed", f.classifier.reviewed, nil)
	requireEqual(t, "records", f.records(), nil)
	if f.telegram.looked != 1 {
		t.Errorf("%d lookups of an administrator, want only the daily one", f.telegram.looked)
	}
	f.members.set(newcomer, authz.Member{Present: true})
	f.say(group, newcomer, "buy, says a former administrator")
	f.settle()
	requireEqual(t, "records", f.records(), []string{"7001 ad model kept none buy, says a former administrator"})
}

func TestNothingIsRecordedWithoutKnowingTheSender(t *testing.T) {
	f := newFixture(t)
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
			f.telegram.bio = "-"
			f.classifier.review, f.classifier.reviewErr = test.review, test.reviewErr
			if test.configure != "" {
				f.configure(group, test.configure)
			}
			f.say(group, newcomer, test.text)
			f.settle()
			requireEqual(t, "records", f.rows(`SELECT kind || ' ' || source FROM ad_records`), test.want)
			var reviewed []string
			if test.reviewed {
				reviewed = []string{test.text + "|Mika Lind|"}
			}
			requireEqual(t, "reviewed", f.classifier.reviewed, reviewed)
			requireEqual(t, "reports", f.reports, append([]string{fmt.Sprintf("ad_check %t", test.text != "broken")}, test.reports...))
			if log := f.log.String(); strings.Contains(log, test.text) || strings.Contains(log, "Mika") {
				t.Errorf("log contains the message or the sender: %s", log)
			}
		})
	}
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

func TestStickersAreJudgedByTheTitleOfTheirSet(t *testing.T) {
	f := newFixture(t)
	f.telegram.titles = map[string]string{"shop_set": "buy here", "cat_set": "hello cats"}
	send := func(set string) {
		t.Helper()
		f.send(group, newcomer, models.Message{Sticker: &models.Sticker{SetName: set, Emoji: "😀"}})
		f.settle()
	}
	for _, set := range []string{"shop_set", "cat_set", "shop_set", "gone_set", "gone_set"} {
		send(set)
	}
	f.clock.advance(keepTitles - time.Second)
	send("cat_set")
	requireEqual(t, "looked up", f.telegram.asked, []string{"shop_set", "cat_set", "gone_set", "gone_set"})
	f.clock.advance(time.Second)
	f.telegram.titles["cat_set"] = "buy cats"
	send("cat_set")
	requireEqual(t, "looked up", f.telegram.asked[4:], []string{"cat_set"})
	requireEqual(t, "checked", f.classifier.texts(), []string{"buy here", "hello cats", "buy here", "hello cats", "buy cats"})
	requireEqual(t, "records", f.rows(`SELECT content || ' ' || part || ' ' || text FROM ad_records ORDER BY id`),
		[]string{"sticker text buy here", "sticker text buy here", "sticker text buy cats"})
	for outcome, want := range map[string]uint64{"found": 3, "error": 2} {
		if got := f.counter(fmt.Sprintf(`yabot_ads_stickers_total{outcome=%q}`, outcome)); got != want {
			t.Errorf("%d lookups counted as %s, want %d", got, outcome, want)
		}
	}
}

func TestRememberedTitlesAreBounded(t *testing.T) {
	var known titles
	for i := range 2*maxTitles + 1 {
		known.put(fmt.Sprint(i), "title", start)
		if text, ok := known.get(fmt.Sprint(i), start); !ok || text != "title" {
			t.Fatalf("title %d = %q, %t", i, text, ok)
		}
		if len(known.bySet) > maxTitles {
			t.Fatalf("%d titles remembered, want at most %d", len(known.bySet), maxTitles)
		}
	}
}

func TestContactsAreJudgedByTheirName(t *testing.T) {
	f := newFixture(t)
	f.send(group, newcomer, models.Message{Contact: &models.Contact{PhoneNumber: "+15550100", FirstName: "buy", LastName: "here", VCard: "TEL:+15550100"}})
	f.settle()
	requireEqual(t, "checked", f.classifier.texts(), []string{"buy here"})
	requireEqual(t, "records", f.rows(`SELECT content || ' ' || part || ' ' || text FROM ad_records`), []string{"contact text buy here"})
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
		"sticker":           {func(m *models.Message) { m.Text, m.Sticker = "", &models.Sticker{SetName: "set"} }, true},
		"lone sticker":      {func(m *models.Message) { m.Text, m.Sticker = "", &models.Sticker{Emoji: "😀"} }, false},
		"contact":           {func(m *models.Message) { m.Text, m.Contact = "", &models.Contact{LastName: "Lind"} }, true},
		"nameless contact":  {func(m *models.Message) { m.Text, m.Contact = "", &models.Contact{PhoneNumber: "+15550100"} }, false},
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
	release := f.held("one")
	for range 30 {
		f.say(group, newcomer, "buy")
	}
	f.barrier()
	f.exempt(group, newcomer)
	f.leave(group, newcomer)
	release()
	f.settle()
	requireEqual(t, "exempt", f.rows(exemptRows), nil)
	f.say(group, newcomer, "after")
	f.settle()
	if texts := f.classifier.texts(); texts[len(texts)-1] != "after" {
		t.Errorf("the sender is still exempt after the departure: %q", texts)
	}
	if dropped := f.counter(`yabot_ads_dropped_total{reason="sender_busy"}`); dropped != 14 {
		t.Errorf("%d messages dropped, want 14", dropped)
	}
}

func TestExemptMessagesStayExempt(t *testing.T) {
	f := newFixture(t)
	release := f.held("one")
	f.exempt(group, newcomer)
	f.say(group, newcomer, "buy while exempt")
	f.barrier()
	f.leave(group, newcomer)
	release()
	f.settle()
	requireEqual(t, "checked", f.classifier.texts(), []string{"one"})
}

func TestLeavingOneGroupKeepsTheOthers(t *testing.T) {
	f := newFixture(t)
	f.exempt(group, newcomer)
	f.exempt(otherGroup, newcomer)
	f.leave(group, newcomer)
	f.settle()
	requireEqual(t, "exempt", f.rows(exemptRows), []string{fmt.Sprint(otherGroup, " ", newcomer)})
}

func TestMembershipCountsWhileTurnedOff(t *testing.T) {
	f := newFixture(t)
	f.exempt(group, newcomer)
	f.say(group, newcomer, "one")
	f.settle()
	f.configure(group, `{"enabled":false}`)
	f.leave(group, newcomer)
	f.join(group, newcomer)
	f.settle()
	f.configure(group, `{"enabled":true}`)
	f.say(group, newcomer, "two")
	f.settle()
	requireEqual(t, "checked", f.classifier.texts(), []string{"two"})
}

func TestRestart(t *testing.T) {
	dir := storetest.TempDir(t)
	start := func(name string, hasClassifier bool, run func(*fixture)) {
		t.Run(name, func(t *testing.T) { run(newFixtureIn(t, dir, hasClassifier)) })
	}
	start("before", true, func(f *fixture) {
		f.exempt(group, newcomer)
		f.say(group, regular, "buy")
		f.settle()
	})
	start("after", true, func(f *fixture) {
		f.say(group, newcomer, "exempt")
		f.say(group, regular, "not exempt")
		f.settle()
		requireEqual(f.t, "checked", f.classifier.texts(), []string{"not exempt"})
	})
	start("without a classifier service", false, func(f *fixture) {
		if _, shown := f.ads.Summary(f.t.Context(), group, "en"); shown {
			f.t.Error("a summary is shown without a classifier service")
		}
		if kinds := f.router.AllowedUpdates(); len(kinds) != 0 {
			f.t.Errorf("subscribed to %q without a classifier service", kinds)
		}
		requireEqual(f.t, "exempt", f.rows(exemptRows), nil)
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
		release := f.heldAt(&f.classifier.slots, "maybe", newcomer)
		f.configure(group, change)
		release()
		f.settle()
		requireEqual(t, "reviewed after "+change, f.classifier.reviewed, nil)
		requireEqual(t, "reports after "+change, f.reports, []string{"ad_check true"})
		requireEqual(t, "records after "+change, f.records(), []string{"7001 unsure model kept none maybe"})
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
	f.ads.record(job{message: message{chatID: group, userID: newcomer}, epoch: chat.MemberEpoch, mark: f.gate.Mark()}, insertFor(group, 1, start))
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
	const closed = `{"ok":false,"error_code":403,"description":"Forbidden: bot is not a member of the channel chat"}`
	open := func(rest string) string {
		return `{"ok":true,"result":{"id":-100700,"type":"channel","title":"Shop"` + rest + `}}`
	}
	pinned := open(`,"description":"best\n prices","pinned_message":{"message_id":1,"date":1,"chat":{"id":-100700,"type":"channel"},"caption":"` +
		strings.Repeat("价", 201) + `"}`)
	for name, test := range map[string]struct {
		text, firstName, bio, channel, configure string
		review                                   classifier.Verdict
		part                                     classifier.Part // Of the review.
		reviewErr                                error
		checked, reviewed                        []string
		want                                     []string // Records.
		lookups                                  int
	}{
		"name": {text: "hello", firstName: "maybe Mika", review: classifier.Yes, part: classifier.Name,
			checked: []string{"hello|maybe Mika|"}, reviewed: []string{"hello|maybe Mika|"}, want: []string{"ad name review deleted maybe not|"}, lookups: 1},
		"name, no review": {text: "hello", firstName: "maybe Mika", configure: `{"review":false}`,
			checked: []string{"hello|maybe Mika|"}, want: []string{"unsure name model kept maybe not|"}, lookups: 1},
		"name, review fails": {text: "hello", firstName: "maybe Mika", reviewErr: errors.New("status 502"),
			checked: []string{"hello|maybe Mika|"}, reviewed: []string{"hello|maybe Mika|"}, want: []string{"unsure name model kept maybe not|"}, lookups: 1},
		"name of someone with a channel": {text: "hello", firstName: "maybe Mika", channel: pinned, review: classifier.Yes, part: classifier.Name,
			checked: []string{"hello|maybe Mika|"}, reviewed: []string{"hello|maybe Mika|"}, want: []string{"ad name review deleted maybe not|"}, lookups: 1},
		"bio that nobody is sent to":            {text: "hello", review: classifier.No, checked: []string{"hello|Mika|"}, reviewed: []string{"hello|Mika|maybe not"}, lookups: 1},
		"bio that nobody is sent to, no review": {text: "hello", configure: `{"review":false}`, checked: []string{"hello|Mika|"}},
		"bio": {text: "see my bio", review: classifier.Yes, part: classifier.Bio,
			checked: []string{"see my bio|Mika|"}, reviewed: []string{"see my bio|Mika|maybe not"}, want: []string{"ad bio review deleted maybe not|"}, lookups: 1},
		"bio, harmless": {text: "maybe see my bio", review: classifier.No,
			checked: []string{"maybe see my bio|Mika|"}, reviewed: []string{"maybe see my bio|Mika|maybe not"}, lookups: 1},
		"bio, no review": {text: "see my bio", channel: pinned, configure: `{"review":false}`,
			checked: []string{"see my bio|Mika|", "see my bio|Mika|maybe not"}, want: []string{"unsure bio model kept maybe not|"}, lookups: 1},
		"bio, review fails": {text: "see my bio", channel: open(""), reviewErr: errors.New("status 502"), reviewed: []string{"see my bio|Mika|maybe not|Shop"},
			checked: []string{"see my bio|Mika|", "see my bio|Mika|maybe not"}, want: []string{"unsure bio model kept maybe not|"}, lookups: 2},
		"bio that cannot be checked": {text: "maybe see my bio", bio: "broken", configure: `{"review":false}`,
			checked: []string{"maybe see my bio|Mika|", "maybe see my bio|Mika|broken"}, want: []string{"unsure text model kept broken|"}, lookups: 1},
		"channel": {text: "see my bio", channel: pinned, review: classifier.Yes, part: classifier.Channel, checked: []string{"see my bio|Mika|"},
			reviewed: []string{"see my bio|Mika|maybe not|Shop/best prices/" + strings.Repeat("价", 200)},
			want:     []string{"ad channel review deleted maybe not|Shop/best prices/" + strings.Repeat("价", 200)}, lookups: 2},
		"channel with a name only": {text: "see my bio", bio: "-", channel: open(""), review: classifier.Unsure, part: classifier.Channel,
			checked: []string{"see my bio|Mika|"}, reviewed: []string{"see my bio|Mika||Shop"}, want: []string{"unsure channel review kept |Shop"}, lookups: 2},
		"channel that cannot be opened": {text: "see my bio", channel: closed, review: classifier.No,
			checked: []string{"see my bio|Mika|"}, reviewed: []string{"see my bio|Mika|maybe not|Shop"}, lookups: 2},
		"wording that only the AI knows": {text: "maybe in my space", channel: open(""), review: classifier.Yes, part: classifier.Bio,
			checked: []string{"maybe in my space|Mika|"}, reviewed: []string{"maybe in my space|Mika|", "maybe in my space|Mika|maybe not|Shop"},
			want: []string{"ad bio review deleted maybe not|Shop"}, lookups: 2},
		"wording that only the AI knows, harmless": {text: "maybe in my space", review: classifier.No,
			checked: []string{"maybe in my space|Mika|"}, reviewed: []string{"maybe in my space|Mika|", "maybe in my space|Mika|maybe not"}, lookups: 1},
		"wording that only the AI knows, empty profile": {text: "maybe in my space", bio: "-", review: classifier.No,
			checked: []string{"maybe in my space|Mika|"}, reviewed: []string{"maybe in my space|Mika|"}, want: []string{"unsure text review kept |"}, lookups: 1},
		"wording that only the AI knows, second review fails": {text: "maybe in my space", bio: "broken", channel: open(""), review: classifier.No,
			checked: []string{"maybe in my space|Mika|"}, reviewed: []string{"maybe in my space|Mika|", "maybe in my space|Mika|broken|Shop"},
			want: []string{"unsure text review kept broken|"}, lookups: 2},
		"ad that the AI recognizes by itself": {text: "maybe cheap, in my space", checked: []string{"maybe cheap, in my space|Mika|"},
			reviewed: []string{"maybe cheap, in my space|Mika|"}, want: []string{"ad text review deleted maybe not|"}, lookups: 1},
		"ad that sends to the bio": {text: "buy, see my bio", channel: pinned, checked: []string{"buy, see my bio|Mika|"},
			want: []string{"ad text model deleted maybe not|"}, lookups: 1},
		"ad": {text: "buy", checked: []string{"buy|Mika|"}, want: []string{"ad text model deleted maybe not|"}, lookups: 1},
		"adult content": {text: "nsfw", configure: `{"on_adult":"record"}`, checked: []string{"nsfw|Mika|"},
			want: []string{"adult text model kept maybe not|"}, lookups: 1},
	} {
		t.Run(name, func(t *testing.T) {
			f := newFixture(t)
			f.telegram.bio, f.telegram.channel = cmp.Or(test.bio, "maybe not"), test.channel
			f.classifier.review, f.classifier.reviewErr, f.classifier.part = test.review, test.reviewErr, test.part
			f.configure(group, `{"on_ad":"delete"}`)
			if test.configure != "" {
				f.configure(group, test.configure)
			}
			f.sayAs(group, newcomer, cmp.Or(test.firstName, "Mika"), test.text)
			f.settle()
			requireEqual(t, "records", f.rows(`SELECT kind || ' ' || part || ' ' || source || ' ' || message_state || ' ' || bio || '|' || replace(channel, char(10), '/')
				FROM ad_records`), test.want)
			requireEqual(t, "checked", f.classifier.messages, test.checked)
			requireEqual(t, "reviewed", f.classifier.reviewed, test.reviewed)
			if f.telegram.looked != test.lookups {
				t.Errorf("%d lookups, want %d", f.telegram.looked, test.lookups)
			}
			if log := f.log.String(); strings.Contains(log, "maybe") || strings.Contains(log, "Shop") {
				t.Errorf("log contains the name, the bio or the channel: %s", log)
			}
		})
	}
}

func TestUnknownBio(t *testing.T) {
	f := newFixture(t)
	f.telegram.fail = true
	f.say(group, newcomer, "maybe see my bio")
	f.settle()
	requireEqual(t, "checked", f.classifier.messages, []string{"maybe see my bio|Mika Lind|"})
	requireEqual(t, "reviewed", f.classifier.reviewed, []string{"maybe see my bio|Mika Lind|"})
	requireEqual(t, "records", f.rows(`SELECT kind || ' ' || bio FROM ad_records`), []string{"unsure "})
	if got := f.counter(`yabot_ads_profiles_total{outcome="error"}`); got != 1 {
		t.Errorf("%d failed lookups counted, want one", got)
	}
	if f.telegram.looked != 1 {
		t.Errorf("%d bio lookups, want one", f.telegram.looked)
	}
}

func TestOneNameIsRecordedOnceADay(t *testing.T) {
	f := newFixture(t)
	f.configure(otherGroup, `{"enabled":true}`)
	say := func(firstName, text string) {
		f.sayAs(group, newcomer, firstName, text)
		f.settle()
	}
	f.classifier.part = classifier.Text
	say("maybe Mika", "maybe an ad")
	f.classifier.part = classifier.Name
	say("maybe Mika", "one")
	say("maybe Mika", "two")
	f.sayAs(otherGroup, newcomer, "maybe Mika", "in another group")
	f.settle()
	f.sayAs(group, regular, "maybe Mika", "from someone else")
	f.settle()
	say("maybe Lind", "another name")
	f.classifier.part = classifier.Text
	say("maybe Mika", "buy")
	f.classifier.part, f.classifier.review = classifier.Name, classifier.Unsure
	say("maybe Mika", "another verdict")
	f.classifier.review = classifier.Yes
	f.clock.advance(24*time.Hour - time.Second)
	say("maybe Mika", "almost a day later")
	f.clock.advance(time.Second)
	say("maybe Mika", "a day later")
	f.configure(group, `{"on_ad":"delete"}`)
	say("maybe Mika", "deleted")
	requireEqual(t, "records", f.rows(`SELECT text FROM ad_records ORDER BY id`),
		[]string{"maybe an ad", "one", "in another group", "from someone else", "another name", "buy", "another verdict", "a day later", "deleted"})
	if f.telegram.looked != 9 {
		t.Errorf("%d bio lookups, want one for each record", f.telegram.looked)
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
	db := openStore(t, dir, log, Migrations()[:1])
	upgrade := func(version int) {
		t.Helper()
		if err := db.Stop(t.Context()); err != nil {
			t.Fatal(err)
		}
		db = openStore(t, dir, log, Migrations()[:version])
	}
	if err := exec(db, fmt.Sprintf(insert, "", 1, "")); err != nil {
		t.Fatal(err)
	}
	upgrade(3)
	if err := exec(db, `INSERT INTO ad_records VALUES (9, -5, 6, 7, 8, 'Mika', 'mika', 'maybe', 'unsure', 'review', 'failed', 'banned', 1, 10, 'bio', 'about me')`); err != nil {
		t.Fatal(err)
	}
	schema := `SELECT sql FROM sqlite_schema WHERE type = 'index' AND tbl_name = 'ad_records' AND sql IS NOT NULL
		UNION ALL SELECT concat_ws(' ', cid, name, type, "notnull", dflt_value, pk) FROM pragma_table_info('ad_records')`
	before := (&fixture{t: t, db: db}).rows(schema)
	if err := exec(db, `INSERT INTO ad_records (id, chat_id, user_id, message_id, sent_at, name, username, text, kind, source, message_state, member_state)
		VALUES (20, 1, 2, 3, 4, '', '', '', 'ad', 'model', 'kept', 'none'); DELETE FROM ad_records WHERE id = 20`); err != nil {
		t.Fatal(err)
	}
	upgrade(4)
	if err := exec(db, `UPDATE ad_records SET edited_at = 11 WHERE id = 9`); err != nil {
		t.Fatal(err)
	}
	upgrade(len(Migrations()))
	f := &fixture{t: t, db: db}
	requireEqual(t, "records", f.rows(`SELECT concat_ws('|', id, chat_id, user_id, message_id, sent_at, name, username, text, kind, source,
		message_state, member_state, dismissed, handled_by, part, bio, edited_at, channel, content) FROM ad_records ORDER BY id`), []string{
		"1|1|2|1|3|||buy|ad|model|kept|none|0|0|text||0||text", "9|-5|6|7|8|Mika|mika|maybe|unsure|review|failed|banned|1|10|bio|about me|11||text",
	})
	requireEqual(t, "columns and indexes", f.rows(schema), append(before, "16 edited_at INTEGER 1 0 0", "17 channel TEXT 1 '' 0",
		"18 content TEXT 1 'text' 0"))
	if err := exec(db, fmt.Sprintf(insert, "", 2, "")); err != nil {
		t.Fatal(err)
	}
	// An open page may still ask for a deleted record, which must not be someone else's by now.
	requireEqual(t, "next ID", f.rows(`SELECT CAST(max(id) AS TEXT) FROM ad_records`), []string{"21"})
	if err := exec(db, fmt.Sprintf(insert, ", part", 3, ", 'photo'")); err == nil {
		t.Error("an unknown part was stored")
	}
	if err := exec(db, fmt.Sprintf(insert, ", content", 3, ", 'photo'")); err == nil {
		t.Error("an unknown content was stored")
	}
}

func TestUpgradeExemptsOnlyDismissedSenders(t *testing.T) {
	dir := storetest.TempDir(t)
	log := slog.New(slog.DiscardHandler)
	old := openStore(t, dir, log, Migrations()[:2])
	if err := old.WriteWait(t.Context(), func(tx *sql.Tx) error {
		_, err := tx.Exec(`INSERT INTO ad_passed VALUES (1, 10), (1, 11), (1, 12), (2, 10);
			INSERT INTO ad_records (chat_id, user_id, message_id, sent_at, name, username, text, kind, source, message_state, member_state, dismissed)
			VALUES (1, 10, 1, 3, '', '', 'buy', 'ad', 'model', 'kept', 'none', 1), (1, 10, 2, 3, '', '', 'buy', 'ad', 'model', 'kept', 'none', 1),
				(1, 11, 3, 3, '', '', 'buy', 'ad', 'model', 'kept', 'none', 0), (1, 13, 4, 3, '', '', 'buy', 'ad', 'model', 'kept', 'none', 1)`)
		return err
	}); err != nil {
		t.Fatal(err)
	}
	if err := old.Stop(t.Context()); err != nil {
		t.Fatal(err)
	}
	f := &fixture{t: t, db: openStore(t, dir, log, Migrations())}
	requireEqual(t, "exempt", f.rows(exemptRows), []string{"1 10"})
	requireEqual(t, "bios", f.rows(`SELECT DISTINCT bio FROM ad_records`), []string{""})
}

func TestNothingIsStoredAfterDeletion(t *testing.T) {
	stages := map[string]func(*fixture) *checkpoint{
		"check":                  func(f *fixture) *checkpoint { return &f.classifier.checks },
		"lookup":                 func(f *fixture) *checkpoint { return &f.telegram.lookups },
		"wait":                   func(f *fixture) *checkpoint { return &f.classifier.slots },
		"review":                 func(f *fixture) *checkpoint { return &f.classifier.reviews },
		"lookup between reviews": func(f *fixture) *checkpoint { return &f.telegram.lookups },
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
				f.classifier.review = classifier.Unsure
				text, first := "maybe, see my bio", []string{"maybe, see my bio|Mika Lind|see my channel"}
				if stage == "lookup between reviews" {
					text, first = "maybe in my space", []string{"maybe in my space|Mika Lind|"}
				}
				release := f.heldAt(point(f), text, newcomer)
				f.say(group, newcomer, "maybe later")
				f.barrier()
				test.during(f)
				release()
				f.settle()
				var records, reviewed []string
				if test.keeps || stage == "review" || stage == "lookup between reviews" {
					reviewed = first
				}
				if test.keeps {
					if stage == "lookup between reviews" {
						reviewed = append(reviewed, "maybe in my space|Mika Lind|see my channel")
					}
					records = []string{"7001 unsure review kept none " + text, "7001 unsure review kept none maybe later"}
					reviewed = append(reviewed, "maybe later|Mika Lind|")
				}
				requireEqual(t, "records", f.records(), records)
				requireEqual(t, "reviewed", f.classifier.reviewed, reviewed)
			})
		}
	}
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
	for _, id := range []int64{newcomer, regular} {
		f.say(group, id, "buy")
		f.settle()
		f.exempt(group, id)
	}
	if err := f.ads.DeleteUser(t.Context(), newcomer); err != nil {
		t.Fatal(err)
	}
	requireEqual(t, "records", f.records(), []string{"7002 ad model kept none buy"})
	requireEqual(t, "exempt", f.rows(exemptRows), []string{fmt.Sprint(group, " ", regular)})
	f.say(group, newcomer, "buy again")
	f.say(group, regular, "buy again")
	f.settle()
	requireEqual(t, "records", f.records(), []string{"7002 ad model kept none buy", "7001 ad model kept none buy again"})
}

func TestPurgeChat(t *testing.T) {
	f := newFixture(t)
	f.configure(otherGroup, `{"enabled":true}`)
	for _, chat := range []int64{group, otherGroup} {
		f.say(chat, newcomer, "buy")
		f.settle()
		f.exempt(chat, newcomer)
	}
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
	requireEqual(t, "exempt", f.rows(exemptRows), rest)
	requireEqual(t, "records", f.rows(`SELECT chat_id || ' ' || user_id FROM ad_records`), rest)
	speak("purged")
	texts := f.classifier.texts()
	slices.Sort(texts)
	requireEqual(t, "checked", texts, []string{"buy", "buy", "purged"})
}

func TestDeletionInBatches(t *testing.T) {
	const rows = 2*batchRows + 1
	const remaining = `SELECT (SELECT COUNT(*) FROM ad_exempt) || ' ' || COUNT(*) || ' ' || COUNT(NULLIF(handled_by, 0)) FROM ad_records`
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
				return f.rows(`SELECT CAST(COUNT(*) AS TEXT) FROM ad_exempt`)[0] == fmt.Sprint(rows)
			})
		}, contract.ErrAborted, fmt.Sprint(rows-batchRows, " ", rows, " ", rows)},
	} {
		t.Run(name, func(t *testing.T) {
			f := newFixture(t)
			if err := f.db.WriteWait(t.Context(), func(tx *sql.Tx) error {
				for i := range rows {
					if err := saveExemption(keyOf(group, newcomer+int64(i)))(tx); err != nil {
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
	return record{message: message{chatID: chatID, userID: newcomer, id: id, sentAt: sentAt, content: plainText, text: "buy"},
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

func TestMemberModel(t *testing.T) {
	for seed := range uint64(20) {
		t.Run(fmt.Sprint(seed), func(t *testing.T) {
			random := rand.New(rand.NewPCG(seed, 1))
			f := newFixture(t)
			// Every message is checked while the feature is on, unless its sender is exempt. A profile is looked up for an ad
			// and, once a day, for another message. Whoever joins or leaves starts over.
			type person struct {
				present, exempt bool
				lookedAt        time.Time
			}
			model := map[int64]*person{newcomer: {}, newcomer + 1: {}, newcomer + 2: {present: true}}
			enabled := true
			var want []string
			lookups := 0
			for step := range 150 {
				id := newcomer + random.Int64N(3)
				p, text := model[id], fmt.Sprint(id, " ", step)
				switch random.IntN(10) {
				case 0, 1:
					if p.present {
						f.leave(group, id)
					} else {
						f.join(group, id)
					}
					*p = person{present: !p.present}
				case 2:
					f.change(group, member(id), restricted(id, true))
				case 3:
					enabled = !enabled
					f.configure(group, fmt.Sprintf(`{"enabled":%t}`, enabled))
				case 4:
					f.exempt(group, id)
					p.exempt = true
				case 5:
					f.clock.advance(7 * time.Hour)
				default:
					isAd := random.IntN(2) == 0
					if isAd {
						text = "buy " + text
					}
					if random.IntN(3) == 0 {
						f.edit(group, user(id), 1000+step, text)
					} else {
						f.say(group, id, text)
					}
					if enabled && !p.exempt {
						want = append(want, text)
						now := f.clock.Now()
						if isDue := now.Sub(p.lookedAt) >= 24*time.Hour; isAd || isDue {
							lookups++
							if !isAd {
								p.lookedAt = now
							}
						}
					}
				}
				f.settle()
			}
			requireEqual(t, "checked", f.classifier.texts(), want)
			if f.telegram.looked != lookups {
				t.Errorf("%d lookups, want %d", f.telegram.looked, lookups)
			}
			var rows []string
			for id := newcomer; id < newcomer+3; id++ {
				if model[id].exempt {
					rows = append(rows, fmt.Sprint(group, " ", id))
				}
			}
			requireEqual(t, "exempt", f.rows(exemptRows), rows)
		})
	}
}
