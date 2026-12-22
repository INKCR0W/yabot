package commands_test

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"net/url"
	"path"
	"slices"
	"strconv"
	"strings"
	"sync"
	"testing"
	"testing/synctest"
	"time"

	"github.com/INKCR0W/yabot/internal/feature/commands"
	"github.com/INKCR0W/yabot/internal/platform/dispatch"
	"github.com/INKCR0W/yabot/internal/platform/i18n"
	"github.com/INKCR0W/yabot/internal/platform/janitor"
	"github.com/INKCR0W/yabot/internal/platform/obs"
	"github.com/INKCR0W/yabot/internal/platform/sender"
	"github.com/INKCR0W/yabot/internal/platform/store"
	"github.com/INKCR0W/yabot/internal/platform/store/storetest"
	"github.com/INKCR0W/yabot/internal/platform/telegram"
	"github.com/INKCR0W/yabot/internal/tenant/authz"
	"github.com/INKCR0W/yabot/internal/tenant/chats"
	"github.com/INKCR0W/yabot/internal/tenant/erasure"
	"github.com/INKCR0W/yabot/internal/tenant/moderation"
	"github.com/INKCR0W/yabot/internal/tenant/peerlist"
	"github.com/INKCR0W/yabot/internal/tenant/settings"
	"github.com/VictoriaMetrics/metrics"
	"github.com/go-telegram/bot"
	"github.com/go-telegram/bot/models"
)

const (
	flowChat        int64 = -201
	flowOtherChat   int64 = -202
	flowOperator    int64 = 41
	flowTarget      int64 = 72
	flowThread            = 77
	flowMailboxSize       = 4
	flowWait              = 10 * time.Second
)

func TestPrivateStartSendsLocalizedSettingsLink(t *testing.T) {
	for _, tc := range []struct {
		name, telegram, text, button string
		preference                   func(int64) string
	}{
		{"follow Telegram", "zh-CN", "入群申请", "打开设置", func(int64) string { return "" }},
		{"prefer English", "zh-CN", "verify join requests", "Open Settings", flowStartPreference("en")},
		{"prefer Chinese", "en-US", "入群申请", "打开设置", flowStartPreference("zh")},
	} {
		t.Run(tc.name, func(t *testing.T) {
			testPrivateStart(t, tc.telegram, tc.text, tc.button, tc.preference)
		})
	}
}

func flowStartPreference(language string) func(int64) string {
	return func(userID int64) string {
		if userID == flowOperator {
			return language
		}
		return ""
	}
}

func testPrivateStart(t *testing.T, telegram, wantText, wantButton string, preference func(int64) string) {
	t.Helper()
	synctest.Test(t, func(t *testing.T) {
		s, calls := newFlowSender(t, func(context.Context) error { return errors.New("unexpected kick") })
		f := startCommandFlow(t, 1, nil, commands.Deps{
			Chats: flowStateFunc(func(chatID int64) (chats.ChatSnapshot, bool) {
				t.Errorf("private command looked up chat state for %d", chatID)
				return chats.ChatSnapshot{}, false
			}),
			Sender: s, Lists: &flowListStub{}, UserLanguage: preference,
			Authz: flowMemberFunc(func(context.Context, int64, int64) (authz.Member, error) {
				t.Error("private command required authorization")
				return authz.Member{}, authz.ErrForbidden
			}),
		})
		startFlowSender(t, s)
		m := models.Message{
			ID: 81, Chat: models.Chat{ID: flowOperator, Type: models.ChatTypePrivate},
			From: &models.User{ID: flowOperator, LanguageCode: telegram}, Text: "/start payload",
			Entities: []models.MessageEntity{{Type: models.MessageEntityTypeBotCommand, Length: len("/start")}},
		}
		unmatched := m
		unmatched.SenderChat = &models.Chat{ID: flowChat}
		checkFlow(t, f.router.Accept(&models.Update{ID: 1, Message: &unmatched}, time.Now()).Wait(flowWait))
		checkFlow(t, f.router.Accept(&models.Update{ID: 2, Message: &m}, time.Now()).Wait(flowWait))
		call := takeFlow(t, calls)
		var markup models.InlineKeyboardMarkup
		checkFlow(t, json.Unmarshal([]byte(call.form.Get("reply_markup")), &markup))
		if call.method != "sendMessage" || call.form.Get("chat_id") != strconv.FormatInt(flowOperator, 10) ||
			!strings.Contains(call.form.Get("text"), wantText) ||
			len(markup.InlineKeyboard) != 1 || len(markup.InlineKeyboard[0]) != 1 {
			t.Fatalf("unexpected welcome request: %s %v", call.method, call.form)
		}
		button := markup.InlineKeyboard[0][0]
		if button.Text != wantButton || button.WebApp == nil || button.WebApp.URL != "https://flow.example/s/" {
			t.Errorf("unexpected settings button: %+v", button)
		}
		synctest.Wait()
		assertNoFlowValue(t, calls)
		f.assertOutcomes(map[string]uint64{flowMetric("start", "ok"): 1})
		if got := f.metrics.GetOrCreateCounter("yabot_dispatch_unrouted_total").Get(); got != 1 {
			t.Errorf("unrouted updates = %d, want 1", got)
		}
	})
}

func TestBanThenUnbanWithSQLite(t *testing.T) {
	for _, access := range []string{"admins", "owner"} {
		t.Run(access, func(t *testing.T) {
			dir := storetest.TempDir(t)
			synctest.Test(t, func(t *testing.T) { testBanThenUnbanWithSQLite(t, dir, access) })
		})
	}
}

