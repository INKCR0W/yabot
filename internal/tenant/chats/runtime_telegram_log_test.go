package chats

import (
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"net/url"
	"strings"
	"testing"
	"time"

	"github.com/go-telegram/bot"
	"github.com/go-telegram/bot/models"

	"github.com/INKCR0W/yabot/internal/platform/sender"
	"github.com/INKCR0W/yabot/internal/platform/telegram"
)

const telegramLogTestToken = "12345:test"

func TestRuntimeSenderLogsTelegramAPIDescriptions(t *testing.T) {
	t.Parallel()
	const id int64 = -100715
	const private = "private untyped response description"
	encoded := url.QueryEscape(telegramLogTestToken)
	encodedLower := strings.ReplaceAll(encoded, "%3A", "%3a")
	for _, tc := range []struct {
		name    string
		status  int
		body    string
		outcome telegram.Outcome
		want    string
	}{
		{name: "bad request", status: http.StatusBadRequest,
			body: fmt.Sprintf(`{"ok":false,"error_code":400,"description":"Bad Request: malformed chat ID (%s, %s, %s)"}`,
				telegramLogTestToken, encoded, encodedLower),
			outcome: telegram.Outcome{Class: telegram.Fatal}, want: "Bad Request: malformed chat ID (***, ***, ***)"},
		{name: "forbidden", status: http.StatusForbidden,
			body:    `{"ok":false,"error_code":403,"description":"Forbidden: bot cannot access this chat"}`,
			outcome: telegram.Outcome{Class: telegram.Forbidden}, want: "Forbidden: bot cannot access this chat"},
		{name: "not found", status: http.StatusNotFound,
			body:    `{"ok":false,"error_code":404,"description":"Not Found: method unavailable"}`,
			outcome: telegram.Outcome{Class: telegram.Fatal}, want: "Not Found: method unavailable"},
		{name: "too many requests", status: http.StatusTooManyRequests,
			body:    `{"ok":false,"error_code":429,"description":"Too Many Requests: retry after 2","parameters":{"retry_after":2}}`,
			outcome: telegram.Outcome{Class: telegram.Retry, RateLimited: true, RetryAfter: 2 * time.Second}, want: "Too Many Requests: retry after 2"},
		{name: "migration", status: http.StatusBadRequest,
			body:    `{"ok":false,"error_code":400,"description":"Bad Request: group chat was upgraded to a supergroup chat","parameters":{"migrate_to_chat_id":-100716}}`,
			outcome: telegram.Outcome{Class: telegram.Migrated, MigrateTo: -100716}, want: "Bad Request: group chat was upgraded to a supergroup chat"},
		{name: "untyped API error", status: http.StatusTeapot,
			body:    `{"ok":false,"error_code":418,"description":"` + private + `"}`,
			outcome: telegram.Outcome{Class: telegram.Fatal}, want: "telegram request failed (fatal, *errors.errorString)"},
		{name: "zero API code", status: http.StatusOK,
			body:    `{"ok":false,"error_code":0,"description":"` + private + `"}`,
			outcome: telegram.Outcome{Class: telegram.Fatal}, want: "telegram request failed (fatal, *errors.errorString)"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			h := newRuntimeHarness(t, runtimeOptions{})
			joinDeliveryChat(h, id, 1, models.ChatTypeSupergroup, true)
			request := h.nextRequest("getChat")
			request.NoRetry = true
			result := runRuntimeSenderLogRequest(h, request, tc.status, tc.body)
			if result.Outcome != tc.outcome || result.Err == nil || result.Err.Error() != tc.want {
				t.Fatalf("sender API result = %+v, want outcome %+v with %q", result, tc.outcome, tc.want)
			}
			switch tc.outcome.Class {
			case telegram.Fatal:
				h.assertLog(slog.LevelError, "sender request failed", "method", "getChat", "chat_id", id, "error", tc.want)
			case telegram.Retry:
				h.assertLog(slog.LevelInfo, "sender request completed with retryable outcome",
					"method", "getChat", "chat_id", id, "error", tc.want)
			}
			h.logs.mu.Lock()
			logs := h.logs.records.String()
			h.logs.mu.Unlock()
			for _, unsafe := range []string{telegramLogTestToken, encoded, encodedLower, private} {
				if strings.Contains(logs, unsafe) {
					t.Fatal("sender log contains unsanitized API error text")
				}
			}
		})
	}
}

