package maintainer_test

import (
	"context"
	"database/sql"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strings"
	"testing"
	"testing/synctest"
	"time"

	"github.com/go-telegram/bot"

	"github.com/INKCR0W/yabot/internal/platform/sender"
	"github.com/INKCR0W/yabot/internal/platform/telegram"
	"github.com/INKCR0W/yabot/internal/tenant/maintainer"
)

const (
	otherMaintainer = 72
	statusChannelID = -81
	privateReply    = "private telegram reply"
)

func TestFailingNeedsBothCountAndDuration(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		f, tg := newAlertFixture(t, 0, maintainerID)
		m := f.component
		// Three failures inside a minute are not enough.
		m.ServiceResult("turnstile", false)
		time.Sleep(20 * time.Second)
		m.ServiceResult("turnstile", false)
		time.Sleep(20 * time.Second)
		m.ServiceResult("turnstile", false)
		tg.idle(t)
		time.Sleep(20 * time.Second)
		m.ServiceResult("turnstile", false)
		got := tg.reply(t, http.StatusOK)
		if got.chatID != maintainerID || !strings.Contains(got.text, "turnstile verification service is failing repeatedly") {
			t.Fatalf("failing alert = %+v", got)
		}
		tg.idle(t)

		// Two failures spread over minutes are not enough either.
		m.ServiceResult("other", false)
		time.Sleep(3 * time.Minute)
		m.ServiceResult("other", false)
		tg.idle(t)
		m.ServiceResult("other", false)
		if got := tg.reply(t, http.StatusOK); !strings.Contains(got.text, "other verification service") {
			t.Fatalf("failing alert = %+v", got)
		}
		tg.idle(t)
	})
}

func TestSparseFailuresStartOver(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		f, tg := newAlertFixture(t, 0, maintainerID)
		m := f.component
		m.ServiceResult("turnstile", false)
		m.ServiceResult("turnstile", false)
		time.Sleep(11 * time.Minute)
		m.ServiceResult("turnstile", false)
		time.Sleep(30 * time.Second)
		m.ServiceResult("turnstile", false)
		time.Sleep(20 * time.Second)
		m.ServiceResult("turnstile", false)
		tg.idle(t)
		time.Sleep(10 * time.Second)
		m.ServiceResult("turnstile", false)
		got := tg.reply(t, http.StatusOK)
		if !strings.Contains(got.text, "4 failed checks in 1m0s") {
			t.Fatalf("failing alert = %q, want four failures since the restart", got.text)
		}
		tg.idle(t)
	})
}

func TestOnlyPassRecoversAndChannelOncePerIncident(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		f, tg := newAlertFixture(t, statusChannelID, maintainerID)
		m := f.component
		for range 2 {
			failFor(m, "turnstile", 3, time.Minute)
			tg.expect(t, http.StatusOK, maintainerID)
			time.Sleep(4 * time.Minute)
			m.ServiceResult("turnstile", false)
			tg.expect(t, http.StatusOK, statusChannelID)
			for range 3 {
				time.Sleep(time.Minute)
				m.ServiceResult("turnstile", false)
			}
			tg.idle(t)
			m.ServiceResult("turnstile", true)
			for _, id := range []int64{maintainerID, statusChannelID} {
				if got := tg.reply(t, http.StatusOK); got.chatID != id || !strings.Contains(got.text, "has recovered") {
					t.Fatalf("recovery = %+v, want recovery to %d", got, id)
				}
			}
			m.ServiceResult("turnstile", true)
			tg.idle(t)
		}
		assertAlertCount(t, f, "failing", "sent", 2)
		assertAlertCount(t, f, "status_channel", "sent", 2)
		assertAlertCount(t, f, "recovered", "sent", 4)
	})
}