func testBanThenUnbanWithSQLite(t *testing.T, dir, access string) {
	db, lists := newFlowDatabase(t, dir)
	releaseKick := make(chan struct{})
	s, calls := newFlowSender(t, func(ctx context.Context) error {
		select {
		case <-releaseKick:
			return nil
		case <-ctx.Done():
			return ctx.Err()
		}
	})
	view := newFlowView()
	f := startCommandFlow(t, 2, db, commands.Deps{
		Chats: view, Sender: s, Authz: newFlowAuthz(t, view, s), Lists: lists,
	})
	f.setAccess(access)
	startFlowSender(t, s)

	f.accept(flowChat, 101, "/ban 72")
	assertFlowCall(t, takeFlow(t, calls), "getChatMember", "41")
	assertFlowCall(t, takeFlow(t, calls), "getChatMember", "72")
	kick := takeFlow(t, calls)
	assertFlowCall(t, kick, "unbanChatMember", "72")
	if kick.form.Get("only_if_banned") == "true" {
		t.Error("kick only applies to users that were already banned")
	}
	assertFlowBlacklist(t, lists, true)

	f.accept(flowChat, 102, "/unban 72")
	f.barrier()
	synctest.Wait()
	assertNoFlowValue(t, calls)
	assertFlowBlacklist(t, lists, true)
	close(releaseKick)

	banReply := assertFlowReply(t, takeFlow(t, calls), 101, "unban:72", "close")
	assertFlowCall(t, takeFlow(t, calls), "getChatMember", "41")
	unbanReply := assertFlowReply(t, takeFlow(t, calls), 102, "close")
	if banReply == unbanReply {
		t.Errorf("ban and unban have the same reply: %q", banReply)
	}
	synctest.Wait()
	assertFlowBlacklist(t, lists, false)
	assertNoFlowValue(t, calls)
	f.assertOutcomes(map[string]uint64{flowMetric("ban", "ok"): 1, flowMetric("unban", "ok"): 1})
	f.assertTicketsReturned()
}

func TestBlockedCommandLetsAnotherChatRunAndRejectsOldEpoch(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		entered := make(chan struct{})
		release := make(chan struct{})
		view := newFlowView()
		lookups := make(chan int64, 4)
		requests := make(chan sender.Request, 4)
		f := startCommandFlow(t, 2, nil, commands.Deps{
			Chats: view, Sender: flowAcceptSender(requests), Lists: &flowListStub{},
			Authz: flowMemberFunc(func(ctx context.Context, userID, chatID int64) (authz.Member, error) {
				lookups <- chatID
				if userID != flowOperator {
					if chatID == flowChat {
						close(entered)
						select {
						case <-release:
						case <-ctx.Done():
							return authz.Member{}, ctx.Err()
						}
					}
					return authz.Member{}, nil
				}
				return authz.Member{Admin: true, CanBan: true}, nil
			}),
		})
		f.accept(flowChat, 101, "/ban 72")
		takeFlow(t, entered)
		for range 2 {
			if chatID := takeFlow(t, lookups); chatID != flowChat {
				t.Errorf("lookup in chat %d, want %d", chatID, flowChat)
			}
		}
		f.accept(flowChat, 102, "/unban 72")
		f.accept(flowOtherChat, 103, "/unban 72")
		if chatID := takeFlow(t, lookups); chatID != flowOtherChat {
			t.Errorf("lookup while first chat was blocked in %d, want %d", chatID, flowOtherChat)
		}
		if r := takeFlow(t, requests); r.ChatID != flowOtherChat || r.Method != "sendMessage" {
			t.Fatalf("reply while first chat was blocked = %s in %d", r.Method, r.ChatID)
		}
		f.barrier()
		snapshot, _ := view.State(flowChat)
		snapshot.State = chats.Removed
		view.rows.Store(flowChat, snapshot)
		snapshot.State = chats.Active
		snapshot.MemberEpoch++
		view.rows.Store(flowChat, snapshot)
		close(release)
		synctest.Wait()
		assertNoFlowValue(t, requests)
		assertNoFlowValue(t, lookups)
		f.assertOutcomes(map[string]uint64{flowMetric("ban", "denied"): 1,
			flowMetric("unban", "ok"): 1, flowMetric("unban", "denied"): 1})
		f.assertTicketsReturned()
	})
}

func TestFullCommandMailboxDropsOneCommand(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		lookups := make(chan int64, flowMailboxSize+2)
		requests := make(chan sender.Request, flowMailboxSize+2)
		release := make(chan struct{})
		f := startCommandFlow(t, 1, nil, commands.Deps{
			Chats: newFlowView(), Sender: flowAcceptSender(requests), Lists: &flowListStub{},
			Authz: flowMemberFunc(func(ctx context.Context, userID, _ int64) (authz.Member, error) {
				lookups <- userID
				select {
				case <-release:
					return authz.Member{CanBan: true}, nil
				case <-ctx.Done():
					return authz.Member{}, ctx.Err()
				}
			}),
		})
		f.accept(flowChat, 100, "/unban 72")
		takeFlow(t, lookups)
		for i := range flowMailboxSize + 1 {
			f.accept(flowChat, 101+i, "/unban 72")
		}
		f.barrier()
		synctest.Wait()
		f.assertOutcomes(map[string]uint64{flowMetric("unban", "dropped"): 1})
		assertNoFlowValue(t, lookups)
		close(release)
		for range flowMailboxSize + 1 {
			if r := takeFlow(t, requests); r.Method != "sendMessage" || r.ChatID != flowChat {
				t.Errorf("unexpected reply method %q or chat %d", r.Method, r.ChatID)
			}
		}
		for range flowMailboxSize {
			if who := takeFlow(t, lookups); who != flowOperator {
				t.Errorf("looked up user %d, want %d", who, flowOperator)
			}
		}
		synctest.Wait()
		assertNoFlowValue(t, lookups)
		assertNoFlowValue(t, requests)
		f.assertOutcomes(map[string]uint64{flowMetric("unban", "ok"): flowMailboxSize + 1, flowMetric("unban", "dropped"): 1})
		f.assertTicketsReturned()
	})
}

