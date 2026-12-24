package maintainer_test

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"path"
	"slices"
	"strings"
	"sync"
	"testing"
	"testing/synctest"
	"time"

	"github.com/go-telegram/bot"
	"github.com/go-telegram/bot/models"

	"github.com/INKCR0W/yabot/internal/platform/dispatch"
	"github.com/INKCR0W/yabot/internal/platform/release"
	"github.com/INKCR0W/yabot/internal/platform/sender"
	"github.com/INKCR0W/yabot/internal/platform/telegram"
	"github.com/INKCR0W/yabot/internal/tenant/maintainer"
)

const (
	clickedMessage = 55

	downloading = "edit Downloading and checking v1.0.5. The service keeps running."
	installing  = "install v1.0.5"
	announcing  = "edit Switching to v1.0.5. You will be notified when it is done."
	switching   = "switch v1.0.5"
	warned      = "edit v1.0.5 will upgrade the database. If it fails to start afterwards, it cannot roll back automatically. " +
		"You will need to restore a snapshot on the server and will lose any data written after it. [Update anyway|update_confirm:v1.0.5]"
	failed    = "edit v1.0.5 was not installed. The service is not affected. See the server log for the reason. [Retry|update:v1.0.5]"
	postponed = "edit An announcement is being sent, so YaBot did not switch to v1.0.5. [Retry|update:v1.0.5]"

	inProgress = "An update is already in progress."
)

func makeInaccessible(q *models.CallbackQuery) {
	q.Message = models.MaybeInaccessibleMessage{
		Type:                models.MaybeInaccessibleMessageTypeInaccessibleMessage,
		InaccessibleMessage: &models.InaccessibleMessage{Chat: q.Message.Message.Chat, MessageID: q.Message.Message.ID},
	}
}

func TestUpdateButtonMatch(t *testing.T) {
	f := newUpdateFixture(t)
	f.mount(t)
	valid := func() *models.CallbackQuery { return updateClick(maintainerID, "update:v1.0.5") }
	for _, tc := range []struct {
		name   string
		change func(*models.CallbackQuery)
		want   bool
	}{
		{"update", func(*models.CallbackQuery) {}, true},
		{"confirmed update", func(q *models.CallbackQuery) { q.Data = "update_confirm:v1.0.5" }, true},
		{"older version", func(q *models.CallbackQuery) { q.Data = "update:v0.0.1" }, true},
		{"not a maintainer", func(q *models.CallbackQuery) { q.From.ID, q.Message.Message.Chat.ID = 73, 73 }, false},
		{"another user's chat", func(q *models.CallbackQuery) { q.Message.Message.Chat.ID = otherMaintainer }, false},
		{"not a maintainer in a maintainer's chat", func(q *models.CallbackQuery) { q.From.ID = 73 }, false},
		{"group", func(q *models.CallbackQuery) { q.Message.Message.Chat.Type = models.ChatTypeGroup }, false},
		{"supergroup", func(q *models.CallbackQuery) { q.Message.Message.Chat.Type = models.ChatTypeSupergroup }, false},
		{"old message", makeInaccessible, true},
		{"old message in a group", func(q *models.CallbackQuery) {
			q.Message.Message.Chat.Type = models.ChatTypeGroup
			makeInaccessible(q)
		}, false},
		{"old message in another user's chat", func(q *models.CallbackQuery) {
			q.Message.Message.Chat.ID = otherMaintainer
			makeInaccessible(q)
		}, false},
		{"inline message", func(q *models.CallbackQuery) { q.Message = models.MaybeInaccessibleMessage{} }, false},
		{"no data", func(q *models.CallbackQuery) { q.Data = "" }, false},
		{"no version", func(q *models.CallbackQuery) { q.Data = "update" }, false},
		{"empty version", func(q *models.CallbackQuery) { q.Data = "update:" }, false},
		{"edge version", func(q *models.CallbackQuery) { q.Data = "update:v1.0.5-edge.7" }, true},
		{"other prerelease", func(q *models.CallbackQuery) { q.Data = "update:v1.0.5-rc.1" }, false},
		{"path", func(q *models.CallbackQuery) { q.Data = "update:../v1.0.5" }, false},
		{"trailing newline", func(q *models.CallbackQuery) { q.Data = "update:v1.0.5\n" }, false},
		{"extra field", func(q *models.CallbackQuery) { q.Data = "update:v1.0.5:x" }, false},
		{"leading space", func(q *models.CallbackQuery) { q.Data = " update:v1.0.5" }, false},
		{"other action", func(q *models.CallbackQuery) { q.Data = "unban:v1.0.5" }, false},
		{"upper case action", func(q *models.CallbackQuery) { q.Data = "Update:v1.0.5" }, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			q := valid()
			tc.change(q)
			if got := f.route.Match(&models.Update{CallbackQuery: q}); got != tc.want {
				t.Errorf("Match = %t, want %t", got, tc.want)
			}
		})
	}
	if f.route.Match(&models.Update{}) {
		t.Error("matched an update without a callback query")
	}
	if f.route.Critical || f.route.Kinds != dispatch.KindCallbackQuery.Mask() {
		t.Errorf("route = %+v, want a noncritical callback query route", f.route)
	}
}