func TestAlertsUseEachMaintainerLanguageAndEnglishInChannel(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		const other int64 = 4242
		f := newFixture(t)
		f.deps.Maintainers = []int64{maintainerID, other}
		f.deps.Now = time.Now
		f.languages = map[int64]string{maintainerID: "zh-Hans", other: "en", statusChannelID: "zh-Hans"}
		tg := newFakeTelegram(t)
		f.deps.Sender = tg
		storeAlertSettings(t, f, true, statusChannelID)
		f.mount(t)
		m := f.component
		failFor(m, "turnstile", 3, time.Minute)
		want := []struct {
			chatID int64
			text   string
		}{
			{maintainerID, "YaBot：turnstile 核验服务连续失败（1m0s 内失败 3 次）"},
			{other, "turnstile verification service is failing repeatedly (3 failed checks in 1m0s)"},
		}
		for _, w := range want {
			if got := tg.reply(t, http.StatusOK); got.chatID != w.chatID || !strings.Contains(got.text, w.text) {
				t.Fatalf("alert = %+v, want %q to %d", got, w.text, w.chatID)
			}
		}
		time.Sleep(4 * time.Minute)
		m.ServiceResult("turnstile", false)
		if got := tg.reply(t, http.StatusOK); got.chatID != statusChannelID || !strings.Contains(got.text, "is failing repeatedly") {
			t.Fatalf("channel alert = %+v, want English", got)
		}
		m.ServiceResult("turnstile", true)
		for _, w := range []struct {
			chatID int64
			text   string
		}{{maintainerID, "核验服务已恢复"}, {other, "has recovered"}, {statusChannelID, "has recovered"}} {
			if got := tg.reply(t, http.StatusOK); got.chatID != w.chatID || !strings.Contains(got.text, w.text) {
				t.Fatalf("recovery = %+v, want %q to %d", got, w.text, w.chatID)
			}
		}
		tg.idle(t)
	})
}

func TestAdBlockingAlerts(t *testing.T) {
	for kind, want := range map[string][2]string{
		maintainer.AdCheck: {
			"YaBot: the ad classifier service is failing repeatedly (3 failed checks in 1m0s). Until it recovers, groups with ad blocking do not check new messages, and the names and bios of applicants are not checked.",
			"YaBot: the ad classifier service has recovered.",
		},
		maintainer.AdReview: {
			"YaBot: AI reviews for ad blocking are failing repeatedly (3 failed reviews in 1m0s). Until they recover, unsure messages are only recorded, and applicants with a suspicious name or bio are approved.",
			"YaBot: AI reviews for ad blocking have recovered.",
		},
	} {
		synctest.Test(t, func(t *testing.T) {
			f, tg := newAlertFixture(t, 0, maintainerID)
			failFor(f.component, kind, 3, time.Minute)
			if got := tg.reply(t, http.StatusOK).text; got != want[0] {
				t.Errorf("%s failing = %q", kind, got)
			}
			f.component.ServiceResult(kind, true)
			if got := tg.reply(t, http.StatusOK).text; got != want[1] {
				t.Errorf("%s recovered = %q", kind, got)
			}
			tg.idle(t)
		})
	}
}

func TestWorkingChecksDoNotHideFailingReviews(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		f, tg := newAlertFixture(t, 0, maintainerID)
		for range 3 {
			f.component.ServiceResult(maintainer.AdCheck, true)
			f.component.ServiceResult(maintainer.AdReview, false)
			time.Sleep(30 * time.Second)
		}
		if got := tg.reply(t, http.StatusOK).text; !strings.Contains(got, "AI reviews") {
			t.Errorf("alert = %q, want one about AI reviews", got)
		}
		tg.idle(t)
	})
}

func TestVerifierKindsAreIndependent(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		f, tg := newAlertFixture(t, 0, maintainerID)
		m := f.component
		m.ServiceResult("a", false)
		m.ServiceResult("b", false)
		m.ServiceResult("a", false)
		time.Sleep(time.Minute)
		m.ServiceResult("b", true)
		m.ServiceResult("a", false)
		if got := tg.reply(t, http.StatusOK); !strings.Contains(got.text, " a verification") {
			t.Fatalf("alert = %q, want kind a", got.text)
		}
		m.ServiceResult("b", false)
		tg.idle(t)
		m.ServiceResult("b", true)
		tg.idle(t)
	})
}

func TestRecoveryWaitsForFailureInFlight(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		f, tg := newAlertFixture(t, 0, maintainerID, otherMaintainer)
		m := f.component
		failFor(m, "turnstile", 3, time.Minute)
		first := tg.take(t)
		m.ServiceResult("turnstile", true)
		tg.idle(t)
		tg.answer(t, first, http.StatusOK)
		want := []struct {
			chatID int64
			text   string
		}{
			{otherMaintainer, "failing repeatedly"},
			{maintainerID, "has recovered"},
			{otherMaintainer, "has recovered"},
		}
		for _, w := range want {
			if got := tg.reply(t, http.StatusOK); got.chatID != w.chatID || !strings.Contains(got.text, w.text) {
				t.Fatalf("message = %+v, want %q to %d", got, w.text, w.chatID)
			}
		}
		tg.idle(t)
	})
}