func TestBanKickMethodAndMissingPermissionReply(t *testing.T) {
	for _, tc := range []struct {
		chatType models.ChatType
		kick     string
	}{
		{models.ChatTypeGroup, "banChatMember"},
		{models.ChatTypeSupergroup, "unbanChatMember"},
	} {
		t.Run(string(tc.chatType), func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				s, calls := newFlowTelegram(t, func(_ *http.Request, call flowBotCall) (string, error) {
					if call.method == tc.kick {
						return `{"ok":false,"error_code":400,"description":"Bad Request: not enough rights to restrict members"}`, nil
					}
					return "", nil
				})
				view := newFlowView()
				snapshot, _ := view.State(flowChat)
				snapshot.Type = tc.chatType
				view.rows.Store(flowChat, snapshot)
				f := startCommandFlow(t, 1, nil, commands.Deps{
					Chats: view, Sender: s, Authz: newFlowAuthz(t, view, s), Lists: &flowListStub{},
					UserLanguage: func(int64) string { return "zh-Hans" },
				})
				startFlowSender(t, s)
				m := &models.Message{
					ID: 101, Chat: models.Chat{ID: flowChat, Type: tc.chatType},
					From: &models.User{ID: flowOperator}, Text: "/ban 72",
					Entities: []models.MessageEntity{{Type: models.MessageEntityTypeBotCommand, Length: len("/ban")}},
				}
				f.acceptMessage(m)
				assertFlowCall(t, takeFlow(t, calls), "getChatMember", "41")
				assertFlowCall(t, takeFlow(t, calls), "getChatMember", "72")
				kick := takeFlow(t, calls)
				assertFlowCall(t, kick, tc.kick, "72")
				if kick.form.Get("revoke_messages") == "true" || kick.form.Get("only_if_banned") == "true" {
					t.Errorf("kick had unexpected flags: %v", kick.form)
				}
				reply := takeFlow(t, calls)
				assertFlowCall(t, reply, "sendMessage", "")
				if text := reply.form.Get("text"); !strings.Contains(text, "缺少封禁权限") {
					t.Errorf("reply lacks missing permission explanation: %q", text)
				}
				synctest.Wait()
				assertNoFlowValue(t, calls)
				f.assertOutcomes(map[string]uint64{flowMetric("ban", "not_removed"): 1})
			})
		})
	}
}

func TestBanReportsUnconfirmedRemovalAfterLostResponse(t *testing.T) {
	for _, tc := range []struct {
		command string
		want    string
	}{
		{"ban", `Added <a href="tg://user?id=72">72</a> to the blacklist, but could not confirm they were removed from the group. Please check the member list.`},
		{"ban_button", `已把 <a href="tg://user?id=72">72</a> 加入黑名单，但没能确认是否移出群，请到成员列表核对。`},
	} {
		t.Run(tc.command, func(t *testing.T) {
			dir := storetest.TempDir(t)
			synctest.Test(t, func(t *testing.T) {
				db, lists := newFlowDatabase(t, dir)
				s, calls := newFlowSender(t, func(context.Context) error { return io.ErrUnexpectedEOF })
				view := newFlowView()
				f := startCommandFlow(t, 1, db, commands.Deps{
					Chats: view, Sender: s, Authz: newFlowAuthz(t, view, s), Lists: lists,
				})
				startFlowSender(t, s)
				if tc.command == "ban_button" {
					f.acceptButton(200, flowOperator, "confirm", "ban:72")
				} else {
					f.accept(flowChat, 101, "/ban 72")
				}
				assertFlowCall(t, takeFlow(t, calls), "getChatMember", "41")
				if tc.command == "ban_button" {
					assertButtonFlowAnswer(t, takeFlow(t, calls), "confirm", false)
				}
				assertFlowCall(t, takeFlow(t, calls), "getChatMember", "72")
				assertFlowCall(t, takeFlow(t, calls), "unbanChatMember", "72")
				reply := takeFlow(t, calls)
				if tc.command == "ban_button" {
					assertButtonFlowEdit(t, reply, 200, tc.want, "unban:72", "close")
				} else if got := assertFlowReply(t, reply, 101, "unban:72", "close"); got != tc.want {
					t.Errorf("reply = %q, want %q", got, tc.want)
				}
				synctest.Wait()
				assertFlowBlacklist(t, lists, true)
				assertNoFlowValue(t, calls)
				f.assertOutcomes(map[string]uint64{flowMetric(tc.command, "not_removed"): 1})
			})
		})
	}
}

func TestFailedCommandCallsKeepTokenOutOfLogs(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		var senderLogs, commandLogs bytes.Buffer
		s, calls := newFlowTelegram(t, func(_ *http.Request, call flowBotCall) (string, error) {
			if call.method == "unbanChatMember" || call.method == "sendMessage" {
				return "", errors.New("connection reset while calling bot1:fixture")
			}
			return "", nil
		}, func(d *sender.Deps) { d.Log = slog.New(slog.NewTextHandler(&senderLogs, nil)) })
		view := newFlowView()
		f := startCommandFlow(t, 1, nil, commands.Deps{
			Chats: view, Sender: s, Authz: newFlowAuthz(t, view, s), Lists: &flowListStub{},
			Log: slog.New(slog.NewTextHandler(&commandLogs, nil)),
		})
		startFlowSender(t, s)
		f.accept(flowChat, 101, "/ban 72")
		assertFlowCall(t, takeFlow(t, calls), "getChatMember", "41")
		assertFlowCall(t, takeFlow(t, calls), "getChatMember", "72")
		assertFlowCall(t, takeFlow(t, calls), "unbanChatMember", "72")
		assertFlowCall(t, takeFlow(t, calls), "sendMessage", "")
		f.barrier()
		synctest.Wait()
		if !strings.Contains(senderLogs.String(), "unbanChatMember") || !strings.Contains(senderLogs.String(), "sendMessage") {
			t.Fatalf("sender logs = %q, want both failed calls logged", senderLogs.String())
		}
		for name, logs := range map[string]string{"sender": senderLogs.String(), "commands": commandLogs.String()} {
			if strings.Contains(logs, "1:fixture") {
				t.Errorf("%s logs contain the bot token: %q", name, logs)
			}
		}
	})
}

