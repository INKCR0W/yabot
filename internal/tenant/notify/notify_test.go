package notify

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"reflect"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/VictoriaMetrics/metrics"
	"github.com/go-telegram/bot"
	"github.com/go-telegram/bot/models"

	"github.com/INKCR0W/yabot/internal/platform/sender"
	"github.com/INKCR0W/yabot/internal/platform/telegram"
)

type enqueueFunc func(sender.Request) error

func (f enqueueFunc) Enqueue(request sender.Request) error { return f(request) }

type testTransport func(*http.Request) (*http.Response, error)

func (f testTransport) RoundTrip(request *http.Request) (*http.Response, error) { return f(request) }

func TestDeliveryOutcomes(t *testing.T) {
	const chatID, ownerID int64 = -101, 12
	type attempt struct {
		target int64
		result sender.Result
	}
	private := func(result sender.Result) attempt { return attempt{ownerID, result} }
	group := func(result sender.Result) attempt { return attempt{chatID, result} }
	ok := completion(telegram.OK, telegram.ReasonNone)
	forbidden := completion(telegram.Forbidden, telegram.BotBlocked)
	chatGone := completion(telegram.Done, telegram.ChatGone)

	for _, tc := range []struct {
		name        string
		channel     bool
		noOwner     bool
		attempts    []attempt
		wantOutcome string
		wantLog     string
	}{
		{name: "private success", attempts: []attempt{private(ok)}, wantOutcome: "private"},
		{name: "forbidden falls back", attempts: []attempt{private(forbidden), group(ok)}, wantOutcome: "group"},
		{name: "chat gone falls back", attempts: []attempt{private(chatGone), group(ok)}, wantOutcome: "group"},
		{name: "fallback fails", attempts: []attempt{private(chatGone), group(forbidden)}, wantOutcome: "failed", wantLog: "INFO"},
		{name: "fallback fatal is already logged", attempts: []attempt{private(chatGone), group(completion(telegram.Fatal, 0))}, wantOutcome: "failed"},
		{name: "done for another reason", attempts: []attempt{private(completion(telegram.Done, telegram.UserMissing))}, wantOutcome: "failed", wantLog: "INFO"},
		{name: "permission", attempts: []attempt{private(completion(telegram.Permission, 0))}, wantOutcome: "failed", wantLog: "INFO"},
		{name: "migration", attempts: []attempt{private(completion(telegram.Migrated, 0))}, wantOutcome: "failed", wantLog: "INFO"},
		{name: "ambiguous retry is already logged", attempts: []attempt{private(sender.Result{Outcome: telegram.Outcome{Class: telegram.Retry}, Ambiguous: true})}, wantOutcome: "failed"},
		{name: "rate limit is already logged", attempts: []attempt{private(sender.Result{Outcome: telegram.Outcome{Class: telegram.Retry, RetryAfter: time.Second}})}, wantOutcome: "failed"},
		{name: "fatal is already logged", attempts: []attempt{private(completion(telegram.Fatal, 0))}, wantOutcome: "failed"},
		{name: "unauthorized", attempts: []attempt{private(completion(telegram.Unauthorized, 0))}, wantOutcome: "failed", wantLog: "ERROR"},
		{name: "conflict", attempts: []attempt{private(completion(telegram.Conflict, 0))}, wantOutcome: "failed", wantLog: "ERROR"},
		{name: "unknown", attempts: []attempt{private(completion(telegram.Unknown, 0))}, wantOutcome: "failed", wantLog: "ERROR"},
		{name: "expired", attempts: []attempt{private(sender.DroppedResult(sender.Expired, nil))}, wantOutcome: "failed", wantLog: "INFO"},
		{name: "shut down", attempts: []attempt{private(sender.DroppedResult(sender.Shutdown, nil))}, wantOutcome: "failed", wantLog: "INFO"},
		{name: "dropped busy", attempts: []attempt{private(sender.DroppedResult(sender.Busy, sender.ErrBusy))}, wantOutcome: "failed", wantLog: "INFO"},
		{name: "drop takes precedence over forbidden", attempts: []attempt{private(sender.Result{Outcome: forbidden.Outcome, Dropped: sender.Shutdown})}, wantOutcome: "failed", wantLog: "INFO"},
		{name: "drop takes precedence over chat gone", attempts: []attempt{private(sender.Result{Outcome: chatGone.Outcome, Dropped: sender.Shutdown})}, wantOutcome: "failed", wantLog: "INFO"},
		{name: "group without owner", noOwner: true, attempts: []attempt{group(ok)}, wantOutcome: "group"},
		{name: "channel private success", channel: true, attempts: []attempt{private(ok)}, wantOutcome: "private"},
		{name: "channel without owner", channel: true, noOwner: true, wantOutcome: "undeliverable", wantLog: "INFO"},
		{name: "channel forbidden", channel: true, attempts: []attempt{private(forbidden)}, wantOutcome: "undeliverable", wantLog: "INFO"},
		{name: "channel chat gone", channel: true, attempts: []attempt{private(chatGone)}, wantOutcome: "undeliverable", wantLog: "INFO"},
		{name: "channel other failure", channel: true, attempts: []attempt{private(completion(telegram.Permission, 0))}, wantOutcome: "failed", wantLog: "INFO"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var requests []sender.Request
			var logs bytes.Buffer
			set := metrics.NewSet()
			n := newTestNotifier(t, Deps{
				Sender: enqueueFunc(func(r sender.Request) error {
					requests = append(requests, r)
					return nil
				}),
				Metrics: set,
				Log:     slog.New(slog.NewJSONHandler(&logs, nil)),
			})
			notice := Notice{ChatID: chatID, OwnerID: ownerID, Channel: tc.channel, Kind: "permission_lost"}
			if tc.noOwner {
				notice.OwnerID = 0
			}
			n.Send(notice)
			for i, attempt := range tc.attempts {
				if len(requests) != i+1 {
					t.Fatalf("requests before completion %d = %d, want %d", i, len(requests), i+1)
				}
				assertRequest(t, requests[i], attempt.target)
				assertNotifyMetrics(t, set)
				requests[i].Done(attempt.result)
			}
			if len(requests) != len(tc.attempts) {
				t.Fatalf("requests = %d, want %d", len(requests), len(tc.attempts))
			}
			assertNotifyMetrics(t, set, notifyCounter(notice.Kind, tc.wantOutcome, 1))
			assertNotifyLog(t, &logs, notice, tc.wantOutcome, tc.wantLog)
		})
	}
}