func TestRecoveryGoesOnlyToDeliveredTargets(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		f, tg := newAlertFixture(t, statusChannelID, maintainerID, otherMaintainer)
		m := f.component
		failFor(m, "turnstile", 3, 5*time.Minute)
		tg.expect(t, http.StatusOK, maintainerID)
		tg.expect(t, http.StatusForbidden, otherMaintainer)
		tg.expect(t, http.StatusOK, statusChannelID)
		tg.idle(t)
		assertJSON(t, f.saveAlerts(t, clearChannel), 200, alertsOff)
		m.ServiceResult("turnstile", true)
		tg.expect(t, http.StatusOK, maintainerID)
		tg.expect(t, http.StatusOK, statusChannelID)
		tg.idle(t)
		assertAlertCount(t, f, "failing", "failed", 1)
		const failureLog = "INFO maintainer alert not delivered [event failing outcome forbidden recipient maintainer]"
		var failureLogs int
		for _, record := range f.log.records {
			if strings.Contains(record, privateReply) || strings.Contains(record, "failing repeatedly") {
				t.Errorf("log contains private text: %s", record)
			}
			if record == failureLog {
				failureLogs++
			}
		}
		if failureLogs != 1 {
			t.Errorf("logs = %v, want one %q", f.log.records, failureLog)
		}

		// A new incident follows the current settings: maintainers off and no channel.
		failFor(m, "turnstile", 3, 5*time.Minute)
		m.ServiceResult("turnstile", true)
		tg.idle(t)
	})
}

func TestFullAlertQueueDropsAndCounts(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		f, tg := newAlertFixture(t, 0, maintainerID)
		m := f.component
		const incidents = 40
		failFor(m, "turnstile", 3, time.Minute)
		inFlight := tg.take(t)
		m.ServiceResult("turnstile", true)
		for range incidents - 1 {
			failFor(m, "turnstile", 3, time.Minute)
			m.ServiceResult("turnstile", true)
		}
		dropped := 0.0
		for _, event := range []string{"failing", "recovered"} {
			dropped += float64(f.metrics.GetOrCreateCounter(
				fmt.Sprintf(`yabot_maintainer_alerts_total{event=%q,outcome="dropped"}`, event)).Get())
		}
		// One alert is in flight and 64 wait in the queue.
		if want := float64(2*incidents - 1 - 64); dropped != want {
			t.Fatalf("dropped alerts = %v, want %v", dropped, want)
		}
		// Stop first so the queued alerts are not sent once the request in flight completes.
		if err := m.Stop(context.Background()); err != nil {
			t.Fatal(err)
		}
		tg.answer(t, inFlight, http.StatusOK)
		tg.idle(t)
	})
}

func TestStopLeavesRequestInFlightToSender(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		f, tg := newAlertFixture(t, 0, maintainerID, otherMaintainer)
		m := f.component
		failFor(m, "turnstile", 3, time.Minute)
		inFlight := tg.take(t)
		if err := m.Stop(context.Background()); err != nil {
			t.Fatal(err)
		}
		m.ServiceResult("turnstile", true)
		inFlight.Done(sender.DroppedResult(sender.Shutdown, sender.ErrClosed))
		tg.idle(t)
		assertAlertCount(t, f, "recovered", "dropped", 0)
		// The bubble only ends after every goroutine it started has exited.
	})
}

// failFor reports failures spread evenly over the duration.
func failFor(m interface{ ServiceResult(string, bool) }, kind string, count int, over time.Duration) {
	for i := range count {
		if i > 0 {
			time.Sleep(over / time.Duration(count-1))
		}
		m.ServiceResult(kind, false)
	}
}

func assertAlertCount(t *testing.T, f *fixture, event, outcome string, want uint64) {
	t.Helper()
	name := fmt.Sprintf(`yabot_maintainer_alerts_total{event=%q,outcome=%q}`, event, outcome)
	if got := f.metrics.GetOrCreateCounter(name).Get(); got != want {
		t.Errorf("%s = %d, want %d", name, got, want)
	}
}