func TestUpdateRefusalsChangeNothing(t *testing.T) {
	const notNewer = "Already on v1.0.3. No update needed."
	announce := func(t *testing.T, f *updateFixture) {
		f.tg.hang("news")
		requireStatus(t, f.request(t, "POST", announcementsPath, announcementBody("news"), maintainerID), 202)
		synctest.Wait()
	}
	for _, tc := range []struct {
		name, data, language string
		prepare              func(*testing.T, *updateFixture)
		want                 string
	}{
		{"running version", "update:v1.0.3", "", nil, notNewer},
		{"older version while not ready", "update_confirm:v1.0.2", "", func(_ *testing.T, f *updateFixture) { f.isReady = false }, notNewer},
		{"not ready during an announcement", "update:v1.0.5", "", func(t *testing.T, f *updateFixture) {
			f.isReady = false
			announce(t, f)
		}, "YaBot has just started. Try again in about two minutes."},
		{"confirmation while not ready", "update_confirm:v1.0.5", "", func(_ *testing.T, f *updateFixture) { f.isReady = false },
			"YaBot has just started. Try again in about two minutes."},
		{"announcement", "update:v1.0.5", "", announce, "An announcement is being sent. Update after it finishes."},
		{"announcement after the warning", "update_confirm:v1.0.5", "", announce, "An announcement is being sent. Update after it finishes."},
		{"preferred language", "update:v1.0.3", "zh", nil, "当前已是 v1.0.3，无需更新。"},
		{"preferred language while not ready", "update:v1.0.5", "zh", func(_ *testing.T, f *updateFixture) { f.isReady = false },
			"YaBot 刚启动，请约两分钟后再试。"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				f := newUpdateFixture(t)
				f.languages = map[int64]string{maintainerID: tc.language}
				f.mount(t)
				if tc.prepare != nil {
					tc.prepare(t, f)
				}
				f.click(maintainerID, tc.data)
				f.expectAnswers(t, tc.want)
				f.expectEvents(t)
			})
		})
	}
}

func TestUpdateUsesClientLanguageWithoutPreference(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		f := newUpdateFixture(t)
		f.mount(t)
		q := updateClick(maintainerID, "update:v1.0.3")
		q.From.LanguageCode = "zh-hans"
		f.route.Handle(context.Background(), nil, &models.Update{CallbackQuery: q}, time.Now(), nil)
		f.expectAnswers(t, "当前已是 v1.0.3，无需更新。")
	})
}

// Bots cannot edit a message that has become inaccessible, so the progress needs a new one.
func TestUpdateFromOldMessage(t *testing.T) {
	const newMessage = 1 // ID in the response to sendMessage.
	send := func(event string) string { return "send" + strings.TrimPrefix(event, "edit") }
	for _, tc := range []struct {
		name    string
		prepare func(*updateTelegram)
		want    []string
	}{
		{"progress in a new message", func(*updateTelegram) {}, []string{send(downloading), installing, warned}},
		{"first message not sent", func(tg *updateTelegram) { tg.hang("Downloading") },
			[]string{send(downloading), installing, send(warned)}},
		{"first message sent too late", func(tg *updateTelegram) {
			tg.hook = func(*http.Request) error {
				time.Sleep(31 * time.Second)
				return nil
			}
		}, []string{send(downloading), installing, send(warned)}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				f := newUpdateFixture(t)
				f.tg.editable = newMessage
				tc.prepare(f.tg)
				f.install = func(context.Context) (bool, error) { return true, nil }
				f.mount(t)
				q := updateClick(maintainerID, "update:v1.0.5")
				makeInaccessible(q)
				f.route.Handle(context.Background(), nil, &models.Update{CallbackQuery: q}, time.Now(), nil)
				time.Sleep(2 * time.Minute)
				synctest.Wait()
				f.expectAnswers(t, "")
				f.expectEvents(t, tc.want...)
			})
		})
	}
}

