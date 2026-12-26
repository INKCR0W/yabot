package ads

import (
	"cmp"
	"errors"
	"fmt"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/a0love/yabot/internal/platform/classifier"
	"github.com/a0love/yabot/internal/platform/dispatch"
	"github.com/a0love/yabot/internal/platform/store/storetest"
	"github.com/a0love/yabot/internal/tenant/authz"
	"github.com/a0love/yabot/internal/tenant/chats"
	"github.com/a0love/yabot/internal/tenant/contract"
	"github.com/a0love/yabot/internal/tenant/moderation"
)

const shopReply = `{"ok":true,"result":{"id":-100700,"type":"channel","title":"Shop","description":"best\n prices",
	"pinned_message":{"message_id":1,"date":1,"chat":{"id":-100700,"type":"channel"},"text":"new"}}}`

// What Telegram answers about a channel that has no description, and about one it does not tell anything about.
const (
	plainShop  = `{"ok":true,"result":{"id":-100700,"type":"channel","title":"Shop"}}`
	closedShop = `{"ok":false,"error_code":403,"description":"Forbidden: bot is not a member of the channel chat"}`
)

const profileRecords = `SELECT kind || ' ' || part || ' ' || source || ' ' || message_state || ' ' || member_state || ' ' || text || '|' || bio || '|' ||
	replace(channel, char(10), '/') FROM ad_records ORDER BY id`

func (f *fixture) looks(outcome string) uint64 {
	return f.counter(fmt.Sprintf(`yabot_ads_daily_profiles_total{outcome=%q}`, outcome))
}

func (f *fixture) greet(chatID, userID int64) {
	f.say(chatID, userID, "hello")
	f.settle()
}