// newAlertFixture starts a component inside the current bubble with a fake Telegram sender.
func newAlertFixture(t *testing.T, channelID int64, maintainers ...int64) (*fixture, *fakeTelegram) {
	t.Helper()
	f := newFixture(t)
	f.deps.Maintainers = maintainers
	f.deps.Now = time.Now
	tg := newFakeTelegram(t)
	f.deps.Sender = tg
	if channelID != 0 {
		storeAlertSettings(t, f, true, channelID)
	}
	f.mount(t)
	return f, tg
}

func storeAlertSettings(t *testing.T, f *fixture, maintainers bool, channelID int64) {
	t.Helper()
	done := make(chan error, 1)
	err := f.store.Write(func(tx *sql.Tx) error {
		_, err := tx.Exec(`INSERT INTO maintainer_settings (id, alert_maintainers, status_channel_id) VALUES (1, ?, ?)`,
			maintainers, channelID)
		return err
	}, func(err error) { done <- err })
	if err == nil {
		err = <-done
	}
	if err != nil {
		t.Fatal(err)
	}
}

type sentMessage struct {
	chatID int64
	text   string
	form   url.Values
}

// fakeTelegram hands every request to the test, which answers it explicitly.
type fakeTelegram struct {
	requests chan sender.Request
	client   *bot.Bot
	status   int
	last     url.Values
}

func newFakeTelegram(t *testing.T) *fakeTelegram {
	t.Helper()
	tg := &fakeTelegram{requests: make(chan sender.Request)}
	transport := telegramTransport(func(r *http.Request) (*http.Response, error) {
		if err := r.ParseMultipartForm(1 << 20); err != nil {
			return nil, err
		}
		tg.last = r.Form
		body := `{"ok":true,"result":{"message_id":1,"date":0,"chat":{"id":1,"type":"private"}}}`
		if tg.status != http.StatusOK {
			body = fmt.Sprintf(`{"ok":false,"error_code":%d,"description":"Forbidden: %s %s"}`, tg.status, privateReply, testToken)
		}
		return &http.Response{StatusCode: tg.status, Body: io.NopCloser(strings.NewReader(body))}, nil
	})
	var err error
	tg.client, err = bot.New(testToken, bot.WithSkipGetMe(), bot.WithHTTPClient(0, &http.Client{Transport: transport}))
	if err != nil {
		t.Fatal(err)
	}
	return tg
}

func (tg *fakeTelegram) Enqueue(req sender.Request) error {
	tg.requests <- req
	return nil
}

func (tg *fakeTelegram) take(t *testing.T) sender.Request {
	t.Helper()
	select {
	case req := <-tg.requests:
		if req.Class != sender.Background || !req.NoRetry || req.Method != "sendMessage" {
			t.Errorf("request = %s %s NoRetry=%v, want background sendMessage without retries", req.Class, req.Method, req.NoRetry)
		}
		return req
	case <-time.After(time.Hour):
		t.Fatal("no Telegram request")
		return sender.Request{}
	}
}

// answer runs the request against a reply with the given status and completes it.
func (tg *fakeTelegram) answer(t *testing.T, req sender.Request, status int) sentMessage {
	t.Helper()
	tg.status = status
	err := req.Do(context.Background(), tg.client)
	if err != nil && strings.Contains(err.Error(), testToken) {
		t.Errorf("sender would log the bot token")
	}
	req.Done(sender.Result{Outcome: telegram.Classify(err), Err: err, Attempts: 1})
	message := sentMessage{chatID: req.ChatID, text: tg.last.Get("text"), form: tg.last}
	if tg.last.Get("chat_id") != fmt.Sprint(req.ChatID) || tg.last.Has("parse_mode") {
		t.Errorf("sendMessage form = %v, want plain text to chat %d", tg.last, req.ChatID)
	}
	return message
}

func (tg *fakeTelegram) reply(t *testing.T, status int) sentMessage {
	t.Helper()
	return tg.answer(t, tg.take(t), status)
}

func (tg *fakeTelegram) expect(t *testing.T, status int, chatID int64) {
	t.Helper()
	if got := tg.reply(t, status); got.chatID != chatID {
		t.Fatalf("message went to %d, want %d", got.chatID, chatID)
	}
}

// idle asserts that no request is pending once every goroutine in the bubble has blocked.
func (tg *fakeTelegram) idle(t *testing.T) {
	t.Helper()
	synctest.Wait()
	select {
	case req := <-tg.requests:
		t.Fatalf("unexpected request to %d", req.ChatID)
	default:
	}
}