func TestUpdateFlow(t *testing.T) {
	failure := errors.New("broken")
	startAnnouncement := func(t *testing.T, f *updateFixture) {
		requireStatus(t, f.request(t, "POST", announcementsPath, announcementBody("news"), maintainerID), 202)
	}
	for _, tc := range []struct {
		name, data          string
		migrates            bool
		installErr, failure error // failure is returned by the switch.
		duringInstall       func(*testing.T, *updateFixture)
		want                []string
		isLogged            bool
		answerAfter         string // Answer to one more click.
	}{
		{name: "success", data: "update:v1.0.5", want: []string{downloading, installing, announcing, switching}, answerAfter: inProgress},
		{name: "database upgrade", data: "update:v1.0.5", migrates: true, want: []string{downloading, installing, warned}},
		{name: "confirmed database upgrade", data: "update_confirm:v1.0.5", migrates: true,
			want: []string{downloading, installing, announcing, switching}, answerAfter: inProgress},
		{name: "failed installation", data: "update:v1.0.5", installErr: failure, isLogged: true,
			want: []string{downloading, installing, failed}},
		{name: "failed installation after the warning", data: "update_confirm:v1.0.5", installErr: failure, isLogged: true,
			want: []string{downloading, installing, failed}},
		{name: "failed switch", data: "update:v1.0.5", failure: failure, isLogged: true,
			want: []string{downloading, installing, announcing, switching, failed}},
		{name: "announcement during the download", data: "update:v1.0.5", duringInstall: startAnnouncement,
			want: []string{downloading, installing, postponed}, answerAfter: "An announcement is being sent. Update after it finishes."},
		{name: "announcement during the confirmed download", data: "update_confirm:v1.0.5", migrates: true, duringInstall: startAnnouncement,
			want: []string{downloading, installing, postponed}, answerAfter: "An announcement is being sent. Update after it finishes."},
	} {
		t.Run(tc.name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				f := newUpdateFixture(t)
				f.tg.hang("news")
				f.install = func(context.Context) (bool, error) {
					if tc.duringInstall != nil {
						tc.duringInstall(t, f)
					}
					return tc.migrates, tc.installErr
				}
				f.switchErr = tc.failure
				f.mount(t)
				f.click(maintainerID, tc.data)
				f.expectAnswers(t, "")
				f.expectEvents(t, tc.want...)
				f.expectLogs(t, map[bool]string{true: "ERROR update failed [release v1.0.5 error broken]"}[tc.isLogged])
				f.install = func(context.Context) (bool, error) { return false, failure }
				f.click(maintainerID, tc.data)
				f.expectAnswers(t, "", tc.answerAfter)
			})
		})
	}
}

func TestUpdateUsesInstalledEdgeVersion(t *testing.T) {
	const requested, installed = "v1.0.5-edge.7", "v1.0.5-edge.9"
	started := []string{strings.ReplaceAll(downloading, "v1.0.5", requested), "install " + requested}
	for _, tc := range []struct {
		name, action string
		migrates     bool
		switchErr    error
		want         []string
	}{
		{"switch", "update", false, nil, []string{announcing, switching}},
		{"database upgrade", "update", true, nil, []string{warned}},
		{"confirmed database upgrade", "update_confirm", true, nil, []string{announcing, switching}},
		{"failed switch", "update", false, errors.New("broken"), []string{announcing, switching, failed}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				f := newUpdateFixture(t)
				f.published, f.switchErr = installed, tc.switchErr
				f.install = func(context.Context) (bool, error) { return tc.migrates, nil }
				f.mount(t)
				f.click(maintainerID, tc.action+":"+requested)
				want := slices.Clone(started)
				for _, event := range tc.want {
					want = append(want, strings.ReplaceAll(event, "v1.0.5", installed))
				}
				f.expectEvents(t, want...)
			})
		})
	}
}