func TestProfilesOfHarmlessMessages(t *testing.T) {
	for name, test := range map[string]struct {
		bio, title, channel, configure string
		prepare                        func(*fixture)
		review                         classifier.Verdict
		part                           classifier.Part // Of the review.
		reviewErr                      error
		looks, reviewed                []string
		want                           []string // Records.
		outcome                        string
		lookups                        int
	}{
		"ad in the bio": {bio: "maybe money", review: classifier.Yes, part: classifier.Bio, looks: []string{"||maybe money"},
			reviewed: []string{"hello|Mika Lind|maybe money"}, want: []string{"ad bio review kept none hello|maybe money|"}, outcome: "ad", lookups: 1},
		"ad in the title of the channel": {bio: "-", title: "maybe  a\nshop", channel: shopReply, review: classifier.Yes, part: classifier.Channel,
			looks: []string{"|||maybe a shop"}, reviewed: []string{"hello|Mika Lind||maybe a shop/best prices/new"},
			want: []string{"ad channel review kept none hello||maybe a shop/best prices/new"}, outcome: "ad", lookups: 2},
		"unsure": {bio: "maybe money", channel: shopReply, review: classifier.Unsure, part: classifier.Bio, looks: []string{"||maybe money|Shop"},
			reviewed: []string{"hello|Mika Lind|maybe money|Shop/best prices/new"},
			want:     []string{"unsure bio review kept none hello|maybe money|Shop/best prices/new"}, outcome: "unsure", lookups: 2},
		"harmless": {bio: "my blog", channel: shopReply, looks: []string{"||my blog|Shop"}, outcome: "normal", lookups: 1},
		"harmless to the AI": {bio: "maybe money", review: classifier.No, looks: []string{"||maybe money"},
			reviewed: []string{"hello|Mika Lind|maybe money"}, outcome: "normal", lookups: 1},
		"empty":             {bio: "-", outcome: "empty", lookups: 1},
		"unknown":           {prepare: func(f *fixture) { f.telegram.fail = true }, outcome: "error", lookups: 1},
		"check fails":       {bio: "broken", looks: []string{"||broken"}, outcome: "error", lookups: 1},
		"review fails":      {bio: "maybe money", reviewErr: errors.New("status 502"), looks: []string{"||maybe money"}, reviewed: []string{"hello|Mika Lind|maybe money"}, outcome: "error", lookups: 1},
		"no AI service":     {bio: "maybe money", reviewErr: classifier.ErrReviewDisabled, looks: []string{"||maybe money"}, reviewed: []string{"hello|Mika Lind|maybe money"}, outcome: "error", lookups: 1},
		"review turned off": {bio: "maybe money", configure: `{"review":false}`},
		"exempt":            {bio: "maybe money", prepare: func(f *fixture) { f.exempt(group, newcomer) }},
		"administrator": {bio: "maybe money", channel: shopReply, looks: []string{"||maybe money|Shop"}, outcome: "admin", lookups: 1,
			prepare: func(f *fixture) { f.members.set(newcomer, authz.Member{Admin: true, Present: true}) }},
		"unknown member": {bio: "maybe money", looks: []string{"||maybe money"}, outcome: "unknown_sender", lookups: 1,
			prepare: func(f *fixture) { f.members.fail(authz.ErrUnavailable) }},
		"commenter from outside": {bio: "maybe money", review: classifier.Yes, part: classifier.Bio, looks: []string{"||maybe money"},
			prepare:  func(f *fixture) { f.members.set(newcomer, authz.Member{}) },
			reviewed: []string{"hello|Mika Lind|maybe money"}, want: []string{"ad bio review kept none hello|maybe money|"}, outcome: "ad", lookups: 1},
	} {
		t.Run(name, func(t *testing.T) {
			f := newFixture(t)
			f.telegram.bio, f.telegram.title, f.telegram.channel = test.bio, test.title, test.channel
			f.classifier.review, f.classifier.part, f.classifier.reviewErr = test.review, test.part, test.reviewErr
			if test.configure != "" {
				f.configure(group, test.configure)
			}
			if test.prepare != nil {
				test.prepare(f)
			}
			f.greet(group, newcomer)
			requireEqual(t, "profiles checked", f.classifier.looks, test.looks)
			requireEqual(t, "reviewed", f.classifier.reviewed, test.reviewed)
			requireEqual(t, "records", f.rows(profileRecords), test.want)
			if f.telegram.looked != test.lookups {
				t.Errorf("%d lookups, want %d", f.telegram.looked, test.lookups)
			}
			if test.outcome != "" && f.looks(test.outcome) != 1 {
				t.Errorf("the look is not counted as %s", test.outcome)
			}
			if log := f.log.String(); strings.Contains(log, "maybe") || strings.Contains(log, "Shop") || strings.Contains(log, "Mika") || strings.Contains(log, "hello") {
				t.Errorf("log contains the message or the profile: %s", log)
			}
		})
	}
}

func TestProfilesAreLookedAtOnceADay(t *testing.T) {
	f := newFixture(t)
	f.configure(otherGroup, `{"enabled":true}`)
	require := func(when string, lookups int, looks ...string) {
		t.Helper()
		if f.telegram.looked != lookups {
			t.Errorf("%s: %d lookups, want %d", when, f.telegram.looked, lookups)
		}
		requireEqual(t, "profiles checked "+when, f.classifier.looks, looks)
	}
	f.telegram.bio = "my blog"
	f.greet(group, newcomer)
	f.greet(group, newcomer)
	require("the same day", 1, "||my blog")
	f.greet(otherGroup, newcomer)
	f.greet(group, regular)
	require("elsewhere", 3, "||my blog", "||my blog", "||see my channel")

	f.telegram.bio = "maybe money"
	f.classifier.review, f.classifier.part = classifier.Yes, classifier.Bio
	f.clock.advance(24*time.Hour - time.Second)
	f.greet(group, newcomer)
	require("almost a day later", 3, "||my blog", "||my blog", "||see my channel")
	requireEqual(t, "records", f.records(), nil)
	f.clock.advance(time.Second)
	f.greet(group, newcomer)
	f.greet(group, regular)
	require("a day later", 5, "||my blog", "||my blog", "||see my channel", "||maybe money")
	if n := f.looks("unchanged"); n != 1 {
		t.Errorf("%d profiles unchanged, want 1", n)
	}
	requireEqual(t, "records", f.records(), []string{"7001 ad review kept none hello"})
}