func TestCommandPanicReturnsTicketAndReleasesQueuedWork(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		const panicText = "private command data from panic"
		var logs bytes.Buffer
		entered := make(chan struct{})
		release := make(chan struct{})
		requests := make(chan sender.Request, 4)
		f := startCommandFlow(t, 1, nil, commands.Deps{
			Chats: newFlowView(), Sender: flowAcceptSender(requests), Lists: &flowListStub{},
			Log: slog.New(slog.NewTextHandler(&logs, nil)),
			Authz: flowMemberFunc(func(ctx context.Context, userID, _ int64) (authz.Member, error) {
				if userID == flowOperator {
					return authz.Member{Admin: true, CanBan: true}, nil
				}
				close(entered)
				select {
				case <-release:
					panic(panicText)
				case <-ctx.Done():
					return authz.Member{}, ctx.Err()
				}
			}),
		})
		f.accept(flowChat, 101, "/ban 72")
		takeFlow(t, entered)
		f.accept(flowChat, 102, "/unban 72")
		f.barrier()
		close(release)
		if r := takeFlow(t, requests); r.ChatID != flowChat || r.Method != "sendMessage" {
			t.Errorf("request after panic = %s in %d", r.Method, r.ChatID)
		}
		synctest.Wait()
		assertNoFlowValue(t, requests)
		f.assertOutcomes(map[string]uint64{flowMetric("ban", "panic"): 1, flowMetric("unban", "ok"): 1})
		f.assertTicketsReturned()
		if got := logs.String(); strings.Contains(got, panicText) || !strings.Contains(got, "level=ERROR") ||
			!strings.Contains(got, "string") || !strings.Contains(got, "runtime/debug.Stack") {
			t.Error("panic log must contain the panic type and stack at Error level with the value omitted")
		}
	})
}

func TestCommandShutdownDrainsInFlightAndQueuedWork(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		s, calls := newFlowSender(t, func(ctx context.Context) error {
			<-ctx.Done()
			return ctx.Err()
		})
		view := newFlowView()
		f := startCommandFlow(t, 1, nil, commands.Deps{
			Chats: view, Sender: s, Authz: newFlowAuthz(t, view, s), Lists: &flowListStub{},
		})
		startFlowSender(t, s)
		f.accept(flowChat, 101, "/ban 72")
		assertFlowCall(t, takeFlow(t, calls), "getChatMember", "41")
		assertFlowCall(t, takeFlow(t, calls), "getChatMember", "72")
		assertFlowCall(t, takeFlow(t, calls), "unbanChatMember", "72")
		f.accept(flowChat, 102, "/unban 72")
		f.barrier()
		synctest.Wait()
		assertNoFlowValue(t, calls)

		stopFlow(t, s.Stop)
		stopFlow(t, f.dispatcher.Stop)
		assertNoFlowValue(t, calls)
		f.assertOutcomes(map[string]uint64{flowMetric("ban", "not_removed"): 1, flowMetric("unban", "denied"): 1})
		f.assertTicketsReturned()
	})
}

func TestCommandShutdownEndsKickWaitingForRate(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		s, calls := newFlowSender(t, func(context.Context) error { return nil }, func(d *sender.Deps) {
			d.MessageRPS, d.MessageBurst = 1.0/120, 1
		})
		view := newFlowView()
		f := startCommandFlow(t, 1, nil, commands.Deps{
			Chats: view, Sender: s, Authz: newFlowAuthz(t, view, s), Lists: &flowListStub{},
		})
		startFlowSender(t, s)
		filler := sender.Call(s, sender.Request{Class: sender.Background, Method: "deleteMessage",
			Do: func(context.Context, *bot.Bot) error { return nil }})
		if filler.Outcome.Class != telegram.OK {
			t.Fatalf("filler outcome = %v", filler.Outcome)
		}
		f.accept(flowChat, 101, "/ban 72")
		assertFlowCall(t, takeFlow(t, calls), "getChatMember", "41")
		assertFlowCall(t, takeFlow(t, calls), "getChatMember", "72")
		f.accept(flowChat, 102, "/unban 72")
		f.barrier()
		// The kick is still queued for the global rate and the command is in flight.
		time.Sleep(50 * time.Second)
		synctest.Wait()
		assertNoFlowValue(t, calls)
		f.assertOutcomes(nil)

		stopping := time.Now()
		stopFlow(t, s.Stop)
		stopFlow(t, f.dispatcher.Stop)
		if elapsed := time.Since(stopping); elapsed != 0 {
			t.Errorf("shutdown waited %v for the queued kick", elapsed)
		}
		assertNoFlowValue(t, calls)
		f.assertOutcomes(map[string]uint64{flowMetric("ban", "not_removed"): 1, flowMetric("unban", "denied"): 1})
		f.assertTicketsReturned()
	})
}