func TestUpdateCanBeRetried(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		f := newUpdateFixture(t)
		f.languages = map[int64]string{maintainerID: "zh"}
		failures := 1
		f.install = func(context.Context) (bool, error) {
			if failures > 0 {
				failures--
				return false, errors.New("broken")
			}
			return true, nil
		}
		f.mount(t)
		for _, data := range []string{"update:v1.0.5", "update:v1.0.5", "update_confirm:v1.0.5"} {
			f.click(maintainerID, data)
		}
		f.expectAnswers(t, "", "", "")
		const (
			downloading = "edit 正在下载并检查 v1.0.5，期间服务照常运行。"
			warned      = "edit v1.0.5 会升级数据库。更新后如果无法启动，不能自动退回，需要在服务器上恢复快照，快照之后的数据会丢失。 [继续更新|update_confirm:v1.0.5]"
		)
		f.expectEvents(t,
			downloading, installing, "edit 没有更新到 v1.0.5，服务不受影响。原因见服务器日志。 [重试|update:v1.0.5]",
			downloading, installing, warned,
			downloading, installing, "edit 正在切换到 v1.0.5，完成后会再通知你。", switching)
	})
}

func TestButtonWorksWhileItIsBeingShown(t *testing.T) {
	for _, tc := range []struct {
		name, next, shown string
		installErr        error
	}{
		{"after the warning", "update_confirm:v1.0.5", warned, nil},
		{"after a failure", "update:v1.0.5", failed, errors.New("broken")},
	} {
		t.Run(tc.name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				f := newUpdateFixture(t)
				f.install = func(context.Context) (bool, error) { return true, tc.installErr }
				text, _, _ := strings.Cut(strings.TrimPrefix(tc.shown, "edit "), " [")
				f.tg.hang(text)
				f.mount(t)
				f.click(maintainerID, "update:v1.0.5")
				f.expectEvents(t, downloading, installing, tc.shown)
				f.click(maintainerID, tc.next)
				f.expectAnswers(t, "", "")
			})
		})
	}
}

func TestPostponedUpdateWorksAfterTheAnnouncement(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		f := newUpdateFixture(t)
		announced := make(chan struct{})
		f.tg.hook = func(r *http.Request) error {
			switch text := r.Form.Get("text"); {
			case text == "news":
				<-announced
			case strings.HasPrefix(text, "An announcement"):
				<-r.Context().Done()
			}
			return r.Context().Err()
		}
		hasAnnounced := false
		f.install = func(context.Context) (bool, error) {
			if !hasAnnounced {
				hasAnnounced = true
				requireStatus(t, f.request(t, "POST", announcementsPath, announcementBody("news"), maintainerID), 202)
			}
			return false, nil
		}
		f.mount(t)
		f.click(maintainerID, "update:v1.0.5")
		f.expectEvents(t, downloading, installing, postponed)
		close(announced)
		synctest.Wait()
		f.click(maintainerID, "update:v1.0.5")
		f.expectAnswers(t, "", "")
		f.expectEvents(t, downloading, installing, postponed, downloading, installing, announcing, switching)
	})
}

func TestOnlyOneMaintainerUpdatesAtATime(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		f := newUpdateFixture(t)
		proceed := make(chan struct{})
		f.install = func(context.Context) (bool, error) {
			<-proceed
			return false, nil
		}
		f.mount(t)
		var clicks sync.WaitGroup
		for _, id := range []int64{maintainerID, otherMaintainer} {
			clicks.Go(func() { f.handle(id, "update:v1.0.5") })
		}
		clicks.Wait()
		synctest.Wait()
		answers := f.tg.answers()
		slices.Sort(answers)
		if !slices.Equal(answers, []string{"", inProgress}) {
			t.Errorf("answers = %q, want one refusal", answers)
		}
		close(proceed)
		f.expectEvents(t, downloading, installing, announcing, switching)
	})
}

func TestSwitchReportsWhenTheUpdateBegan(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		f := newUpdateFixture(t)
		f.install = func(context.Context) (bool, error) {
			time.Sleep(7 * time.Second)
			return true, nil
		}
		f.mount(t)
		f.click(maintainerID, "update:v1.0.5")
		time.Sleep(time.Minute)
		began := time.Now()
		f.click(maintainerID, "update_confirm:v1.0.5")
		time.Sleep(time.Minute)
		synctest.Wait()
		if !f.switchStarted.Equal(began) {
			t.Errorf("update began at %v, want the confirmation at %v", f.switchStarted, began)
		}
	})
}

func TestUpdateSwitchesDespiteFailedEdits(t *testing.T) {
	for _, tc := range []struct {
		name  string
		setUp func(*updateTelegram)
		want  []string
	}{
		{"rejected", func(tg *updateTelegram) { tg.status = http.StatusBadRequest },
			[]string{downloading, installing, announcing, switching}},
		{"hanging", func(tg *updateTelegram) { tg.hang("") }, []string{downloading, installing, announcing, switching}},
		{"never completed", func(tg *updateTelegram) { tg.isStuck = true }, []string{installing, switching}},
		{"not accepted", func(tg *updateTelegram) { tg.enqueueErr = sender.ErrBusy }, []string{installing, switching}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				f := newUpdateFixture(t)
				tc.setUp(f.tg)
				f.mount(t)
				f.click(maintainerID, "update:v1.0.5")
				time.Sleep(time.Minute)
				f.expectEvents(t, tc.want...)
			})
		})
	}
}