func TestFindingsInProfilesAreHandledBySettings(t *testing.T) {
	deleted, banned := []string{"-100500 1"}, []string{"-100500 7001"}
	for name, test := range map[string]struct {
		configure          string
		review             classifier.Verdict
		adult              bool
		during             func(*fixture) // While the AI decides.
		want               string         // The record, up to the text.
		deleted, blacklist []string
	}{
		"ad, record":            {configure: `{"on_ad":"record"}`, review: classifier.Yes, want: "ad bio review kept none"},
		"ad, delete":            {configure: `{"on_ad":"delete"}`, review: classifier.Yes, want: "ad bio review deleted none", deleted: deleted},
		"ad, ban":               {configure: `{"on_ad":"ban"}`, review: classifier.Yes, want: "ad bio review deleted banned", deleted: deleted, blacklist: banned},
		"unsure, ban":           {configure: `{"on_ad":"ban"}`, review: classifier.Unsure, want: "unsure bio review kept none"},
		"normal, ban":           {configure: `{"on_ad":"ban"}`, review: classifier.No},
		"adult content, allow":  {configure: `{"on_ad":"ban"}`, review: classifier.No, adult: true},
		"adult content, record": {configure: `{"on_ad":"ban","on_adult":"record"}`, review: classifier.No, adult: true, want: "adult text review kept none"},
		"adult content, delete": {configure: `{"on_adult":"delete"}`, review: classifier.No, adult: true, want: "adult text review deleted none", deleted: deleted},
		"no longer banning": {configure: `{"on_ad":"ban"}`, review: classifier.Yes, want: "ad bio review kept none",
			during: func(f *fixture) { f.configure(group, `{"on_ad":"record"}`) }},
		"turned off": {configure: `{"on_ad":"ban"}`, review: classifier.Yes, want: "ad bio review kept none",
			during: func(f *fixture) { f.configure(group, `{"enabled":false}`) }},
		"administrator by now": {configure: `{"on_ad":"ban"}`, review: classifier.Yes, want: "ad bio review kept none",
			during: func(f *fixture) { f.moderation.outcome = moderation.TargetAdmin }},
		"bot gone": {configure: `{"on_ad":"ban"}`, review: classifier.Yes,
			during: func(f *fixture) { f.chats.set(group, func(c *chats.ChatSnapshot) { c.State = chats.Removed }) }},
		"sender deletes their data": {configure: `{"on_ad":"ban"}`, review: classifier.Yes, deleted: deleted, blacklist: banned,
			during: func(f *fixture) { f.gate.Begin(newcomer)() }},
	} {
		t.Run(name, func(t *testing.T) {
			f := newFixture(t)
			f.telegram.bio = "maybe money"
			f.classifier.review, f.classifier.part, f.classifier.adult = test.review, classifier.Bio, test.adult
			f.configure(group, test.configure)
			f.nextID = 0
			release := f.heldAt(&f.classifier.reviews, "hello", newcomer)
			if test.during != nil {
				test.during(f)
			}
			release()
			f.settle()
			var want []string
			if test.want != "" {
				want = []string{test.want + " hello|maybe money|"}
			}
			requireEqual(t, "records", f.rows(profileRecords), want)
			requireEqual(t, "deleted", f.telegram.deleted, test.deleted)
			requireEqual(t, "blacklist", f.moderation.blacklisted(), test.blacklist)
			if kind, _, _ := strings.Cut(test.want, " "); kind != "" {
				if f.counter(fmt.Sprintf(`yabot_ads_checks_total{outcome=%q}`, kind)) != 1 || f.counter(`yabot_ads_checks_total{outcome="normal"}`) != 0 {
					t.Errorf("the check is not counted once, as %s", kind)
				}
			}
		})
	}
}

