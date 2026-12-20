package maintainer_test

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"slices"
	"strings"
	"testing"
	"testing/synctest"
	"time"
)

func TestAutomaticUpdate(t *testing.T) {
	const (
		edge        = "v1.0.4-edge.2"
		install     = "install v1.0.5"
		switchTo    = "switch v1.0.5"
		offer       = "v1.0.5 is available. Current version: v1.0.3. [Update|update:v1.0.5]"
		offerEdge   = "v1.0.4-edge.3 is available. Current version: v1.0.3. [Update|update:v1.0.4-edge.3]"
		confirm     = " will upgrade the database. [Update anyway|update_confirm:"
		started     = "Updating to v1.0.5. You will be notified when it is done."
		startedEdge = "Updating to v1.0.4-edge.3. You will be notified when it is done."
		rolledBack  = "v1.0.5 failed to start. YaBot is back on v1.0.3."
	)
	migrates := func(context.Context) (bool, error) { return true, nil }
	for _, tc := range []struct {
		name   string
		offer  string // v1.0.5 by default.
		setUp  func(*testing.T, *updateFixture)
		events []string
		sent   []string // To each maintainer.
		logs   string
	}{
		{name: "installs", events: []string{install, switchTo}, sent: []string{started}},
		{name: "replaced edge version", offer: edge, setUp: func(_ *testing.T, f *updateFixture) { f.published = "v1.0.4-edge.3" },
			events: []string{"install " + edge, "switch v1.0.4-edge.3"}, sent: []string{startedEdge}},
		{name: "database upgrade", setUp: func(_ *testing.T, f *updateFixture) { f.install = migrates },
			events: []string{install}, sent: []string{"v1.0.5" + confirm + "v1.0.5]"}},
		{name: "database upgrade by a replaced edge version", offer: edge, setUp: func(_ *testing.T, f *updateFixture) {
			f.published, f.install = "v1.0.4-edge.3", migrates
		}, events: []string{"install " + edge}, sent: []string{"v1.0.4-edge.3" + confirm + "v1.0.4-edge.3]"}},
		{name: "install fails", setUp: func(_ *testing.T, f *updateFixture) {
			f.install = func(context.Context) (bool, error) { return false, errors.New("bad hash") }
		}, events: []string{install}, sent: []string{offer}, logs: "ERROR update failed [release v1.0.5 error bad hash]"},
		{name: "switch of a replaced edge version fails", offer: edge, setUp: func(_ *testing.T, f *updateFixture) {
			f.published, f.switchErr = "v1.0.4-edge.3", errors.New("no listener")
		}, events: []string{"install " + edge, "switch v1.0.4-edge.3"}, sent: []string{startedEdge, offerEdge},
			logs: "ERROR update failed [release v1.0.4-edge.3 error no listener]"},
		{name: "failed before", setUp: func(_ *testing.T, f *updateFixture) { f.component.NotifyRolledBack("v1.0.5") },
			sent: []string{rolledBack, offer}},
		{name: "newer than the failed release", setUp: func(_ *testing.T, f *updateFixture) { f.component.NotifyRolledBack("v1.0.4") },
			events: []string{install, switchTo}, sent: []string{strings.Replace(rolledBack, "v1.0.5", "v1.0.4", 1), started}},
		{name: "turned off", setUp: func(t *testing.T, f *updateFixture) {
			requireStatus(t, f.request(t, "PUT", updatesPath, `{"automatic":false}`, maintainerID), 200)
		}, sent: []string{offer}},
		{name: "shutdown", setUp: func(_ *testing.T, f *updateFixture) {
			f.install = func(context.Context) (bool, error) {
				f.shutDown()
				return true, nil
			}
		}, events: []string{install}, logs: "INFO update canceled by shutdown [release v1.0.5 error context canceled]"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				f := newAutomaticFixture(t)
				if tc.setUp != nil {
					tc.setUp(t, f)
					synctest.Wait()
				}
				if tc.offer == "" {
					tc.offer = "v1.0.5"
				} else {
					requireStatus(t, f.request(t, "PUT", updatesPath, `{"channel":"edge"}`, maintainerID), 200)
				}
				f.component.OfferUpdate(tc.offer)
				f.expectEvents(t, tc.events...)
				f.expectLogs(t, tc.logs)
				var want []string
				for _, text := range tc.sent {
					want = append(want, "71 "+text, "72 "+text)
				}
				if got := f.notices(); !slices.Equal(got, want) {
					t.Errorf("notices = %q, want %q", got, want)
				}
			})
		})
	}
}

func TestAutomaticUpdateCanBeConfirmed(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		f := newAutomaticFixture(t)
		f.install = func(context.Context) (bool, error) { return true, nil }
		f.component.OfferUpdate("v1.0.5")
		f.expectEvents(t, "install v1.0.5")
		f.click(maintainerID, "update_confirm:v1.0.5")
		f.expectAnswers(t, "")
		f.expectEvents(t, "install v1.0.5", downloading, "install v1.0.5",
			"edit Switching to v1.0.5. You will be notified when it is done.", "switch v1.0.5")
	})
}

func TestAutomaticUpdateWaitsForItsMessages(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		f := newAutomaticFixture(t)
		f.languages = map[int64]string{otherMaintainer: "zh"}
		delivered := make(chan struct{})
		f.tg.hook = func(r *http.Request) error {
			if r.Form.Get("chat_id") == fmt.Sprint(maintainerID) {
				<-r.Context().Done() // Must not keep the update or the other maintainer waiting forever.
				return r.Context().Err()
			}
			<-delivered
			return nil
		}
		f.component.OfferUpdate("v1.0.5")
		time.Sleep(45 * time.Second)
		f.handle(otherMaintainer, "update:v1.0.5")
		f.expectEvents(t, "install v1.0.5")
		close(delivered)
		f.expectAnswers(t, "正在更新，请稍候。")
		f.expectEvents(t, "install v1.0.5", "switch v1.0.5")
		want := []string{"71 Updating to v1.0.5. You will be notified when it is done.", "72 开始更新到 v1.0.5，完成后会再通知你。"}
		if got := f.notices(); !slices.Equal(got, want) {
			t.Errorf("notices = %q, want %q", got, want)
		}
	})
}