func TestSwitchWaitsForItsAnnouncement(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		f := newUpdateFixture(t)
		delivered := make(chan struct{})
		f.tg.hook = func(r *http.Request) error {
			if strings.HasPrefix(r.Form.Get("text"), "Switching") {
				<-delivered
			}
			return nil
		}
		f.mount(t)
		f.click(maintainerID, "update:v1.0.5")
		time.Sleep(time.Second)
		f.expectEvents(t, downloading, installing, announcing)
		close(delivered)
		f.expectEvents(t, downloading, installing, announcing, switching)
	})
}

func TestShutdownCancelsUpdate(t *testing.T) {
	hang := func(prefix string) func(*updateFixture) {
		return func(f *updateFixture) { f.tg.hang(prefix) }
	}
	for _, tc := range []struct {
		name  string
		setUp func(*updateFixture)
		want  []string
	}{
		{"while showing the download", hang("Downloading"), []string{downloading, installing}},
		{"during the download", func(f *updateFixture) {
			f.install = func(ctx context.Context) (bool, error) {
				<-ctx.Done()
				return false, ctx.Err()
			}
		}, []string{downloading, installing}},
		{"after the check passed", func(f *updateFixture) {
			f.install = func(ctx context.Context) (bool, error) {
				<-ctx.Done()
				return false, nil
			}
		}, []string{downloading, installing}},
		{"after the check asked for a database upgrade", func(f *updateFixture) {
			f.install = func(ctx context.Context) (bool, error) {
				<-ctx.Done()
				return true, nil
			}
		}, []string{downloading, installing}},
		{"while announcing the switch", hang("Switching"), []string{downloading, installing, announcing}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				f := newUpdateFixture(t)
				f.install = func(ctx context.Context) (bool, error) { return false, ctx.Err() }
				tc.setUp(f)
				f.mount(t)
				f.click(maintainerID, "update:v1.0.5")
				start := time.Now()
				f.shutDown()
				if err := f.component.Stop(t.Context()); err != nil || time.Since(start) != 0 {
					t.Errorf("Stop = %v after %v, want an immediate return", err, time.Since(start))
				}
				time.Sleep(time.Minute)
				f.expectEvents(t, tc.want...)
				f.expectLogs(t, "INFO update canceled by shutdown [release v1.0.5 error context canceled]")
			})
		})
	}
}

func TestUpdateDoesNotStartDuringShutdown(t *testing.T) {
	for _, tc := range []struct {
		name string
		stop func(*testing.T, *updateFixture)
	}{
		{"shutdown began", func(_ *testing.T, f *updateFixture) { f.shutDown() }},
		{"stopped", func(t *testing.T, f *updateFixture) {
			if err := f.component.Stop(t.Context()); err != nil {
				t.Fatal(err)
			}
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				f := newUpdateFixture(t)
				f.mount(t)
				tc.stop(t, f)
				f.click(maintainerID, "update:v1.0.5")
				f.expectAnswers(t, "")
				f.expectEvents(t)
			})
		})
	}
}

func TestStopWaitsForUpdateUntilItsDeadline(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		f := newUpdateFixture(t)
		finish := make(chan struct{})
		f.install = func(ctx context.Context) (bool, error) {
			<-finish
			return false, ctx.Err()
		}
		f.mount(t)
		f.click(maintainerID, "update:v1.0.5")
		f.shutDown()
		ctx, cancel := context.WithTimeout(t.Context(), time.Second)
		defer cancel()
		if err := f.component.Stop(ctx); !errors.Is(err, context.DeadlineExceeded) {
			t.Errorf("Stop = %v while the installation is running, want deadline exceeded", err)
		}
		close(finish)
		if err := f.component.Stop(t.Context()); err != nil {
			t.Errorf("Stop = %v after the installation ended", err)
		}
	})
}