// The sender writes on three days without changing their profile, and after the first the AI finds an ad in any case.
func TestWhichProfilesAreJudgedAgain(t *testing.T) {
	const checked = "||maybe money"
	for name, test := range map[string]struct {
		configure       string
		first           classifier.Verdict
		adult           bool
		looks, reviewed int      // Within three days.
		want            []string // Records.
	}{
		"normal": {configure: `{"on_ad":"ban"}`, first: classifier.No, looks: 1, reviewed: 1},
		"unsure": {configure: `{"on_ad":"ban"}`, first: classifier.Unsure, looks: 1, reviewed: 1, want: []string{"unsure kept none"}},
		"adult content": {configure: `{"on_adult":"delete"}`, first: classifier.No, adult: true, looks: 3, reviewed: 3,
			want: []string{"adult deleted none", "adult deleted none", "adult deleted none"}},
		"ad, record": {configure: `{"on_ad":"record"}`, first: classifier.Yes, looks: 3, reviewed: 1, want: []string{"ad kept none"}},
		"ad, delete": {configure: `{"on_ad":"delete"}`, first: classifier.Yes, looks: 3, reviewed: 3,
			want: []string{"ad deleted none", "ad deleted none", "ad deleted none"}},
		"ad, ban": {configure: `{"on_ad":"ban"}`, first: classifier.Yes, looks: 3, reviewed: 3,
			want: []string{"ad deleted banned", "ad deleted banned", "ad deleted banned"}},
	} {
		t.Run(name, func(t *testing.T) {
			f := newFixture(t)
			f.telegram.bio, f.classifier.review, f.classifier.part, f.classifier.adult = "maybe money", test.first, classifier.Bio, test.adult
			f.configure(group, test.configure)
			for range 3 {
				f.greet(group, newcomer)
				f.greet(group, newcomer) // Too early for another look.
				f.clock.advance(24 * time.Hour)
				if test.first != classifier.Yes && !test.adult {
					f.classifier.review = classifier.Yes
				}
			}
			requireEqual(t, "profiles checked", f.classifier.looks, slices.Repeat([]string{checked}, test.looks))
			if n := len(f.classifier.reviewed); n != test.reviewed {
				t.Errorf("%d reviews, want %d", n, test.reviewed)
			}
			requireEqual(t, "records", f.rows(`SELECT kind || ' ' || message_state || ' ' || member_state FROM ad_records ORDER BY id`), test.want)
		})
	}
}

func TestChangedProfilesAreJudged(t *testing.T) {
	f := newFixture(t)
	f.classifier.part = classifier.Channel
	day := func(bio, title string, review classifier.Verdict) {
		t.Helper()
		f.telegram.bio, f.telegram.title, f.classifier.review = bio, title, review
		f.greet(group, newcomer)
		f.clock.advance(24 * time.Hour)
	}
	f.telegram.channel = shopReply
	day("maybe one", "", classifier.No)
	day("maybe one", "Market", classifier.No)
	day("maybe two", "Market", classifier.Yes)
	day("maybe one", "Market", classifier.No) // Judged harmless before, but not last.
	day("-", "", classifier.Yes)
	f.telegram.channel = ""
	day("-", "", classifier.Yes) // Nothing to judge.
	f.telegram.channel = shopReply
	day("-", "", classifier.Yes)
	day("-", "maybe Market", classifier.Yes)
	requireEqual(t, "profiles checked", f.classifier.looks,
		[]string{"||maybe one|Shop", "||maybe one|Market", "||maybe two|Market", "||maybe one|Market", "|||Shop", "|||maybe Market"})
	requireEqual(t, "records", f.rows(`SELECT bio || '|' || substr(channel, 1, instr(channel, char(10)) - 1) FROM ad_records ORDER BY id`),
		[]string{"maybe two|Market", "|maybe Market"})
}