func TestCommandBudgetStopsNewOperations(t *testing.T) {
	for _, duringWrite := range []bool{false, true} {
		name := "during permission check"
		if duringWrite {
			name = "during a submitted write"
		}
		t.Run(name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				started := time.Now()
				authCalls := make(chan int64, 4)
				writes := make(chan struct{}, 4)
				requests := make(chan sender.Request, 4)
				f := startCommandFlow(t, 1, nil, commands.Deps{
					Chats: newFlowView(), Sender: flowAcceptSender(requests),
					Lists: &flowListStub{onAdd: func(ctx context.Context) {
						writes <- struct{}{}
						<-ctx.Done()
					}},
					Authz: flowMemberFunc(func(ctx context.Context, userID, _ int64) (authz.Member, error) {
						authCalls <- userID
						if !duringWrite && userID == flowOperator {
							<-ctx.Done()
						}
						return authz.Member{CanBan: userID == flowOperator, Present: true}, nil
					}),
				})
				f.accept(flowChat, 101, "/ban 72")
				stopFlowWithBudget(t, f.dispatcher.Stop, 131*time.Second)
				if elapsed := time.Since(started); elapsed != 130*time.Second {
					t.Errorf("command ran for %v, want 130s", elapsed)
				}
				if actor := takeFlow(t, authCalls); actor != flowOperator {
					t.Errorf("first member lookup = %d, want %d", actor, flowOperator)
				}
				if duringWrite {
					if target := takeFlow(t, authCalls); target != flowTarget {
						t.Errorf("target member lookup = %d, want %d", target, flowTarget)
					}
					takeFlow(t, writes)
				}
				assertNoFlowValue(t, authCalls)
				assertNoFlowValue(t, writes)
				assertNoFlowValue(t, requests)
				outcome := "denied"
				if duringWrite {
					outcome = "not_removed"
				}
				f.assertOutcomes(map[string]uint64{flowMetric("ban", outcome): 1})
				f.assertTicketsReturned()
			})
		})
	}
}

func TestCommandOutboundDeadlinesRespectRemainingBudget(t *testing.T) {
	for _, elapsed := range []time.Duration{0, 29 * time.Second, 89 * time.Second, 129 * time.Second} {
		t.Run(elapsed.String(), func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				requests := make(chan sender.Request, 8)
				f := startCommandFlow(t, 1, nil, commands.Deps{
					Chats: newFlowView(), Sender: flowAcceptSender(requests), Lists: &flowListStub{},
					Authz: flowMemberFunc(func(ctx context.Context, userID, _ int64) (authz.Member, error) {
						if userID == flowOperator {
							select {
							case <-time.After(elapsed):
							case <-ctx.Done():
								return authz.Member{}, ctx.Err()
							}
						}
						return authz.Member{CanBan: userID == flowOperator, Present: true}, nil
					}),
				})
				outbound := func(start time.Time, timeout time.Duration) time.Time {
					return start.Add(min(elapsed+timeout, 130*time.Second))
				}
				first := time.Now()
				f.accept(flowChat, 101, "/ban 72")
				f.accept(flowChat, 102, "/unban 72")
				f.acceptButton(103, flowOperator, "cb", "ban:72")
				f.acceptButton(104, flowOperator, "cb2", "close")
				assertFlowRequest(t, takeFlowWithin(t, requests, 131*time.Second), "unbanChatMember", outbound(first, time.Minute))
				assertFlowRequest(t, takeFlow(t, requests), "sendMessage", outbound(first, time.Minute))
				second := first.Add(elapsed)
				assertFlowRequest(t, takeFlowWithin(t, requests, 131*time.Second), "sendMessage", outbound(second, time.Minute))
				third := second.Add(elapsed)
				assertFlowRequest(t, takeFlowWithin(t, requests, 131*time.Second), "answerCallbackQuery", outbound(third, 5*time.Second))
				assertFlowRequest(t, takeFlow(t, requests), "unbanChatMember", outbound(third, time.Minute))
				assertFlowRequest(t, takeFlow(t, requests), "editMessageText", outbound(third, time.Minute))
				fourth := third.Add(elapsed)
				assertFlowRequest(t, takeFlowWithin(t, requests, 131*time.Second), "answerCallbackQuery", outbound(fourth, 5*time.Second))
				assertFlowRequest(t, takeFlow(t, requests), "deleteMessage", outbound(fourth, time.Minute))
			})
		})
	}
}

func assertFlowRequest(t *testing.T, r sender.Request, method string, deadline time.Time) {
	t.Helper()
	if r.Method != method || r.Class != sender.Interactive || !r.NoRetry || !r.Deadline.Equal(deadline) {
		t.Errorf("request %s: class=%s no_retry=%t deadline=%v, want %s Interactive NoRetry at %v",
			r.Method, r.Class, r.NoRetry, r.Deadline, method, deadline)
	}
}

type commandFlow struct {
	shards     int
	t          *testing.T
	dispatcher *dispatch.Dispatcher
	router     *dispatch.Router
	registry   *settings.Registry
	metrics    *metrics.Set
	commands   *commands.Commands
}

func startCommandFlow(t *testing.T, tickets int, settingsStore settings.Store, deps commands.Deps) *commandFlow {
	t.Helper()
	return startShardedCommandFlow(t, 1, tickets, settingsStore, deps)
}

type flowListAdder interface {
	Add(ctx context.Context, kind peerlist.Kind, chatID, peerID int64, valid func() bool) error
}