func TestNoticesGoToEveryMaintainer(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		f := newUpdateFixture(t)
		f.languages = map[int64]string{maintainerID: "zh"}
		storeAlertSettings(t, f.fixture, false, statusChannelID)
		f.tg.hook = func(r *http.Request) error {
			if r.Form.Get("chat_id") == fmt.Sprint(maintainerID) {
				return errors.New("unreachable")
			}
			return nil
		}
		f.mount(t)
		f.component.NotifyUpdated(0, 0)
		f.component.NotifyUpdated(9100*time.Millisecond, 2240*time.Millisecond)
		f.component.NotifyUpdated(312400*time.Millisecond, 9960*time.Millisecond)
		f.component.OfferUpdate("v1.0.5")
		requireStatus(t, f.request(t, "PUT", updatesPath, `{"channel":"edge"}`, maintainerID), 200)
		f.component.OfferUpdate("v1.0.6-edge.2")
		f.component.NotifyRolledBack("v1.0.4")
		synctest.Wait()
		f.tg.mu.Lock()
		defer f.tg.mu.Unlock()
		const link = `<a href="https://example.com/releases/tag/v1.0.5">`
		const edgeLink = `<a href="https://example.com/releases/tag/edge">`
		want := []string{
			"71 已更新到 v1.0.3。",
			"72 Updated to v1.0.3.",
			"71 已更新到 v1.0.3。用时 9.1 秒，其中离线 2.2 秒。",
			"72 Updated to v1.0.3 in 9.1 seconds, including 2.2 seconds offline.",
			"71 已更新到 v1.0.3。用时 312 秒，其中离线 10 秒。",
			"72 Updated to v1.0.3 in 312 seconds, including 10 seconds offline.",
			"71 YaBot v1.0.5 已发布，当前版本 v1.0.3。" + link + "查看更新内容</a> [更新|update:v1.0.5]",
			"72 YaBot v1.0.5 is available. Current version: v1.0.3. " + link + "Release notes</a> [Update|update:v1.0.5]",
			"71 YaBot v1.0.6-edge.2 已发布，当前版本 v1.0.3。" + edgeLink + "查看更新内容</a> [更新|update:v1.0.6-edge.2]",
			"72 YaBot v1.0.6-edge.2 is available. Current version: v1.0.3. " + edgeLink + "Release notes</a> [Update|update:v1.0.6-edge.2]",
			"71 v1.0.4 启动失败，已退回 v1.0.3。原因见服务器日志。",
			"72 v1.0.4 failed to start. YaBot is back on v1.0.3. See the server log for the reason.",
		}
		var got []string
		for _, form := range f.tg.sent {
			got = append(got, form.Get("chat_id")+" "+messageText(form))
			if form.Get("parse_mode") != "HTML" || form.Get("link_preview_options") != `{"is_disabled":true}` {
				t.Errorf("message options = %v, want HTML without a link preview", form)
			}
		}
		if !slices.Equal(got, want) {
			t.Errorf("messages = %q, want %q", got, want)
		}
	})
}

func TestNoticesNeverBlock(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		f := newUpdateFixture(t)
		f.tg.isStuck = true
		f.mount(t)
		start := time.Now()
		for range 20 {
			f.component.NotifyUpdated(0, 0)
		}
		if time.Since(start) != 0 {
			t.Errorf("notices took %v", time.Since(start))
		}
		synctest.Wait()
		if err := f.component.Stop(t.Context()); err != nil {
			t.Error(err)
		}
		f.tg.release()
		synctest.Wait()
		if len(f.tg.held) != 1 {
			t.Errorf("%d requests, want none after Stop", len(f.tg.held))
		}
	})
}

type updateFixture struct {
	*fixture
	tg       *updateTelegram
	route    dispatch.Route
	shutDown context.CancelFunc

	isReady   bool
	published string   // Newest edge version. It is installed whichever one is requested.
	checked   []string // Channel at each requested update check.
	install   func(context.Context) (bool, error)
	switchErr error
	// switchStarted is when the update that switched last began.
	switchStarted time.Time
}

// newUpdateFixture runs v1.0.3 with two maintainers. Installing and switching succeed by default.
func newUpdateFixture(t *testing.T) *updateFixture {
	t.Helper()
	manager := release.New(release.Deps{Version: "v1.0.3"})
	updater, err := release.NewUpdater(manager, "https://example.com/releases")
	if err != nil {
		t.Fatal(err)
	}
	f := &updateFixture{
		fixture: newFixture(t), tg: newUpdateTelegram(t), isReady: true,
		install: func(context.Context) (bool, error) { return false, nil },
	}
	f.service, f.shutDown = context.WithCancel(t.Context())
	t.Cleanup(f.shutDown)
	f.deps.Now = time.Now
	f.deps.Maintainers = []int64{maintainerID, otherMaintainer}
	f.deps.Sender = f.tg
	f.deps.Version = "v1.0.3"
	f.deps.Updates = &maintainer.Updates{
		Router: f, Dispatcher: f, Updater: updaterStub{updater, f}, ReleasesURL: "https://example.com/releases",
		Ready: func() bool { return f.isReady }, CheckNow: func() { f.checked = append(f.checked, string(f.component.UpdateChannel())) },
		Switch: func(version string, started time.Time) error {
			f.switchStarted = started
			f.tg.record("switch " + version)
			return f.switchErr
		},
	}
	return f
}