func TestFailedLooksAreRepeatedTheNextDay(t *testing.T) {
	for name, test := range map[string]struct{ fail, recover func(*fixture) }{
		"lookup": {func(f *fixture) { f.telegram.fail = true }, func(f *fixture) { f.telegram.fail = false }},
		"check":  {func(f *fixture) { f.telegram.bio = "broken" }, func(f *fixture) { f.telegram.bio = "maybe money" }},
		"member": {func(f *fixture) { f.members.fail(authz.ErrUnavailable) }, func(f *fixture) { f.members.fail(nil) }},
		"admin": {func(f *fixture) { f.members.set(newcomer, authz.Member{Admin: true, Present: true}) },
			func(f *fixture) { f.members.set(newcomer, authz.Member{Present: true}) }},
		"review": {func(f *fixture) { f.classifier.reviewErr = errors.New("status 502") }, func(f *fixture) { f.classifier.reviewErr = nil }},
		"channel": {func(f *fixture) { f.telegram.channel, f.classifier.review = closedShop, classifier.No },
			func(f *fixture) { f.telegram.channel, f.classifier.review = shopReply, classifier.Yes }},
	} {
		t.Run(name, func(t *testing.T) {
			f := newFixture(t)
			f.telegram.bio, f.classifier.part = "maybe money", classifier.Bio
			f.classifier.review = classifier.Yes
			test.fail(f)
			f.greet(group, newcomer)
			lookups := f.telegram.looked
			test.recover(f)
			f.greet(group, newcomer)
			if f.telegram.looked != lookups {
				t.Errorf("%d more lookups on the same day", f.telegram.looked-lookups)
			}
			requireEqual(t, "records", f.records(), nil)
			f.clock.advance(24 * time.Hour)
			f.greet(group, newcomer)
			requireEqual(t, "records", f.records(), []string{"7001 ad review kept none hello"})
		})
	}
}

func TestFailedLooksKeepTheLastVerdict(t *testing.T) {
	f := newFixture(t)
	f.telegram.bio, f.classifier.part, f.classifier.review = "maybe money", classifier.Bio, classifier.No
	for _, isDown := range []bool{false, true, false} {
		f.telegram.fail = isDown
		f.greet(group, newcomer)
		f.classifier.review = classifier.Yes
		f.clock.advance(24 * time.Hour)
	}
	requireEqual(t, "profiles checked", f.classifier.looks, []string{"||maybe money"})
	requireEqual(t, "records", f.records(), nil)
}

func TestEarlierRecordsOfAProfile(t *testing.T) {
	for name, test := range map[string]struct {
		configure string
		part      classifier.Part
		want      []string // Records of the bio in the group after a restart.
	}{
		"record":          {`{"on_ad":"record"}`, classifier.Bio, []string{"kept none"}},
		"record, channel": {`{"on_ad":"record"}`, classifier.Channel, []string{"kept none"}},
		"delete":          {`{"on_ad":"delete"}`, classifier.Bio, []string{"deleted none", "deleted none"}},
		"ban":             {`{"on_ad":"ban"}`, classifier.Bio, []string{"deleted banned", "deleted banned"}},
	} {
		t.Run(name, func(t *testing.T) {
			dir := storetest.TempDir(t)
			start := func(name string, run func(*fixture)) {
				t.Run(name, func(t *testing.T) {
					f := newFixtureIn(t, dir, true)
					f.telegram.bio, f.classifier.review, f.classifier.part = "maybe money", classifier.Yes, test.part
					run(f)
				})
			}
			const recorded = `SELECT message_state || ' ' || member_state FROM ad_records WHERE chat_id = ? AND bio = ? ORDER BY id`
			start("before", func(f *fixture) {
				f.configure(group, test.configure)
				f.configure(otherGroup, `{"enabled":true}`)
				f.greet(group, newcomer)
				requireEqual(f.t, "records", f.rows(recorded, group, "maybe money"), test.want[:1])
			})
			start("after", func(f *fixture) {
				f.nextID = 100
				f.greet(group, newcomer)
				requireEqual(f.t, "records", f.rows(recorded, group, "maybe money"), test.want)
				if n, want := f.looks("repeated"), uint64(2-len(test.want)); n != want {
					f.t.Errorf("%d looks counted as repeated, want %d", n, want)
				}
				f.greet(otherGroup, newcomer)
				requireEqual(f.t, "records of the other group", f.rows(recorded, otherGroup, "maybe money"), []string{"kept none"})
				f.clock.advance(24 * time.Hour)
				f.telegram.bio = "maybe more money"
				f.greet(group, newcomer)
				requireEqual(f.t, "records of the new bio", f.rows(recorded, group, "maybe more money"), test.want[:1])
			})
		})
	}
}