func startShardedCommandFlow(t *testing.T, shards, tickets int, settingsStore settings.Store, deps commands.Deps) *commandFlow {
	t.Helper()
	set := metrics.NewSet()
	d, err := dispatch.New(dispatch.Deps{Shards: shards, Inbox: 16, TicketsPerShard: tickets, MailboxPerEntity: flowMailboxSize, Metrics: set,
		NewTicker: func(int, time.Duration) (<-chan time.Time, func()) { return nil, nil }})
	checkFlow(t, err)
	router := dispatch.NewRouter(d, dispatch.RouterDeps{Metrics: set})
	catalog := i18n.New(i18n.Deps{})
	if settingsStore == nil {
		settingsStore = flowUnusedStore{}
	}
	registry, err := settings.New(settings.Deps{Store: settingsStore, Catalog: catalog, Janitor: janitor.New(janitor.Deps{}),
		Erasure: erasure.New(), AuditRetention: time.Hour})
	checkFlow(t, err)
	deps.Router, deps.Dispatcher, deps.Settings, deps.Catalog, deps.Metrics = router, d, registry, catalog, set
	deps.BotID, deps.BotUsername, deps.PublicBaseURL = 99, "flow_bot", "https://flow.example/"
	if deps.UserLanguage == nil {
		deps.UserLanguage = func(int64) string { return "" }
	}
	deps.Now = time.Now
	deps.Moderation, err = moderation.New(moderation.Deps{Authz: deps.Authz, Lists: deps.Lists.(flowListAdder), Chats: deps.Chats,
		Sender: deps.Sender, DeclinePending: func(int64, int64) {}})
	checkFlow(t, err)
	c, err := commands.New(deps)
	checkFlow(t, err)
	registry.Freeze()
	checkFlow(t, d.Start(t.Context()))
	t.Cleanup(func() { stopFlow(t, d.Stop) })
	return &commandFlow{shards: shards, t: t, dispatcher: d, router: router, registry: registry, metrics: set, commands: c}
}

func (f *commandFlow) accept(chatID int64, messageID int, value string) {
	f.t.Helper()
	command, _, _ := strings.Cut(value, " ")
	f.acceptMessage(&models.Message{
		ID: messageID, Chat: models.Chat{ID: chatID, Type: models.ChatTypeSupergroup},
		From: &models.User{ID: flowOperator}, Text: value, MessageThreadID: flowThread, IsTopicMessage: true,
		Entities: []models.MessageEntity{{Type: models.MessageEntityTypeBotCommand, Length: len(command)}},
	})
}

func (f *commandFlow) acceptMessage(message *models.Message) {
	f.t.Helper()
	u := &models.Update{ID: int64(message.ID), Message: message}
	checkFlow(f.t, f.router.Accept(u, time.Now()).Wait(flowWait))
}

func (f *commandFlow) setAccess(access string) {
	f.t.Helper()
	f.setSetting("access", strconv.Quote(access))
}

func (f *commandFlow) setSetting(key, value string) {
	f.t.Helper()
	spec := f.commandSpec()
	_, err := f.registry.Patch(f.t.Context(), spec.Feature, flowChat, settings.Actor{},
		map[string]json.RawMessage{key: json.RawMessage(value)}, spec.ETag, func() bool { return true })
	checkFlow(f.t, err)
}

func (f *commandFlow) commandSpec() settings.RenderedSpec {
	f.t.Helper()
	for _, spec := range f.registry.Render(flowChat, "en").Specs {
		if spec.Feature == "commands" {
			return spec
		}
	}
	f.t.Fatal("commands settings are unavailable")
	return settings.RenderedSpec{}
}

func (f *commandFlow) barrier() {
	f.t.Helper()
	checkFlow(f.t, f.dispatcher.RunOnAll(f.t.Context(), func(_ context.Context, _ *dispatch.Shard, done func(error)) {
		done(nil)
	}))
}

func (f *commandFlow) assertTicketsReturned() {
	f.t.Helper()
	for shard := range f.shards {
		gauge := fmt.Sprintf(`yabot_dispatch_tickets_inuse{shard="%d"}`, shard)
		if remaining := f.metrics.GetOrCreateGauge(gauge, nil).Get(); remaining != 0 {
			f.t.Errorf("tickets still in use in shard %d = %g", shard, remaining)
		}
	}
	for _, op := range []string{"complete", "cancel"} {
		if late := f.metrics.GetOrCreateCounter(fmt.Sprintf(`yabot_dispatch_ticket_late_total{op=%q}`, op)).Get(); late != 0 {
			f.t.Errorf("late ticket %s calls = %d", op, late)
		}
	}
}

func flowMetric(command, outcome string) string {
	return fmt.Sprintf(`yabot_commands_total{command=%q,outcome=%q}`, command, outcome)
}

func (f *commandFlow) metricTotal() uint64 {
	var total uint64
	for _, name := range f.metrics.ListMetricNames() {
		if strings.HasPrefix(name, "yabot_commands_total{") {
			total += f.metrics.GetOrCreateCounter(name).Get()
		}
	}
	return total
}

func (f *commandFlow) assertOutcomes(expected map[string]uint64) {
	f.t.Helper()
	var total uint64
	for name, want := range expected {
		total += want
		if got := f.metrics.GetOrCreateCounter(name).Get(); got != want {
			f.t.Errorf("%s = %d, want %d", name, got, want)
		}
	}
	if got := f.metricTotal(); got != total {
		f.t.Errorf("counted commands = %d, want %d", got, total)
	}
}

type flowView struct{ rows sync.Map }

type flowStateFunc func(int64) (chats.ChatSnapshot, bool)

func (f flowStateFunc) State(id int64) (chats.ChatSnapshot, bool) { return f(id) }
func (flowStateFunc) ReportMigrated(int64, int64)                 {}

func newFlowView() *flowView {
	v := &flowView{}
	for _, id := range []int64{flowChat, flowOtherChat} {
		v.rows.Store(id, chats.ChatSnapshot{ChatID: id, Type: models.ChatTypeSupergroup,
			State: chats.Active, MemberEpoch: 1, OwnerID: flowOperator})
	}
	return v
}