func TestRuntimeSenderLogsOmitTelegramResponseBodies(t *testing.T) {
	t.Parallel()
	const (
		id    int64 = -100714
		title       = "Private Fixture Chat Title"
		body        = `{"ok":true,"result":{"title":"` + title + `",`
	)
	probe := []struct{ method, payload string }{
		{"getChat", deliveryProbeChat(id, models.ChatTypeSupergroup)},
		{"getChatMember", runtimeProbeAdmin},
		{"getChatAdministrators", runtimeProbeOwner},
	}
	for _, method := range []string{"getChat", "getChatMember", "getChatAdministrators", "leaveChat", "sendMessage"} {
		t.Run(method, func(t *testing.T) {
			h := newRuntimeHarness(t, runtimeOptions{configure: func(d *runtimeDeps) { d.AcceptNewChats = method != "leaveChat" }})
			joinDeliveryChat(h, id, 1, models.ChatTypeSupergroup, true)
			if method != "leaveChat" {
				for _, stage := range probe {
					if stage.method == method {
						break
					}
					h.finishRequest(h.nextRequest(stage.method), stage.payload)
				}
			}
			result := runRuntimeSenderLogRequest(h, h.nextRequest(method), http.StatusOK, body)
			h.logs.mu.Lock()
			logs := h.logs.records.String()
			h.logs.mu.Unlock()
			if strings.Contains(logs, title) {
				t.Fatal("sender log contains the chat title from the malformed response")
			}
			if result.Outcome.Class != telegram.Fatal || result.Err == nil || strings.Contains(result.Err.Error(), title) {
				t.Fatalf("malformed response returned an unsafe error or wrong outcome (%s)", result.Outcome.Class)
			}
			h.assertLog(slog.LevelError, "sender request failed", "method", method, "chat_id", id,
				"error", "telegram request failed (fatal, *json.SyntaxError)")
		})
	}
}

func runRuntimeSenderLogRequest(h *runtimeHarness, request sender.Request, status int, body string) sender.Result {
	h.t.Helper()
	upstream, err := bot.New(telegramLogTestToken, bot.WithSkipGetMe(), bot.WithServerURL("https://telegram.test"),
		bot.WithHTTPClient(0, &http.Client{Transport: runtimeTransport(func(r *http.Request) (*http.Response, error) {
			if !strings.HasSuffix(r.URL.Path, "/"+request.Method) {
				h.t.Errorf("SDK made an unexpected request for %s", request.Method)
			}
			return &http.Response{StatusCode: status, Body: io.NopCloser(strings.NewReader(body))}, nil
		})}))
	if err != nil {
		h.t.Fatal(err)
	}
	outbound, err := sender.New(sender.Deps{
		Bot: upstream, Log: slog.New(slog.NewJSONHandler(&h.logs, nil)),
		Workers: 1, CapInteractive: 1, CapBackground: 1, MessageRPS: 10, MessageBurst: 1, MessageWorkers: 1,
		ClassWeights: [4]int{1, 1, 1, 1}, ChatQueue: 1,
	})
	if err != nil {
		h.t.Fatal(err)
	}
	if err := outbound.Start(h.t.Context()); err != nil {
		h.t.Fatal(err)
	}
	defer runtimeStop(h.t, outbound.Stop)
	finished := make(chan sender.Result, 1)
	done := request.Done
	request.Done = func(result sender.Result) {
		done(result)
		finished <- result
	}
	if err := outbound.Enqueue(request); err != nil {
		h.t.Fatal(err)
	}
	return runtimeReceive(h.t, finished)
}