func TestOnlyWhatTheAIFoundInTheProfileCountsAsRepeated(t *testing.T) {
	f := newFixture(t)
	f.telegram.bio, f.classifier.review = "maybe money", classifier.Yes
	f.classifier.reviewErr = errors.New("status 502")
	f.say(group, newcomer, "see my bio")
	f.say(group, newcomer, "buy this")
	f.settle()
	f.classifier.reviewErr, f.classifier.part = nil, classifier.Bio
	f.greet(group, newcomer)
	requireEqual(t, "records", f.rows(profileRecords), []string{
		"unsure bio model kept none see my bio|maybe money|", "ad text model kept none buy this|maybe money|", "ad bio review kept none hello|maybe money|",
	})
}

func TestLooksAtATimeAreBounded(t *testing.T) {
	const limit = 4
	f := newFixture(t)
	f.configure(otherGroup, `{"enabled":true}`)
	gate, arrived := f.telegram.lookups.close()
	for i := range int64(limit) {
		f.say([]int64{group, otherGroup}[i%2], 8000+i, "hello")
		<-arrived
	}
	f.say(group, newcomer, "hello")
	for deadline := time.Now().Add(10 * time.Second); f.looks("busy") == 0 && time.Now().Before(deadline); {
		time.Sleep(time.Millisecond)
	}
	f.telegram.lookups.open()
	close(gate)
	f.settle()
	if f.looks("busy") != 1 || f.telegram.looked != limit {
		t.Fatalf("%d looks and %d skipped, want %d and 1", f.telegram.looked, f.looks("busy"), limit)
	}
	for i := range 2 * limit {
		f.greet(group, newcomer+int64(i))
	}
	if f.looks("busy") != 1 || f.telegram.looked != 3*limit {
		t.Errorf("%d looks and %d skipped after the others ended, want %d and 1", f.telegram.looked, f.looks("busy"), 3*limit)
	}
}

func TestProfilesJudgedWithAMessage(t *testing.T) {
	const look = "ad deleted banned hello"
	for name, test := range map[string]struct {
		text, channel string
		bio           string             // During the message, instead of "my blog".
		review        classifier.Verdict // Of the message. The AI finds an ad in whatever it is asked afterwards.
		reviewErr     error
		sameDay       bool     // Whether the profile is judged again with the next message,
		nextDay       bool     // or else a day later.
		want          []string // Records of the message.
	}{
		"normal":                               {text: "maybe see my bio", channel: shopReply, review: classifier.No},
		"normal, the AI asked":                 {text: "maybe in my space", channel: plainShop, review: classifier.No},
		"unsure":                               {text: "see my bio", channel: shopReply, review: classifier.Unsure, want: []string{"unsure kept none"}},
		"unsure, the AI asked":                 {text: "maybe in my space", channel: shopReply, review: classifier.Unsure, want: []string{"unsure kept none"}},
		"normal, closed channel":               {text: "see my bio", channel: closedShop, review: classifier.No, nextDay: true},
		"unsure, closed channel":               {text: "see my bio", channel: closedShop, review: classifier.Unsure, nextDay: true, want: []string{"unsure kept none"}},
		"ad":                                   {text: "see my bio", channel: shopReply, review: classifier.Yes, sameDay: true, want: []string{"ad deleted banned"}},
		"normal, closed channel, the AI asked": {text: "maybe in my space", channel: closedShop, review: classifier.No, nextDay: true},
		"review with the profile fails":        {text: "maybe fine in my space", channel: shopReply, bio: "broken", review: classifier.No, sameDay: true},
		"review fails":                         {text: "see my bio", channel: shopReply, reviewErr: errors.New("status 502"), sameDay: true},
	} {
		t.Run(name, func(t *testing.T) {
			f := newFixture(t)
			// The local model finds only the title suspicious.
			f.telegram.bio, f.telegram.title, f.telegram.channel = cmp.Or(test.bio, "my blog"), "maybe Shop", test.channel
			f.classifier.review, f.classifier.reviewErr, f.classifier.part = test.review, test.reviewErr, classifier.Channel
			f.configure(group, `{"on_ad":"ban"}`)
			records := func() []string {
				return f.rows(`SELECT kind || ' ' || message_state || ' ' || member_state || iif(text = 'hello', ' hello', '') FROM ad_records ORDER BY id`)
			}
			f.say(group, newcomer, test.text)
			f.settle()
			requireEqual(t, "records of the message", records(), test.want)
			requireEqual(t, "profiles checked with the message", f.classifier.looks, nil)
			if f.telegram.looked != 2 {
				t.Errorf("%d lookups, want one of the sender and one of the channel", f.telegram.looked)
			}

			f.telegram.bio, f.classifier.review, f.classifier.reviewErr = "my blog", classifier.Yes, nil
			want := test.want
			if test.sameDay {
				want = append(slices.Clone(want), look)
			}
			f.greet(group, newcomer)
			requireEqual(t, "records on the same day", records(), want)
			if test.sameDay {
				return
			}
			f.clock.advance(24 * time.Hour)
			if test.nextDay {
				want = append(slices.Clone(want), look)
			}
			f.greet(group, newcomer)
			requireEqual(t, "records a day later", records(), want)
			f.clock.advance(24 * time.Hour)
			f.telegram.title = "maybe Market"
			f.greet(group, newcomer)
			requireEqual(t, "records of a changed profile", records(), append(slices.Clone(want), look))
		})
	}
}