func (v *flowView) State(id int64) (chats.ChatSnapshot, bool) {
	row, ok := v.rows.Load(id)
	if !ok {
		return chats.ChatSnapshot{}, false
	}
	return row.(chats.ChatSnapshot), true
}

func (*flowView) OwnedBy(int64) []chats.ChatRef { return nil }
func (*flowView) ReportOwnerStale(int64)        {}
func (*flowView) ReportMigrated(int64, int64)   {}

type flowUnusedStore struct{ settings.Store }

type flowListStub struct{ onAdd func(context.Context) }

func (*flowListStub) Operator(_, _ int64) bool { return false }

func (l *flowListStub) Add(ctx context.Context, _ peerlist.Kind, _, _ int64, valid func() bool) error {
	if !valid() {
		return &store.OpError{Err: peerlist.ErrStale}
	}
	if l.onAdd != nil {
		l.onAdd(ctx)
	}
	return nil
}

func (*flowListStub) Remove(_ context.Context, _ peerlist.Kind, _, _ int64, valid func() bool) (bool, error) {
	if !valid() {
		return false, &store.OpError{Err: peerlist.ErrStale}
	}
	return true, nil
}

type flowMemberFunc func(context.Context, int64, int64) (authz.Member, error)

func (f flowMemberFunc) Member(ctx context.Context, userID, chatID int64) (authz.Member, error) {
	return f(ctx, userID, chatID)
}

func (flowMemberFunc) Authorize(context.Context, int64, int64, string, authz.Op) (authz.Grant, error) {
	return authz.Grant{}, authz.ErrForbidden
}

type flowSendFunc func(sender.Request) error

func (f flowSendFunc) Enqueue(r sender.Request) error { return f(r) }

func flowAcceptSender(requests chan<- sender.Request) flowSendFunc {
	return func(r sender.Request) error {
		requests <- r
		r.Done(sender.Result{Outcome: telegram.Outcome{Class: telegram.OK}, Attempts: 1})
		return nil
	}
}

func newFlowAuthz(t *testing.T, view *flowView, s *sender.Sender) *authz.Authz {
	t.Helper()
	z, err := authz.New(authz.Deps{Chats: view, Reporter: view, Sender: s})
	checkFlow(t, err)
	return z
}

type flowBotCall struct {
	method string
	form   url.Values
}

type flowRoundTripper func(*http.Request) (*http.Response, error)

func (f flowRoundTripper) RoundTrip(req *http.Request) (*http.Response, error) { return f(req) }

func newFlowSender(t *testing.T, kick func(context.Context) error, tune ...func(*sender.Deps)) (*sender.Sender, <-chan flowBotCall) {
	t.Helper()
	return newFlowTelegram(t, func(req *http.Request, call flowBotCall) (string, error) {
		if call.method == "banChatMember" || call.method == "unbanChatMember" {
			return "", kick(req.Context())
		}
		return "", nil
	}, tune...)
}

func newFlowTelegram(t *testing.T, respond func(*http.Request, flowBotCall) (string, error), tune ...func(*sender.Deps)) (*sender.Sender, <-chan flowBotCall) {
	t.Helper()
	calls := make(chan flowBotCall, 16)
	transport := flowRoundTripper(func(req *http.Request) (*http.Response, error) {
		if err := errors.Join(req.ParseMultipartForm(32<<10), req.Body.Close()); err != nil {
			return nil, err
		}
		call := flowBotCall{method: path.Base(req.URL.Path), form: req.PostForm}
		calls <- call
		var body string
		if respond != nil {
			var err error
			body, err = respond(req, call)
			if err != nil {
				return nil, err
			}
		}
		if body == "" {
			var result string
			switch call.method {
			case "getChatMember":
				user := req.PostForm.Get("user_id")
				status := "member"
				if user == strconv.FormatInt(flowOperator, 10) {
					status = "creator"
				}
				result = fmt.Sprintf(`{"status":%q,"user":{"id":%s}}`, status, user)
			case "banChatMember", "unbanChatMember", "answerCallbackQuery", "deleteMessage":
				result = `true`
			case "sendMessage", "editMessageText":
				result = `{"message_id":200}`
			default:
				return nil, fmt.Errorf("unexpected Telegram method %s", call.method)
			}
			body = `{"ok":true,"result":` + result + `}`
		}
		return &http.Response{StatusCode: http.StatusOK, Body: io.NopCloser(strings.NewReader(body)), Header: make(http.Header)}, nil
	})
	b, err := bot.New("1:fixture", bot.WithSkipGetMe(), bot.WithServerURL("https://telegram.test"),
		bot.WithHTTPClient(flowWait, &http.Client{Transport: transport}))
	checkFlow(t, err)
	deps := sender.Deps{Bot: b, Workers: 2, CapInteractive: 2, CapBackground: 1,
		MessageRPS: 25, MessageBurst: 8, MessageWorkers: 2, ClassWeights: [4]int{8, 4, 2, 1}, ChatQueue: 8}
	for _, f := range tune {
		f(&deps)
	}
	s, err := sender.New(deps)
	checkFlow(t, err)
	return s, calls
}

func startFlowSender(t *testing.T, s *sender.Sender) {
	t.Helper()
	checkFlow(t, s.Start(t.Context()))
	t.Cleanup(func() { stopFlow(t, s.Stop) })
}

func assertFlowCall(t *testing.T, call flowBotCall, method, userID string) {
	t.Helper()
	if call.method != method || call.form.Get("user_id") != userID || call.form.Get("chat_id") != strconv.FormatInt(flowChat, 10) {
		t.Fatalf("Telegram call = %s %v, want %s for user %s in %d", call.method, call.form, method, userID, flowChat)
	}
}

