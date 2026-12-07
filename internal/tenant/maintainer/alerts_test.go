package maintainer_test

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net/http"
	"strings"
	"testing"
	"time"

	"github.com/go-telegram/bot"

	"github.com/INKCR0W/yabot/internal/platform/sender"
	"github.com/INKCR0W/yabot/internal/platform/store"
	"github.com/INKCR0W/yabot/internal/platform/telegram"
	"github.com/INKCR0W/yabot/internal/tenant/chats"
)

const (
	channelResult = `{"ok":true,"result":{"id":-81,"type":"channel","title":"Remote title"}}`
	adminResult   = `{"ok":true,"result":{"status":"administrator","can_invite_users":true,"can_post_messages":true}}`
	defaultAlerts = `{"maintainers":true,"status_channel":null}`
)

func TestAlertSettingsPersistAndClear(t *testing.T) {
	for _, tc := range []struct {
		name, value, wireChatID, title string
	}{
		{"username with chat record", "@status_channel", "@status_channel", "Local title"},
		{"numeric ID without chat record", "-81", "-81", ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := newFixture(t)
			if tc.title != "" {
				f.chats.states[-81] = chats.ChatSnapshot{ChatID: -81, Title: tc.title, State: chats.Active}
			}
			calls := setupTelegram(t, f, []botReply{
				{"getChat", tc.wireChatID, 200, channelResult},
				{"getChatMember", "-81", 200, adminResult},
			})
			assertJSON(t, f.request(t, "GET", alertsPath, "", maintainerID), 200, defaultAlerts)
			payload := fmt.Sprintf(`{"maintainers":false,"status_channel":%q}`, tc.value)
			want := fmt.Sprintf(`{"maintainers":false,"status_channel":{"id":-81,"title":%q}}`, tc.title)
			assertJSON(t, f.request(t, "PUT", alertsPath, payload, maintainerID), 200, want)
			assertJSON(t, f.request(t, "GET", alertsPath, "", maintainerID), 200, want)
			f.component = nil
			assertJSON(t, f.request(t, "GET", alertsPath, "", maintainerID), 200, want)
			assertJSON(t, f.request(t, "PUT", alertsPath, clearChannel, maintainerID), 200,
				`{"maintainers":false,"status_channel":null}`)
			f.component = nil
			assertJSON(t, f.request(t, "GET", alertsPath, "", maintainerID), 200,
				`{"maintainers":false,"status_channel":null}`)
			if *calls != 2 {
				t.Errorf("Telegram calls = %d, want 2", *calls)
			}
		})
	}
}

func TestAlertSettingsVerifyChannelAndBotPermissions(t *testing.T) {
	const secret = "private telegram response detail"
	for _, tc := range []struct {
		name                        string
		getChatStatus, memberStatus int
		chat, member                string
		status                      int
		code                        string
	}{
		{name: "not a channel", getChatStatus: 200, chat: `{"ok":true,"result":{"id":-81,"type":"supergroup"}}`,
			status: 422, code: "channel_unavailable"},
		{name: "not an administrator", getChatStatus: 200, memberStatus: 200, chat: channelResult,
			member: `{"ok":true,"result":{"status":"member"}}`, status: 422, code: "channel_unavailable"},
		{name: "missing post permission", getChatStatus: 200, memberStatus: 200, chat: channelResult,
			member: `{"ok":true,"result":{"status":"administrator","can_invite_users":true}}`, status: 422, code: "channel_unavailable"},
		{name: "missing invite permission", getChatStatus: 200, memberStatus: 200, chat: channelResult,
			member: `{"ok":true,"result":{"status":"administrator","can_post_messages":true}}`, status: 422, code: "channel_unavailable"},
		{name: "channel missing", getChatStatus: 400,
			chat:   `{"ok":false,"error_code":400,"description":"Bad Request: chat not found ` + secret + `"}`,
			status: 422, code: "channel_unavailable"},
		{name: "cannot access member", getChatStatus: 200, memberStatus: 403, chat: channelResult,
			member: `{"ok":false,"error_code":403,"description":"Forbidden: bot is not a member of the channel chat"}`,
			status: 422, code: "channel_unavailable"},
		{name: "temporarily unavailable", getChatStatus: 503,
			chat: `{"ok":false,"error_code":503,"description":"` + secret + `"}`, status: 503, code: "busy"},
		{name: "member lookup unavailable", getChatStatus: 200, memberStatus: 503, chat: channelResult,
			member: `{"ok":false,"error_code":503,"description":"` + secret + `"}`, status: 503, code: "busy"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := newFixture(t)
			replies := []botReply{{"getChat", "@status_channel", tc.getChatStatus, tc.chat}}
			if tc.member != "" {
				replies = append(replies, botReply{"getChatMember", "-81", tc.memberStatus, tc.member})
			}
			calls := setupTelegram(t, f, replies)
			assertError(t, f.request(t, "PUT", alertsPath, `{"maintainers":false,"status_channel":"@status_channel"}`, maintainerID),
				tc.status, tc.code)
			assertJSON(t, f.request(t, "GET", alertsPath, "", maintainerID), 200, defaultAlerts)
			if *calls != len(replies) {
				t.Errorf("Telegram calls = %d, want %d", *calls, len(replies))
			}
			if len(f.log.records) != 1 || !strings.HasPrefix(f.log.records[0], "INFO ") ||
				strings.Contains(f.log.records[0], secret) || strings.Contains(f.log.records[0], "@status_channel") {
				t.Errorf("unexpected logs: %v", f.log.records)
			}
			if count := f.metrics.GetOrCreateCounter(fmt.Sprintf(`yabot_maintainer_errors_total{outcome=%q}`, tc.code)).Get(); count != 1 {
				t.Errorf("failure count = %d, want 1", count)
			}
		})
	}
}