func TestRejectedEnqueueFinishesOnce(t *testing.T) {
	for _, tc := range []struct {
		name     string
		noOwner  bool
		fallback bool
		err      error
	}{
		{name: "private busy", err: sender.ErrBusy},
		{name: "group shutdown", noOwner: true, err: sender.ErrClosed},
		{name: "fallback busy", fallback: true, err: sender.ErrBusy},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var requests []sender.Request
			var logs bytes.Buffer
			set := metrics.NewSet()
			n := newTestNotifier(t, Deps{
				Sender: enqueueFunc(func(r sender.Request) error {
					requests = append(requests, r)
					if tc.fallback && len(requests) == 1 {
						return nil
					}
					return tc.err
				}),
				Log:     slog.New(slog.NewJSONHandler(&logs, nil)),
				Metrics: set,
			})
			notice := Notice{ChatID: -101, OwnerID: 12, Kind: "permission_lost"}
			if tc.noOwner {
				notice.OwnerID = 0
			}
			n.Send(notice)
			if len(requests) != 1 {
				t.Fatalf("initial requests = %d, want 1", len(requests))
			}
			if tc.fallback {
				requests[0].Done(completion(telegram.Forbidden, 0))
				if len(requests) != 2 {
					t.Fatalf("requests after fallback = %d, want 2", len(requests))
				}
			}
			assertNotifyMetrics(t, set, notifyCounter(notice.Kind, "failed", 1))
			assertNotifyLog(t, &logs, notice, "failed", "INFO")
		})
	}
}