func (f *updateFixture) Register(route dispatch.Route) { f.route = route }

func (f *updateFixture) RegisterSpace(string, dispatch.Space) {}

type updaterStub struct {
	*release.Updater
	f *updateFixture
}

func (u updaterStub) Install(ctx context.Context, version string) (string, bool, error) {
	u.f.tg.record("install " + version)
	if release.ChannelOf(version) == release.Edge {
		if release.ChannelOf(u.f.published) != release.Edge {
			return "", false, errors.New("no edge version is published")
		}
		version = u.f.published
	}
	migrates, err := u.f.install(ctx)
	if err != nil {
		return "", false, err
	}
	return version, migrates, nil
}

func updateClick(userID int64, data string) *models.CallbackQuery {
	return &models.CallbackQuery{
		ID: "callback", From: models.User{ID: userID, LanguageCode: "en"}, Data: data,
		Message: models.MaybeInaccessibleMessage{
			Type: models.MaybeInaccessibleMessageTypeMessage,
			Message: &models.Message{
				ID: clickedMessage, Chat: models.Chat{ID: userID, Type: models.ChatTypePrivate}, Text: "YaBot v9.9.9 is available.",
			},
		},
	}
}

func (f *updateFixture) handle(userID int64, data string) {
	u := &models.Update{CallbackQuery: updateClick(userID, data)}
	f.route.Handle(context.Background(), nil, u, time.Now(), nil)
}

func (f *updateFixture) click(userID int64, data string) {
	f.handle(userID, data)
	synctest.Wait()
}

func (f *updateFixture) expectEvents(t *testing.T, want ...string) {
	t.Helper()
	synctest.Wait()
	f.tg.mu.Lock()
	defer f.tg.mu.Unlock()
	if !slices.Equal(f.tg.events, want) {
		t.Errorf("events = %q, want %q", f.tg.events, want)
	}
}

func (f *updateFixture) expectAnswers(t *testing.T, want ...string) {
	t.Helper()
	synctest.Wait()
	if got := f.tg.answers(); !slices.Equal(got, want) {
		t.Errorf("answers = %q, want %q", got, want)
	}
}

// expectLogs compares the logs about updates, apart from those about undelivered messages.
func (f *updateFixture) expectLogs(t *testing.T, want string) {
	t.Helper()
	synctest.Wait()
	f.log.mu.Lock()
	defer f.log.mu.Unlock()
	var got []string
	for _, record := range f.log.records {
		if strings.Contains(record, " update failed ") || strings.Contains(record, " update canceled ") || strings.HasPrefix(record, "ERROR") {
			got = append(got, record)
		}
	}
	if strings.Join(got, "\n") != want {
		t.Errorf("logs = %q, want %q", got, want)
	}
}

// updateTelegram answers every request by itself and records edits among the other events of an update.
type updateTelegram struct {
	client *bot.Bot
	base   context.Context // Ends the requests that still hang after the test.
	// Set before use.
	status     int
	editable   int // ID of the only message that may be edited.
	hook       func(r *http.Request) error
	isStuck    bool // Accepts requests without ever running them.
	enqueueErr error

	mu       sync.Mutex
	events   []string
	answered []url.Values
	sent     []url.Values
	held     []sender.Request
}