func TestTheLastVerdictOnAProfileCounts(t *testing.T) {
	for name, change := range map[string]func(*fixture){
		"ad":             func(f *fixture) { f.classifier.review = classifier.Yes },
		"adult content":  func(f *fixture) { f.classifier.review, f.classifier.adult = classifier.No, true },
		"closed channel": func(f *fixture) { f.classifier.review, f.telegram.channel = classifier.No, closedShop },
	} {
		t.Run(name, func(t *testing.T) {
			f := newFixture(t)
			f.telegram.bio, f.telegram.channel = "maybe money", shopReply
			f.classifier.review, f.classifier.part = classifier.Unsure, classifier.Bio
			f.configure(group, `{"on_ad":"delete","on_adult":"record"}`)
			f.greet(group, newcomer)
			change(f)
			f.say(group, newcomer, "see my bio")
			f.greet(group, newcomer)
			requireEqual(t, "profiles checked on the same day", f.classifier.looks, []string{"||maybe money|Shop"})
			f.clock.advance(25 * time.Hour)
			f.greet(group, newcomer)
			requireEqual(t, "profiles checked a day later", f.classifier.looks, []string{"||maybe money|Shop", "||maybe money|Shop"})
		})
	}
}

func TestLooksAreForgotten(t *testing.T) {
	purge := func(chatID int64, isGone bool) func(*fixture) {
		return func(f *fixture) {
			err := f.ads.PurgeChat(f.t.Context(), chatID, func() bool { return isGone })
			if isGone && err != nil || !isGone && !errors.Is(err, contract.ErrAborted) {
				f.t.Errorf("PurgeChat = %v", err)
			}
		}
	}
	erase := func(userID int64) func(*fixture) {
		return func(f *fixture) {
			end := f.gate.Begin(userID)
			defer end()
			if err := f.ads.DeleteUser(f.t.Context(), userID); err != nil {
				f.t.Error(err)
			}
		}
	}
	for name, test := range map[string]struct {
		event     func(*fixture)
		forgotten bool
	}{
		"the sender joins":                {func(f *fixture) { f.join(group, newcomer) }, true},
		"the sender leaves":               {func(f *fixture) { f.leave(group, newcomer) }, true},
		"the sender leaves another":       {func(f *fixture) { f.leave(otherGroup, newcomer) }, false},
		"someone else leaves":             {func(f *fixture) { f.leave(group, regular) }, false},
		"the sender deletes their data":   {erase(newcomer), true},
		"someone else deletes their data": {erase(regular), false},
		"the group is purged":             {purge(group, true), true},
		"another group is purged":         {purge(otherGroup, true), false},
		"the bot is back before a purge":  {purge(group, false), false},
	} {
		t.Run(name, func(t *testing.T) {
			f := newFixture(t)
			f.greet(group, newcomer)
			test.event(f)
			f.settle()
			f.greet(group, newcomer)
			want := []string{"||see my channel"}
			if test.forgotten {
				want = append(want, want[0])
			}
			requireEqual(t, "profiles checked", f.classifier.looks, want)
			if f.telegram.looked != len(want) {
				t.Errorf("%d lookups, want %d", f.telegram.looked, len(want))
			}
		})
	}
}