func TestFallbackReusesPrivatePayloadAndSilencesGroup(t *testing.T) {
	var requests []sender.Request
	n := newTestNotifier(t, Deps{Sender: enqueueFunc(func(r sender.Request) error {
		requests = append(requests, r)
		return nil
	})})
	button := models.InlineKeyboardButton{Text: "Restore permissions", URL: "https://t.me/YaBot?startgroup"}
	const message = "<b>North &amp; South https://example.org</b> lost the Invite Users permission."
	notice := Notice{ChatID: -101, OwnerID: 12, Kind: "permission_lost", Text: message,
		Buttons: [][]models.InlineKeyboardButton{{button}}}
	n.Send(notice)

	var payloads []map[string]string
	upstream := newTestBot(t, func(r *http.Request) (*http.Response, error) {
		if r.Method != http.MethodPost || !strings.HasSuffix(r.URL.Path, "/sendMessage") {
			t.Errorf("request = %s %s, want POST sendMessage", r.Method, r.URL.Path)
		}
		if err := errors.Join(r.ParseMultipartForm(1<<20), r.Body.Close()); err != nil {
			return nil, err
		}
		if err := r.MultipartForm.RemoveAll(); err != nil {
			return nil, err
		}
		payload := make(map[string]string, len(r.Form))
		for name := range r.Form {
			payload[name] = r.Form.Get(name)
		}
		payloads = append(payloads, payload)
		if len(payloads) == 1 {
			return botResponse(`{"ok":false,"error_code":403,"description":"Forbidden: bot was blocked by the user"}`), nil
		}
		return botResponse(`{"ok":true,"result":{"message_id":1}}`), nil
	})
	for i, target := range []int64{notice.OwnerID, notice.ChatID} {
		if len(requests) != i+1 {
			t.Fatalf("requests before attempt %d = %d, want %d", i, len(requests), i+1)
		}
		request := requests[i]
		assertRequest(t, request, target)
		err := request.Do(t.Context(), upstream)
		request.Done(sender.Result{Outcome: telegram.Classify(err), Err: err, Attempts: 1})
		if len(payloads) != i+1 {
			t.Fatalf("payload count = %d, want %d: %v", len(payloads), i+1, err)
		}
		payload := payloads[i]
		if got := payload["link_preview_options"]; got != `{"is_disabled":true}` {
			t.Errorf("link_preview_options for %d = %q, want previews disabled", target, got)
		}
		if payload["chat_id"] != strconv.FormatInt(target, 10) || payload["text"] != message || payload["parse_mode"] != "HTML" {
			t.Fatalf("payload for %d = %v", target, payload)
		}
		if (payload["disable_notification"] == "true") != (target == notice.ChatID) {
			t.Fatalf("notification setting for %d = %q", target, payload["disable_notification"])
		}
		var markup models.InlineKeyboardMarkup
		if err := json.Unmarshal([]byte(payload["reply_markup"]), &markup); err != nil {
			t.Fatal(err)
		}
		if !reflect.DeepEqual(markup.InlineKeyboard, [][]models.InlineKeyboardButton{{button}}) {
			t.Fatalf("keyboard for %d = %+v", target, markup.InlineKeyboard)
		}
	}
	if payloads[0]["reply_markup"] != payloads[1]["reply_markup"] || len(requests) != 2 {
		t.Fatalf("fallback payloads or request count differ: %v, %d requests", payloads, len(requests))
	}
}

func TestSendMessageErrorIsSanitizedBeforeSender(t *testing.T) {
	var request sender.Request
	n := newTestNotifier(t, Deps{Sender: enqueueFunc(func(r sender.Request) error {
		request = r
		return nil
	})})
	n.Send(Notice{ChatID: -101, OwnerID: 12, Kind: "permission_lost"})
	const rawResponse = "private response fragment"
	upstream := newTestBot(t, func(r *http.Request) (*http.Response, error) {
		if err := r.Body.Close(); err != nil {
			return nil, err
		}
		return botResponse(rawResponse), nil
	})
	err := request.Do(t.Context(), upstream)
	if err == nil || telegram.Classify(err).Class != telegram.Fatal || strings.Contains(err.Error(), rawResponse) {
		t.Fatalf("sendMessage returned an unsanitized or misclassified error: %v", err)
	}
}

func TestCooldownKeysAndExpiry(t *testing.T) {
	now := time.Unix(1, 0)
	set := metrics.NewSet()
	var requests []sender.Request
	n := newTestNotifier(t, Deps{
		Sender: enqueueFunc(func(r sender.Request) error {
			requests = append(requests, r)
			return nil
		}),
		Metrics: set,
		Now:     func() time.Time { return now },
	})
	const chatID int64 = -201
	const kind = "permission_lost"
	const interval = time.Hour
	for _, tc := range []struct {
		name         string
		advance      time.Duration
		chatID       int64
		kind         string
		cooldown     time.Duration
		wantRequests int
	}{
		{"first attempt", 0, chatID, kind, interval, 1},
		{"in-flight attempt holds reservation", 0, chatID, kind, interval, 1},
		{"different kind", 0, chatID, "raid_started", interval, 2},
		{"different chat", 0, chatID - 1, kind, interval, 3},
		{"zero bypasses existing cooldown", 0, chatID, kind, 0, 4},
		{"zero leaves reservation unchanged", interval - time.Nanosecond, chatID, kind, interval, 4},
		{"send again at expiry", time.Nanosecond, chatID, kind, interval, 5},
		{"zero cooldown does not reserve a key", 0, chatID - 2, kind, 0, 6},
		{"nonzero cooldown can use the same key", 0, chatID - 2, kind, interval, 7},
	} {
		t.Run(tc.name, func(t *testing.T) {
			now = now.Add(tc.advance)
			n.Send(Notice{ChatID: tc.chatID, OwnerID: 52, Kind: tc.kind, Cooldown: tc.cooldown})
			if len(requests) != tc.wantRequests {
				t.Fatalf("requests = %d, want %d", len(requests), tc.wantRequests)
			}
		})
	}
	assertNotifyMetrics(t, set, notifyCounter(kind, "cooldown", 2))
	if len(n.cooldowns) != 2 {
		t.Errorf("cooldown entries = %d, want two live reservations", len(n.cooldowns))
	}
}