func TestAlertSettingsRequireBothFieldsAndValidTarget(t *testing.T) {
	f := newFixture(t)
	for _, body := range []string{
		`{}`, `{"maintainers":false}`, `{"status_channel":""}`, `{"maintainers":null,"status_channel":""}`,
		`{"maintainers":true,"status_channel":null}`, `{"maintainers":true,"status_channel":-81}`,
		`{"maintainers":true,"status_channel":"0"}`, `{"maintainers":true,"status_channel":"4503599627370496"}`,
		`{"maintainers":true,"status_channel":"@"}`, `{"maintainers":true,"status_channel":"bad"}`,
	} {
		t.Run(body, func(t *testing.T) {
			assertError(t, f.request(t, "PUT", alertsPath, body, maintainerID), 400, "bad_request")
		})
	}
	assertJSON(t, f.request(t, "GET", alertsPath, "", maintainerID), 200, defaultAlerts)
}

func TestAlertSettingsFailedWritesLeaveSnapshotUnchanged(t *testing.T) {
	const privateText = "private database detail"
	for _, tc := range []struct {
		name, level string
		err         error
	}{
		{"busy", "INFO", store.ErrBusy},
		{"rollback", "ERROR", &store.OpError{Err: errors.New(privateText)}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := newFixture(t)
			f.deps.Store = failingAlertStore{f.store, tc.err}
			assertError(t, f.request(t, "PUT", alertsPath, clearChannel, maintainerID), 503, "busy")
			assertJSON(t, f.request(t, "GET", alertsPath, "", maintainerID), 200, defaultAlerts)
			if len(f.log.records) != 1 || !strings.HasPrefix(f.log.records[0], tc.level+" ") ||
				strings.Contains(f.log.records[0], privateText) {
				t.Errorf("unexpected logs: %v", f.log.records)
			}
		})
	}
}

type failingAlertStore struct {
	*store.Store
	err error
}

func (s failingAlertStore) Write(_ store.Op, done func(error)) error {
	if errors.Is(s.err, store.ErrBusy) {
		return s.err
	}
	done(s.err)
	return nil
}

type botReply struct {
	method, chatID string
	status         int
	body           string
}

type telegramTransport func(*http.Request) (*http.Response, error)

func (f telegramTransport) RoundTrip(r *http.Request) (*http.Response, error) { return f(r) }

func setupTelegram(t *testing.T, f *fixture, replies []botReply) *int {
	t.Helper()
	calls := 0
	transport := telegramTransport(func(r *http.Request) (*http.Response, error) {
		index := calls
		calls++
		if index >= len(replies) {
			return nil, fmt.Errorf("unexpected request to %s", r.URL.Path)
		}
		reply := replies[index]
		if !strings.HasSuffix(r.URL.Path, "/"+reply.method) {
			t.Errorf("Telegram method = %s, want %s", r.URL.Path, reply.method)
		}
		if err := r.ParseMultipartForm(1 << 20); err != nil {
			return nil, err
		}
		if r.Form.Get("chat_id") != reply.chatID || reply.method == "getChatMember" && r.Form.Get("user_id") != "900" {
			t.Errorf("Telegram parameters = %+v, want chat_id %s and own bot for member lookup", r.Form, reply.chatID)
		}
		return &http.Response{StatusCode: reply.status, Body: io.NopCloser(strings.NewReader(reply.body))}, nil
	})
	client, err := bot.New(testToken, bot.WithSkipGetMe(), bot.WithHTTPClient(0, &http.Client{Transport: transport}))
	if err != nil {
		t.Fatal(err)
	}
	f.deps.Sender = sendFunc(func(req sender.Request) error {
		if req.Class != sender.Interactive || !req.Deadline.Equal(f.now.Add(5*time.Second)) {
			t.Errorf("sender request = %s with deadline %s", req.Class, req.Deadline)
		}
		err := req.Do(context.Background(), client)
		if err != nil && (strings.Contains(err.Error(), testToken) || strings.Contains(err.Error(), "private telegram response detail")) {
			t.Errorf("sender received a Telegram error containing private data")
		}
		req.Done(sender.Result{Outcome: telegram.Classify(err), Err: err, Attempts: 1})
		return nil
	})
	return &calls
}
