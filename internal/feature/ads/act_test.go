package ads

import (
	"context"
	"fmt"
	"slices"
	"testing"
	"time"

	"github.com/INKCR0W/yabot/internal/platform/classifier"
	"github.com/INKCR0W/yabot/internal/tenant/authz"
	"github.com/INKCR0W/yabot/internal/tenant/chats"
	"github.com/INKCR0W/yabot/internal/tenant/moderation"
	"github.com/INKCR0W/yabot/internal/tenant/peerlist"
)

const handledRows = `SELECT kind || ' ' || message_state || ' ' || member_state FROM ad_records ORDER BY id`

func TestActions(t *testing.T) {
	reply := func(description string) string {
		return fmt.Sprintf(`{"ok":false,"error_code":400,"description":%q}`, "Bad Request: "+description)
	}
	for name, test := range map[string]struct {
		configure, text, deleteReply string
		outcome                      moderation.Outcome
		banErr                       error
		want                         string
		deletes, bans                bool
	}{
		"ad is only recorded":       {configure: `{"on_adult":"delete"}`, text: "buy", want: "ad kept none"},
		"ad is deleted":             {configure: `{"on_ad":"delete"}`, text: "buy", want: "ad deleted none", deletes: true},
		"sender is banned":          {configure: `{"on_ad":"ban"}`, text: "buy", want: "ad deleted banned", deletes: true, bans: true},
		"banned without AI review":  {configure: `{"on_ad":"ban","review":false}`, text: "buy", want: "ad deleted banned", deletes: true, bans: true},
		"adult is deleted":          {configure: `{"on_ad":"ban","on_adult":"delete"}`, text: "nsfw", want: "adult deleted none", deletes: true},
		"adult is only recorded":    {configure: `{"on_ad":"ban","on_adult":"record"}`, text: "nsfw", want: "adult kept none"},
		"unsure is never handled":   {configure: `{"on_ad":"ban","on_adult":"delete"}`, text: "maybe", want: "unsure kept none"},
		"message is already gone":   {configure: `{"on_ad":"delete"}`, text: "buy", deleteReply: reply("message to delete not found"), want: "ad deleted none", deletes: true},
		"message cannot be deleted": {configure: `{"on_ad":"ban"}`, text: "buy", deleteReply: reply("message can't be deleted"), want: "ad failed banned", deletes: true, bans: true},
		"no right to delete":        {configure: `{"on_ad":"delete"}`, text: "buy", deleteReply: reply("not enough rights"), want: "ad failed none", deletes: true},
		"sender has left":           {configure: `{"on_ad":"ban"}`, text: "buy", outcome: moderation.Absent, want: "ad deleted banned", deletes: true, bans: true},
		"sender is not removed":     {configure: `{"on_ad":"ban"}`, text: "buy", outcome: moderation.NoPermission, want: "ad deleted failed", deletes: true, bans: true},
		"removal is not confirmed":  {configure: `{"on_ad":"ban"}`, text: "buy", outcome: moderation.Unconfirmed, want: "ad deleted failed", deletes: true, bans: true},
		"sender becomes an admin":   {configure: `{"on_ad":"ban"}`, text: "buy", outcome: moderation.TargetAdmin, want: "ad kept none"},
		"blacklist is full":         {configure: `{"on_ad":"ban"}`, text: "buy", banErr: peerlist.ErrFull, want: "ad deleted failed", deletes: true},
	} {
		t.Run(name, func(t *testing.T) {
			f := newFixture(t)
			f.classifier.review = classifier.Unsure
			f.telegram.deleteReply = test.deleteReply
			f.moderation.err = test.banErr
			if test.outcome != "" {
				f.moderation.outcome = test.outcome
			}
			f.configure(group, test.configure)
			f.say(group, newcomer, test.text)
			f.settle()
			requireEqual(t, "records", f.rows(handledRows), []string{test.want})
			var deleted, banned []string
			if test.deletes {
				deleted = []string{fmt.Sprint(group, " ", f.nextID-1)}
			}
			if test.bans {
				banned = []string{fmt.Sprint(group, " ", newcomer)}
			}
			requireEqual(t, "deleted", f.telegram.deleted, deleted)
			requireEqual(t, "blacklist", f.moderation.blacklisted(), banned)
		})
	}
}

func TestActionsAreCounted(t *testing.T) {
	f := newFixture(t)
	f.configure(group, `{"on_ad":"ban"}`)
	f.say(group, newcomer, "buy")
	f.settle()
	f.telegram.deleteReply = `{"ok":false,"error_code":400,"description":"Bad Request: message can't be deleted"}`
	f.moderation.err = peerlist.ErrFull
	f.say(group, regular, "buy")
	f.settle()
	for _, labels := range []string{`action="ban",outcome="removed"`, `action="ban",outcome="error"`, `action="delete",outcome="ok"`, `action="delete",outcome="failed"`} {
		if got := f.counter("yabot_ads_actions_total{" + labels + "}"); got != 1 {
			t.Errorf("%s = %d, want 1", labels, got)
		}
	}
}