func TestCooldownStillAppliesAfterFailure(t *testing.T) {
	for _, tc := range []struct {
		name string
		err  error
	}{
		{"rejected enqueue", sender.ErrBusy},
		{"failed delivery", nil},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var requests []sender.Request
			set := metrics.NewSet()
			n := newTestNotifier(t, Deps{
				Sender: enqueueFunc(func(r sender.Request) error {
					requests = append(requests, r)
					return tc.err
				}),
				Metrics: set,
				Now:     func() time.Time { return time.Unix(1, 0) },
			})
			notice := Notice{ChatID: -201, OwnerID: 52, Kind: "permission_lost", Cooldown: time.Hour}
			n.Send(notice)
			if tc.err == nil {
				requests[0].Done(completion(telegram.Retry, 0))
			}
			n.Send(notice)
			if len(requests) != 1 {
				t.Fatalf("enqueue calls = %d, want 1", len(requests))
			}
			assertNotifyMetrics(t, set, notifyCounter(notice.Kind, "cooldown", 1), notifyCounter(notice.Kind, "failed", 1))
		})
	}
}

func TestConcurrentSendReservesCooldownOnce(t *testing.T) {
	const calls = 32
	requests := make(chan sender.Request, calls)
	set := metrics.NewSet()
	n := newTestNotifier(t, Deps{
		Sender: enqueueFunc(func(r sender.Request) error {
			requests <- r
			return nil
		}),
		Metrics: set,
		Now:     func() time.Time { return time.Unix(1, 0) },
	})
	notice := Notice{ChatID: -201, OwnerID: 52, Kind: "permission_lost", Cooldown: time.Hour}
	start := make(chan struct{})
	var sent sync.WaitGroup
	for range calls {
		sent.Go(func() {
			<-start
			n.Send(notice)
		})
	}
	close(start)
	sent.Wait()
	if len(requests) != 1 {
		t.Fatalf("enqueue calls = %d, want 1", len(requests))
	}
	(<-requests).Done(completion(telegram.OK, 0))
	assertNotifyMetrics(t, set, notifyCounter(notice.Kind, "cooldown", calls-1), notifyCounter(notice.Kind, "private", 1))
}

func newTestNotifier(t *testing.T, d Deps) *Notifier {
	t.Helper()
	n, err := New(d)
	if err != nil {
		t.Fatal(err)
	}
	return n
}

func newTestBot(t *testing.T, transport testTransport) *bot.Bot {
	t.Helper()
	upstream, err := bot.New("123456:fake-notify-test", bot.WithSkipGetMe(), bot.WithServerURL("https://bot.test"),
		bot.WithHTTPClient(0, &http.Client{Transport: transport}))
	if err != nil {
		t.Fatal(err)
	}
	return upstream
}

func botResponse(body string) *http.Response {
	return &http.Response{StatusCode: http.StatusOK, Header: make(http.Header), Body: io.NopCloser(strings.NewReader(body))}
}

func completion(class telegram.Class, reason telegram.Reason) sender.Result {
	return sender.Result{Outcome: telegram.Outcome{Class: class, Reason: reason}}
}

func assertRequest(t *testing.T, request sender.Request, target int64) {
	t.Helper()
	if request.ChatID != target || request.Class != sender.Background || !request.NoRetry || request.Method != "sendMessage" {
		t.Errorf("request = %+v, want a background sendMessage to %d with NoRetry", request, target)
	}
}

func notifyCounter(kind, outcome string, count int) string {
	return fmt.Sprintf(`yabot_notify_total{kind=%q,outcome=%q} %d`, kind, outcome, count)
}

func assertNotifyMetrics(t *testing.T, set *metrics.Set, want ...string) {
	t.Helper()
	var exposition bytes.Buffer
	set.WritePrometheus(&exposition)
	if got := strings.TrimSpace(exposition.String()); got != strings.Join(want, "\n") {
		t.Fatalf("metrics = %q, want %q", got, want)
	}
}

func assertNotifyLog(t *testing.T, logs *bytes.Buffer, notice Notice, outcome, level string) {
	t.Helper()
	if level == "" {
		if logs.Len() != 0 {
			t.Fatalf("unexpected notification logs: %s", logs)
		}
		return
	}
	if strings.Count(logs.String(), "\n") != 1 {
		t.Fatalf("want one notification log, got %q", logs)
	}
	var entry map[string]any
	if err := json.Unmarshal(logs.Bytes(), &entry); err != nil {
		t.Fatal(err)
	}
	if len(entry) != 6 || entry["level"] != level || entry["chat_id"] != float64(notice.ChatID) ||
		entry["kind"] != notice.Kind || entry["outcome"] != outcome {
		t.Fatalf("unexpected notification log: %s", logs)
	}
}