func TestShutdownWhileAnnouncingAutomaticUpdate(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		f := newAutomaticFixture(t)
		f.tg.hang("Updating")
		f.component.OfferUpdate("v1.0.5")
		synctest.Wait()
		start := time.Now()
		f.shutDown()
		if err := f.component.Stop(t.Context()); err != nil || time.Since(start) != 0 {
			t.Errorf("Stop = %v after %v, want an immediate return", err, time.Since(start))
		}
		time.Sleep(time.Minute)
		f.expectEvents(t, "install v1.0.5")
		if got := f.notices(); len(got) != 1 {
			t.Errorf("notices = %q, want none after the shutdown began", got)
		}
	})
}

func TestAutomaticUpdateYieldsToAnnouncements(t *testing.T) {
	for _, isLate := range []bool{false, true} {
		synctest.Test(t, func(t *testing.T) {
			f := newAutomaticFixture(t)
			announced := make(chan struct{})
			f.tg.hook = func(r *http.Request) error {
				if r.Form.Get("text") == "news" {
					<-announced
				}
				return nil
			}
			announce := func() {
				requireStatus(t, f.request(t, "POST", announcementsPath, announcementBody("news"), maintainerID), 202)
			}
			var events []string
			if isLate {
				events = []string{"install v1.0.5"}
				f.install = func(context.Context) (bool, error) {
					announce()
					return false, nil
				}
			} else {
				announce()
			}
			f.component.OfferUpdate("v1.0.5")
			f.expectEvents(t, events...)
			close(announced)
			synctest.Wait()
			if got := strings.Join(f.notices(), "\n"); strings.Count(got, "[Update|update:v1.0.5]") != 2 {
				t.Errorf("late announcement %t: notices = %q, want an offer to both maintainers", isLate, got)
			}
			f.install = func(context.Context) (bool, error) { return false, nil }
			f.click(maintainerID, "update:v1.0.5")
			f.expectAnswers(t, "")
		})
	}
}

func TestOfferFromThePreviousChannelIsIgnored(t *testing.T) {
	for _, tc := range []struct{ channel, offer string }{{"stable", "v1.0.4-edge.2"}, {"edge", "v1.0.5"}} {
		for _, isAutomatic := range []bool{false, true} {
			synctest.Test(t, func(t *testing.T) {
				f := newUpdateFixture(t)
				f.published = tc.offer
				body := fmt.Sprintf(`{"channel":%q,"automatic":%t}`, tc.channel, isAutomatic)
				requireStatus(t, f.request(t, "PUT", updatesPath, body, maintainerID), 200)
				f.component.OfferUpdate(tc.offer)
				f.expectEvents(t)
				if got := f.notices(); len(got) != 0 {
					t.Errorf("%s offered with %s: notices = %q", tc.offer, body, got)
				}
			})
		}
	}
}

// While an automatic update runs, clicks are refused and newer versions are only offered.
func TestAutomaticUpdateTakesTheOnlySlot(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		f := newAutomaticFixture(t)
		failed := make(chan struct{})
		f.install = func(context.Context) (bool, error) {
			<-failed
			return false, errors.New("offline")
		}
		f.component.OfferUpdate("v1.0.5")
		f.click(maintainerID, "update:v1.0.5")
		f.component.OfferUpdate("v1.0.6")
		close(failed)
		synctest.Wait()
		f.install = func(context.Context) (bool, error) { return false, nil }
		f.click(maintainerID, "update:v1.0.5")
		f.expectAnswers(t, "An update is already in progress.", "")
		f.expectEvents(t, "install v1.0.5", downloading, installing, announcing, switching)
		want := []string{
			"71 v1.0.6 is available. Current version: v1.0.3. [Update|update:v1.0.6]",
			"72 v1.0.6 is available. Current version: v1.0.3. [Update|update:v1.0.6]",
			"71 v1.0.5 is available. Current version: v1.0.3. [Update|update:v1.0.5]",
			"72 v1.0.5 is available. Current version: v1.0.3. [Update|update:v1.0.5]",
		}
		if got := f.notices(); !slices.Equal(got, want) {
			t.Errorf("notices = %q, want %q", got, want)
		}
	})
}

func newAutomaticFixture(t *testing.T) *updateFixture {
	t.Helper()
	f := newUpdateFixture(t)
	requireStatus(t, f.request(t, "PUT", updatesPath, `{"automatic":true}`, maintainerID), 200)
	return f
}

// notices returns the messages to maintainers without links and advice.
func (f *updateFixture) notices() []string {
	synctest.Wait()
	f.tg.mu.Lock()
	defer f.tg.mu.Unlock()
	var got []string
	for _, form := range f.tg.sent {
		text := strings.TrimPrefix(messageText(form), "YaBot ")
		for _, extra := range [][2]string{{` <a href="`, "</a>"}, {" If it fails to start", "written after it."}, {" See the server log", "reason."}} {
			if before, rest, ok := strings.Cut(text, extra[0]); ok {
				_, after, _ := strings.Cut(rest, extra[1])
				text = before + after
			}
		}
		got = append(got, form.Get("chat_id")+" "+text)
	}
	return got
}