func TestActionsFollowTheCurrentSettings(t *testing.T) {
	for name, test := range map[string]struct {
		during func(*fixture)
		want   []string
	}{
		"nothing changes":     {func(*fixture) {}, []string{"ad deleted banned"}},
		"only delete now":     {func(f *fixture) { f.configure(group, `{"on_ad":"delete"}`) }, []string{"ad deleted none"}},
		"only record now":     {func(f *fixture) { f.configure(group, `{"on_ad":"record"}`) }, []string{"ad kept none"}},
		"turned off now":      {func(f *fixture) { f.configure(group, `{"enabled":false}`) }, []string{"ad kept none"}},
		"the bot was removed": {func(f *fixture) { f.chats.set(group, func(c *chats.ChatSnapshot) { c.State = chats.Removed }) }, nil},
		"the bot came back":   {func(f *fixture) { f.chats.set(group, func(c *chats.ChatSnapshot) { c.MemberEpoch++ }) }, nil},
	} {
		t.Run(name, func(t *testing.T) {
			f := newFixture(t)
			f.configure(group, `{"on_ad":"ban"}`)
			release := f.held("buy")
			test.during(f)
			release()
			f.settle()
			requireEqual(t, "records", f.rows(handledRows), test.want)
			acted := slices.Contains(test.want, "ad deleted banned") || slices.Contains(test.want, "ad deleted none")
			if deleted := len(f.telegram.deleted) != 0; deleted != acted {
				t.Errorf("deleted = %q, want something deleted: %t", f.telegram.deleted, acted)
			}
		})
	}
}

func TestNobodyIsBannedOnceTheBotIsRemoved(t *testing.T) {
	f := newFixture(t)
	f.moderation.onBan = func() { f.chats.set(group, func(c *chats.ChatSnapshot) { c.State = chats.Removed }) }
	f.configure(group, `{"on_ad":"ban"}`)
	f.say(group, newcomer, "buy")
	f.settle()
	requireEqual(t, "blacklist", f.moderation.blacklisted(), nil)
	requireEqual(t, "records", f.rows(handledRows), nil)
}

func TestAdministratorsAreNotPunished(t *testing.T) {
	f := newFixture(t)
	f.members.set(newcomer, authz.Member{Admin: true, Present: true})
	f.configure(group, `{"on_ad":"ban","on_adult":"delete"}`)
	f.say(group, newcomer, "buy")
	f.settle()
	requireEqual(t, "deleted", f.telegram.deleted, nil)
	requireEqual(t, "blacklist", f.moderation.blacklisted(), nil)
}

func TestDeletingTheirDataDoesNotSaveTheSender(t *testing.T) {
	f := newFixture(t)
	f.configure(group, `{"on_ad":"ban"}`)
	release := f.held("buy")
	end := f.gate.Begin(newcomer)
	if err := f.ads.DeleteUser(t.Context(), newcomer); err != nil {
		t.Fatal(err)
	}
	end()
	release()
	f.settle()
	requireEqual(t, "blacklist", f.moderation.blacklisted(), []string{fmt.Sprint(group, " ", newcomer)})
	requireEqual(t, "records", f.rows(handledRows), nil)
}

func TestStopEndsDeletions(t *testing.T) {
	f := newFixture(t)
	f.configure(group, `{"on_ad":"delete"}`)
	gate, arrived := f.telegram.deletes.close()
	defer close(gate)
	f.say(group, newcomer, "buy")
	<-arrived
	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()
	if err := f.ads.Stop(ctx); err != nil {
		t.Errorf("Stop = %v", err)
	}
	f.settle()
	requireEqual(t, "records", f.rows(handledRows), []string{"ad failed none"})
}

func TestSummary(t *testing.T) {
	f := newFixture(t)
	for _, test := range []struct {
		configure string
		rights    chats.BotRights
		want      string
	}{
		{`{"enabled":false}`, 0, "Off"},
		{`{"enabled":true}`, 0, "Record only"},
		{`{"on_ad":"delete"}`, chats.DeleteMessages, "Deletes ads"},
		{`{"on_ad":"delete"}`, chats.RestrictMembers, "Can’t delete messages: right missing"},
		{`{"on_ad":"ban"}`, chats.DeleteMessages, "Deletes ads and bans"},
		{`{"on_ad":"ban"}`, 0, "Can’t delete messages: right missing"},
		{`{"on_ad":"record","on_adult":"delete"}`, 0, "Can’t delete messages: right missing"},
		{`{"enabled":false}`, 0, "Off"},
	} {
		f.configure(group, test.configure)
		f.chats.set(group, func(c *chats.ChatSnapshot) { c.BotRights = test.rights })
		if got, shown := f.ads.Summary(t.Context(), group, "en"); !shown || len(got.Lines) != 1 || got.Lines[0] != test.want {
			t.Errorf("after %s with rights %b: summary = %+v, want %q", test.configure, test.rights, got, test.want)
		}
	}
}
