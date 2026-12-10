package maintainer_test

import (
	"context"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/go-telegram/bot"

	"github.com/INKCR0W/yabot/internal/platform/sender"
	"github.com/INKCR0W/yabot/internal/platform/telegram"
)

type chatReply struct {
	status int
	body   string
}

// answerChats answers getChat by chat_id and counts the calls, which must use class.
func answerChats(t *testing.T, f *fixture, class sender.Class, replies map[string]chatReply) *atomic.Int64 {
	t.Helper()
	var calls atomic.Int64
	client, err := bot.New(testToken, bot.WithSkipGetMe(), bot.WithHTTPClient(0, &http.Client{Transport: telegramTransport(
		func(r *http.Request) (*http.Response, error) {
			if err := r.ParseMultipartForm(1 << 20); err != nil {
				return nil, err
			}
			if !strings.HasSuffix(r.URL.Path, "/getChat") {
				t.Errorf("Telegram method = %s, want getChat", r.URL.Path)
			}
			reply, ok := replies[r.Form.Get("chat_id")]
			if !ok {
				t.Errorf("unexpected getChat for %q", r.Form.Get("chat_id"))
				reply = chatReply{http.StatusBadRequest, `{"ok":false,"error_code":400,"description":"Bad Request: chat not found"}`}
			}
			return &http.Response{StatusCode: reply.status, Body: io.NopCloser(strings.NewReader(reply.body))}, nil
		})}))
	if err != nil {
		t.Fatal(err)
	}
	f.deps.Sender = sendFunc(func(req sender.Request) error {
		calls.Add(1)
		if remaining := time.Until(req.Deadline); req.Class != class || !req.NoRetry ||
			remaining <= 0 || remaining > 5*time.Second {
			t.Errorf("sender request = %s NoRetry=%t deadline %s", req.Class, req.NoRetry, req.Deadline)
		}
		err := req.Do(context.Background(), client)
		if err != nil && strings.Contains(err.Error(), testToken) {
			t.Errorf("sender received a Telegram error containing the bot token")
		}
		req.Done(sender.Result{Outcome: telegram.Classify(err), Err: err, Attempts: 1})
		return nil
	})
	return &calls
}

func TestPeerPreview(t *testing.T) {
	const peersPath = basePath + "/peers/"
	notFound := chatReply{http.StatusBadRequest, `{"ok":false,"error_code":400,"description":"Bad Request: chat not found"}`}
	for _, tc := range []struct {
		name, ref, wireChatID string
		reply                 chatReply
		want                  string
	}{
		{"user by ID", "14", "14", chatReply{200, `{"ok":true,"result":{"id":14,"type":"private","first_name":"Ann","last_name":"Lee","username":"ann"}}`},
			`{"id":14,"name":"Ann Lee","username":"ann","type":"user"}`},
		{"user without last name", "16", "16", chatReply{200, `{"ok":true,"result":{"id":16,"type":"private","first_name":"Bo"}}`},
			`{"id":16,"name":"Bo","username":"","type":"user"}`},
		{"supergroup by name", "@room", "@room", chatReply{200, `{"ok":true,"result":{"id":-1001,"type":"supergroup","title":"Room","username":"room"}}`},
			`{"id":-1001,"name":"Room","username":"room","type":"group"}`},
		{"basic group by ID", "-5", "-5", chatReply{200, `{"ok":true,"result":{"id":-5,"type":"group","title":"Old room"}}`},
			`{"id":-5,"name":"Old room","username":"","type":"group"}`},
		{"channel by name", "@news", "@news", chatReply{200, `{"ok":true,"result":{"id":-1002,"type":"channel","title":"News","username":"news"}}`},
			`{"id":-1002,"name":"News","username":"news","type":"channel"}`},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := newFixture(t)
			calls := answerChats(t, f, sender.Interactive, map[string]chatReply{tc.wireChatID: tc.reply})
			assertJSON(t, f.request(t, "GET", peersPath+tc.ref, "", maintainerID), 200, tc.want)
			if got := calls.Load(); got != 1 {
				t.Errorf("Telegram calls = %d, want 1", got)
			}
			if len(f.log.records) != 0 {
				t.Errorf("successful preview logged %v", f.log.records)
			}
		})
	}
	for _, tc := range []struct {
		name, ref string
		reply     chatReply
		status    int
		code      string
	}{
		{"unknown chat", "@missing", notFound, 404, "not_found"},
		{"unknown user", "17", chatReply{400, `{"ok":false,"error_code":400,"description":"Bad Request: user not found"}`}, 404, "not_found"},
		{"deactivated account", "19", chatReply{403, `{"ok":false,"error_code":403,"description":"Forbidden: user is deactivated"}`}, 404, "not_found"},
		{"Telegram unavailable", "18", chatReply{502, `{"ok":false,"error_code":502,"description":"Bad Gateway"}`}, 503, "busy"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := newFixture(t)
			answerChats(t, f, sender.Interactive, map[string]chatReply{tc.ref: tc.reply})
			assertError(t, f.request(t, "GET", peersPath+tc.ref, "", maintainerID), tc.status, tc.code)
			if len(f.log.records) != 1 || !strings.HasPrefix(f.log.records[0], "INFO ") {
				t.Errorf("failed preview logs = %v, want one Info record", f.log.records)
			}
		})
	}
	t.Run("client gone during lookup", func(t *testing.T) {
		f := newFixture(t)
		held := make(chan sender.Request, 1)
		f.deps.Sender = sendFunc(func(req sender.Request) error {
			held <- req
			return nil
		})
		f.mount(t)
		ctx, cancel := context.WithCancel(t.Context())
		done := make(chan *httptest.ResponseRecorder, 1)
		go func() { done <- f.requestContext(t, ctx, "GET", peersPath+"14", "", maintainerID) }()
		req := <-held
		cancel()
		assertError(t, <-done, 503, "busy")
		req.Done(sender.Result{})
	})
	f := newFixture(t)
	for _, ref := range []string{"@", "name", "0", "1.5", "4503599627370496", "-4503599627370496", "%40"} {
		t.Run("invalid "+ref, func(t *testing.T) {
			assertError(t, f.request(t, "GET", peersPath+ref, "", maintainerID), 400, "bad_request")
		})
	}
	assertError(t, f.request(t, "GET", peersPath+"14", "", 72), 403, "forbidden")
}