func TestNothingIsRememberedAfterDeletion(t *testing.T) {
	stages := map[string]struct {
		text  string
		point func(*fixture) *checkpoint
	}{
		"check of the message":            {"hello", func(f *fixture) *checkpoint { return &f.classifier.checks }},
		"lookup":                          {"hello", func(f *fixture) *checkpoint { return &f.telegram.lookups }},
		"check of the profile":            {"hello", func(f *fixture) *checkpoint { return &f.classifier.profiles }},
		"wait":                            {"hello", func(f *fixture) *checkpoint { return &f.classifier.slots }},
		"review":                          {"hello", func(f *fixture) *checkpoint { return &f.classifier.reviews }},
		"review of a message about a bio": {"see my bio", func(f *fixture) *checkpoint { return &f.classifier.reviews }},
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
		"the group is purged": {func(f *fixture) {
			f.chats.set(group, func(c *chats.ChatSnapshot) { c.State = chats.Removed })
			if err := f.ads.PurgeChat(f.t.Context(), group, func() bool { return true }); err != nil {
				f.t.Fatal(err)
			}
		}, false},
	} {
		for stage, at := range stages {
			t.Run(name+" during the "+stage, func(t *testing.T) {
				f := newFixture(t)
				f.telegram.bio, f.classifier.review, f.classifier.part = "maybe money", classifier.Yes, classifier.Bio
				if at.text != "hello" {
					f.classifier.review = classifier.No
				}
				release := f.heldAt(at.point(f), at.text, newcomer)
				test.during(f)
				release()
				f.settle()
				_, remembered := f.ads.looks.bySender[keyOf(group, newcomer)]
				if remembered != test.keeps {
					t.Errorf("remembered = %t, want %t", remembered, test.keeps)
				}
				if n := len(f.records()); n != 0 && !test.keeps {
					t.Errorf("%d records", n)
				}
				if !test.keeps && stage != "review" && stage != "review of a message about a bio" {
					requireEqual(t, "reviewed", f.classifier.reviewed, nil)
				}
			})
		}
	}
}

func TestTurningOffPreventsTheReviewOfAProfile(t *testing.T) {
	for _, change := range []string{`{"enabled":false}`, `{"review":false}`} {
		f := newFixture(t)
		f.telegram.bio, f.classifier.review = "maybe money", classifier.Yes
		release := f.heldAt(&f.classifier.slots, "hello", newcomer)
		f.configure(group, change)
		release()
		f.settle()
		requireEqual(t, "reviewed after "+change, f.classifier.reviewed, nil)
		requireEqual(t, "records after "+change, f.records(), nil)
	}
}

func TestDeletionWaitsForALookBeingStored(t *testing.T) {
	var known looks
	k, deleted, asked := keyOf(group, newcomer), make(chan struct{}), false
	known.put(k, look{at: start}, func() bool {
		asked = true
		go func() {
			known.forgetAll(func(dispatch.Key) bool { return true })
			close(deleted)
		}()
		select {
		case <-deleted:
			t.Error("a deletion got between the question and the entry")
		case <-time.After(50 * time.Millisecond):
		}
		return true
	})
	if !asked {
		t.Fatal("the entry was stored without asking")
	}
	<-deleted
	if known.get(k) != (look{}) {
		t.Error("the entry is still there after the deletion")
	}
}

func TestRememberedLooksAreBounded(t *testing.T) {
	var known looks
	for i := range int64(2*maxLookedAt + 1) {
		k, latest := keyOf(group, i), look{at: start, judged: uint64(i)}
		known.put(k, latest, func() bool { return true })
		if known.get(k) != latest {
			t.Fatalf("entry %d is missing", i)
		}
		if len(known.bySender) > 50_000 {
			t.Fatalf("%d entries, want at most 50000", len(known.bySender))
		}
	}
}