func assertFlowReply(t *testing.T, call flowBotCall, messageID int, buttons ...string) string {
	t.Helper()
	return assertFlowReplyInThread(t, call, messageID, strconv.Itoa(flowThread), buttons...)
}

func assertFlowReplyInThread(t *testing.T, call flowBotCall, messageID int, thread string, buttons ...string) string {
	t.Helper()
	assertFlowCall(t, call, "sendMessage", "")
	var reply models.ReplyParameters
	checkFlow(t, json.Unmarshal([]byte(call.form.Get("reply_parameters")), &reply))
	if reply.MessageID != messageID || !reply.AllowSendingWithoutReply || call.form.Get("message_thread_id") != thread ||
		call.form.Get("disable_notification") != "true" || call.form.Get("parse_mode") != string(models.ParseModeHTML) {
		t.Errorf("reply did not use the original message and topic with silent HTML: %v", call.form)
	}
	var markup models.InlineKeyboardMarkup
	checkFlow(t, json.Unmarshal([]byte(call.form.Get("reply_markup")), &markup))
	var data []string
	for _, row := range markup.InlineKeyboard {
		for _, button := range row {
			data = append(data, button.CallbackData)
		}
	}
	if !slices.Equal(data, buttons) {
		t.Errorf("reply buttons = %v, want %v", data, buttons)
	}
	text := call.form.Get("text")
	if !strings.Contains(text, `<a href="tg://user?id=72">72</a>`) {
		t.Errorf("reply lacks the target link: %q", text)
	}
	return text
}

func assertFlowBlacklist(t *testing.T, lists *peerlist.Lists, want bool) {
	t.Helper()
	if got := lists.Blacklisted(flowChat, flowTarget); got != want {
		t.Errorf("in-memory blacklist membership = %v, want %v", got, want)
	}
	entries, _, _, err := lists.Page(t.Context(), peerlist.Blacklist, flowChat, 0)
	checkFlow(t, err)
	if want && (len(entries) != 1 || entries[0].PeerID != flowTarget) || !want && len(entries) != 0 {
		t.Errorf("SQLite blacklist = %v, want target %d present=%v", entries, flowTarget, want)
	}
}

func stopFlow(t *testing.T, stop func(context.Context) error) {
	t.Helper()
	stopFlowWithBudget(t, stop, flowWait)
}

func stopFlowWithBudget(t *testing.T, stop func(context.Context) error, budget time.Duration) {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), budget)
	defer cancel()
	checkFlow(t, stop(ctx))
}

func checkFlow(t *testing.T, err error) {
	t.Helper()
	if err != nil {
		t.Fatal(err)
	}
}

func takeFlow[T any](t *testing.T, ch <-chan T) T {
	t.Helper()
	return takeFlowWithin(t, ch, flowWait)
}

func takeFlowWithin[T any](t *testing.T, ch <-chan T, budget time.Duration) T {
	t.Helper()
	select {
	case value := <-ch:
		return value
	case <-time.After(budget):
		t.Fatalf("timed out waiting for %T", *new(T))
		return *new(T)
	}
}

func assertNoFlowValue[T any](t *testing.T, ch <-chan T) {
	t.Helper()
	select {
	case value := <-ch:
		t.Errorf("unexpected event: %+v", value)
	default:
	}
}

func newFlowDatabase(t *testing.T, dir string) (*store.Store, *peerlist.Lists) {
	t.Helper()
	db, err := store.Open(t.Context(), store.Deps{
		Dir: dir, CacheKiB: 8000, WriteQueue: 8, CheckpointInterval: time.Hour,
		BackupKeep: 1, Metrics: metrics.NewSet(), Health: obs.NewHealth(),
		Fatal: func(component string, err error) { t.Errorf("%s failed: %v", component, err) },
	})
	checkFlow(t, err)
	t.Cleanup(func() { stopFlow(t, db.Stop) })
	checkFlow(t, db.Migrate(t.Context(), peerlist.Migrations(), settings.Migrations()))
	checkFlow(t, db.Start(t.Context()))
	lists, err := peerlist.New(peerlist.Deps{Store: db})
	checkFlow(t, err)
	checkFlow(t, lists.Start(t.Context()))
	return db, lists
}

func TestPrivateStartLeavesAdmissionForJoinRequests(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		requests := make(chan sender.Request, 4)
		f := startCommandFlow(t, 4, nil, commands.Deps{
			Chats: newFlowView(), Lists: &flowListStub{}, Authz: flowMemberFunc(nil),
			Sender: flowSendFunc(func(r sender.Request) error {
				requests <- r
				return nil
			}),
		})
		for id := 1; id <= 4; id++ {
			f.acceptMessage(&models.Message{
				ID: id, Chat: models.Chat{ID: int64(id), Type: models.ChatTypePrivate},
				From: &models.User{ID: int64(id)}, Text: "/start",
				Entities: []models.MessageEntity{{Type: models.MessageEntityTypeBotCommand, Length: len("/start")}},
			})
		}
		f.barrier()
		synctest.Wait()
		f.assertOutcomes(map[string]uint64{flowMetric("start", "dropped"): 1})
		checkFlow(t, f.dispatcher.RunOnAll(t.Context(), func(_ context.Context, sh *dispatch.Shard, done func(error)) {
			if ticket, ok := sh.Admit(); ok {
				ticket.Cancel()
			} else {
				t.Error("no ticket left for a join request")
			}
			done(nil)
		}))
		if len(requests) != 3 {
			t.Errorf("started %d commands, want 3", len(requests))
		}
		close(requests)
		for r := range requests {
			r.Done(sender.Result{Outcome: telegram.Outcome{Class: telegram.OK}, Attempts: 1})
		}
		synctest.Wait()
		f.assertTicketsReturned()
	})
}
