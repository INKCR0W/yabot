package guard

import (
	"fmt"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/INKCR0W/yabot/internal/platform/sender"
	"github.com/INKCR0W/yabot/internal/platform/telegram"
)

func TestDeliveryErrorsRedactBotToken(t *testing.T) {
	const token = "123456:fake"
	g := newPrivateRuntime(t, nil).g
	for _, tc := range []struct {
		method string
		status int
	}{
		{sendMessageMethod, http.StatusNotFound},
		{p0Method, http.StatusOK},
		{answerMethod, http.StatusBadRequest},
	} {
		t.Run(fmt.Sprintf("%s/%d", tc.method, tc.status), func(t *testing.T) {
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				w.WriteHeader(tc.status)
				body := r.URL.Path
				if tc.status == http.StatusBadRequest {
					body = fmt.Sprintf(`{"ok":false,"error_code":400,"description":"Bad Request: %s"}`, body)
				}
				if _, err := fmt.Fprint(w, body); err != nil {
					t.Error(err)
				}
			}))
			defer server.Close()
			client, err := telegram.New(telegram.Config{Token: token, ServerURL: server.URL, Skew: telegram.NewTimeSkew(nil, nil)})
			requireE2E(t, err)
			var logs strings.Builder
			q, err := sender.New(sender.Deps{Bot: client.Bot, Log: slog.New(slog.NewTextHandler(&logs, nil)),
				Workers: 1, CapInteractive: 1, CapBackground: 1, MessageRPS: 25, MessageBurst: 8, MessageWorkers: 1,
				ClassWeights: [4]int{8, 4, 2, 1}, ChatQueue: 8})
			requireE2E(t, err)
			requireE2E(t, q.Start(t.Context()))
			effect := sendEffect{Method: tc.method, Chat: apiChat, User: apiUser, UserChatID: apiUser, QueryID: "query"}
			result := sender.Call(q, sender.Request{Method: tc.method, Class: sender.Decision, ChatID: apiChat, Do: g.botCall(effect, "en", new(bool))})
			requireE2E(t, q.Stop(t.Context()))
			if result.Outcome != (telegram.Outcome{Class: telegram.Fatal}) || result.Err == nil {
				t.Fatalf("delivery result = %+v, want fatal", result)
			}
			if !strings.Contains(logs.String(), tc.method) || strings.Contains(logs.String(), token) {
				t.Errorf("expected redacted sender failure, got %q", logs.String())
			}
		})
	}
}