func newUpdateTelegram(t *testing.T) *updateTelegram {
	t.Helper()
	base, cancel := context.WithCancel(context.Background())
	t.Cleanup(cancel)
	tg := &updateTelegram{base: base, status: http.StatusOK, editable: clickedMessage}
	transport := telegramTransport(func(r *http.Request) (*http.Response, error) {
		if err := r.ParseMultipartForm(1 << 20); err != nil {
			return nil, err
		}
		method := path.Base(r.URL.Path)
		tg.recordRequest(t, method, r.Form)
		if tg.hook != nil {
			if err := tg.hook(r); err != nil {
				return nil, err
			}
		}
		result := `{"message_id":1,"date":0,"chat":{"id":71,"type":"private"}}`
		if method == "answerCallbackQuery" {
			result = "true"
		}
		body := fmt.Sprintf(`{"ok":%t,"error_code":%d,"description":"Bad Request: test","result":%s}`, tg.status == http.StatusOK, tg.status, result)
		return &http.Response{StatusCode: tg.status, Body: io.NopCloser(strings.NewReader(body))}, nil
	})
	var err error
	tg.client, err = bot.New(testToken, bot.WithSkipGetMe(), bot.WithHTTPClient(0, &http.Client{Transport: transport}))
	if err != nil {
		t.Fatal(err)
	}
	return tg
}

// hang makes requests whose text has the prefix run until their deadline.
func (tg *updateTelegram) hang(prefix string) {
	tg.hook = func(r *http.Request) error {
		if strings.HasPrefix(r.Form.Get("text"), prefix) {
			<-r.Context().Done()
		}
		return r.Context().Err()
	}
}

func (tg *updateTelegram) Enqueue(req sender.Request) error {
	if tg.enqueueErr != nil {
		return tg.enqueueErr
	}
	if tg.isStuck {
		tg.mu.Lock()
		defer tg.mu.Unlock()
		tg.held = append(tg.held, req)
		return nil
	}
	go func() {
		ctx, cancel := context.WithCancel(tg.base)
		if !req.Deadline.IsZero() {
			ctx, cancel = context.WithDeadline(tg.base, req.Deadline)
		}
		defer cancel()
		err := req.Do(ctx, tg.client)
		req.Done(sender.Result{Outcome: telegram.Classify(err), Err: err, Attempts: 1})
	}()
	return nil
}

// release drops the requests held by isStuck.
func (tg *updateTelegram) release() {
	tg.mu.Lock()
	defer tg.mu.Unlock()
	for _, req := range tg.held {
		req.Done(sender.DroppedResult(sender.Shutdown, sender.ErrClosed))
	}
}

func (tg *updateTelegram) recordRequest(t *testing.T, method string, form url.Values) {
	tg.mu.Lock()
	defer tg.mu.Unlock()
	switch method {
	case "answerCallbackQuery":
		tg.answered = append(tg.answered, form)
	case "editMessageText":
		if form.Get("message_id") != fmt.Sprint(tg.editable) || form.Get("parse_mode") != "HTML" {
			t.Errorf("edit = %v, want HTML in message %d", form, tg.editable)
		}
		if chat := form.Get("chat_id"); chat != fmt.Sprint(maintainerID) && chat != fmt.Sprint(otherMaintainer) {
			t.Errorf("edit in chat %q, want a maintainer's private chat", chat)
		}
		tg.events = append(tg.events, "edit "+messageText(form))
	case "sendMessage":
		tg.sent = append(tg.sent, form)
		if tg.editable != clickedMessage {
			if form.Get("parse_mode") != "HTML" || form.Get("chat_id") != fmt.Sprint(maintainerID) {
				t.Errorf("message = %v, want HTML in the private chat", form)
			}
			tg.events = append(tg.events, "send "+messageText(form))
		}
	default:
		t.Errorf("unexpected method %s", method)
	}
}

func (tg *updateTelegram) record(event string) {
	tg.mu.Lock()
	defer tg.mu.Unlock()
	tg.events = append(tg.events, event)
}

// answers returns the text of every answer. Alerts are the only answers with text.
func (tg *updateTelegram) answers() []string {
	tg.mu.Lock()
	defer tg.mu.Unlock()
	var got []string
	for _, form := range tg.answered {
		text := form.Get("text")
		if isAlert := form.Get("show_alert") == "true"; isAlert != (text != "") || form.Get("callback_query_id") != "callback" {
			text = fmt.Sprintf("malformed answer %v", form)
		}
		got = append(got, text)
	}
	return got
}

// messageText appends the only button as [label|data].
func messageText(form url.Values) string {
	text := form.Get("text")
	markup := form.Get("reply_markup")
	if markup == "" {
		return text
	}
	var parsed models.InlineKeyboardMarkup
	if err := json.Unmarshal([]byte(markup), &parsed); err != nil || len(parsed.InlineKeyboard) != 1 || len(parsed.InlineKeyboard[0]) != 1 {
		return text + " " + markup
	}
	button := parsed.InlineKeyboard[0][0]
	return fmt.Sprintf("%s [%s|%s]", text, button.Text, button.CallbackData)
}
