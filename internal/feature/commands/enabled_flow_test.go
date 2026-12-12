package commands_test

import (
	"database/sql"
	"encoding/json"
	"net/http"
	"slices"
	"strconv"
	"testing"
	"testing/synctest"

	"github.com/go-telegram/bot/models"

	"github.com/INKCR0W/yabot/internal/feature/commands"
	"github.com/INKCR0W/yabot/internal/platform/i18n"
	"github.com/INKCR0W/yabot/internal/platform/store/storetest"
)

const flowCreator = `{"ok":true,"result":{"status":"creator","user":{"id":41}}}`

func TestDisabledCommandsIgnoreGroupButKeepPrivateStart(t *testing.T) {
	dir := storetest.TempDir(t)
	synctest.Test(t, func(t *testing.T) {
		db, lists := newFlowDatabase(t, dir)
		view := newFlowView()
		s, calls := newFlowTelegram(t, func(_ *http.Request, call flowBotCall) (string, error) {
			if call.method == "getChatMember" && call.form.Get("user_id") == "41" {
				return flowCreator, nil
			}
			return "", nil
		})
		f := startCommandFlow(t, 1, db, commands.Deps{
			Chats: view, Sender: s, Authz: newFlowAuthz(t, view, s), Lists: lists,
		})
		f.setSetting("enabled", "false")
		startFlowSender(t, s)

		group := models.Chat{ID: flowChat, Type: models.ChatTypeSupergroup}
		f.accept(flowChat, 101, "/ban 72")
		f.acceptMessage(&models.Message{
			ID: 102, Chat: group, SenderChat: &group, From: &models.User{ID: 1087968824},
			Text: "/ban 72", Entities: []models.MessageEntity{{Type: models.MessageEntityTypeBotCommand, Length: len("/ban")}},
		})
		f.acceptButton(200, flowOperator, "confirm", "ban:72")
		f.acceptButton(201, flowOperator, "close", "close")
		f.acceptMessage(&models.Message{
			ID: 103, Chat: models.Chat{ID: flowOperator, Type: models.ChatTypePrivate}, From: &models.User{ID: flowOperator},
			Text: "/start", Entities: []models.MessageEntity{{Type: models.MessageEntityTypeBotCommand, Length: len("/start")}},
		})
		if call := takeFlow(t, calls); call.method != "sendMessage" || call.form.Get("chat_id") != strconv.FormatInt(flowOperator, 10) {
			t.Fatalf("Telegram call = %s %v, want the private welcome", call.method, call.form)
		}
		f.barrier()
		synctest.Wait()
		assertNoFlowValue(t, calls)
		assertFlowBlacklist(t, lists, false)
		f.assertOutcomes(map[string]uint64{flowMetric("start", "ok"): 1})

		f.setSetting("enabled", "true")
		f.accept(flowChat, 104, "/unban 72")
		assertFlowCall(t, takeFlow(t, calls), "getChatMember", "41")
		assertFlowReply(t, takeFlow(t, calls), 104, "close")
		synctest.Wait()
		assertNoFlowValue(t, calls)
		f.assertOutcomes(map[string]uint64{flowMetric("start", "ok"): 1, flowMetric("unban", "not_listed"): 1})
		f.assertTicketsReturned()
	})
}

func TestDisablingCommandsBeforeTheWriteStopsTheBan(t *testing.T) {
	dir := storetest.TempDir(t)
	synctest.Test(t, func(t *testing.T) {
		db, lists := newFlowDatabase(t, dir)
		view := newFlowView()
		release := make(chan struct{})
		s, calls := newFlowTelegram(t, func(_ *http.Request, call flowBotCall) (string, error) {
			if call.method == "getChatMember" && call.form.Get("user_id") == "41" {
				<-release
				return flowCreator, nil
			}
			return "", nil
		})
		f := startCommandFlow(t, 1, db, commands.Deps{
			Chats: view, Sender: s, Authz: newFlowAuthz(t, view, s), Lists: lists,
		})
		startFlowSender(t, s)

		f.accept(flowChat, 101, "/ban 72")
		assertFlowCall(t, takeFlow(t, calls), "getChatMember", "41")
		f.setSetting("enabled", "false")
		close(release)
		assertFlowCall(t, takeFlow(t, calls), "getChatMember", "72")
		synctest.Wait()
		assertNoFlowValue(t, calls)
		assertFlowBlacklist(t, lists, false)
		f.assertOutcomes(map[string]uint64{flowMetric("ban", "denied"): 1})
		f.assertTicketsReturned()
	})
}

func TestDisablingCommandsSkipsQueuedButtonsAndAnonymousCommands(t *testing.T) {
	dir := storetest.TempDir(t)
	synctest.Test(t, func(t *testing.T) {
		db, lists := newFlowDatabase(t, dir)
		view := newFlowView()
		release := make(chan struct{})
		s, calls := newFlowTelegram(t, func(_ *http.Request, call flowBotCall) (string, error) {
			if call.method == "getChatMember" && call.form.Get("user_id") == "41" {
				<-release
				return flowCreator, nil
			}
			return "", nil
		})
		f := startCommandFlow(t, 1, db, commands.Deps{
			Chats: view, Sender: s, Authz: newFlowAuthz(t, view, s), Lists: lists,
		})
		startFlowSender(t, s)

		f.accept(flowChat, 101, "/ban 72")
		assertFlowCall(t, takeFlow(t, calls), "getChatMember", "41")
		group := models.Chat{ID: flowChat, Type: models.ChatTypeSupergroup}
		f.acceptMessage(&models.Message{
			ID: 102, Chat: group, SenderChat: &group, From: &models.User{ID: 1087968824},
			Text: "/ban 72", Entities: []models.MessageEntity{{Type: models.MessageEntityTypeBotCommand, Length: len("/ban")}},
		})
		f.acceptButton(201, flowOperator, "close", "close")
		f.barrier()
		f.setSetting("enabled", "false")
		close(release)
		assertFlowCall(t, takeFlow(t, calls), "getChatMember", "72")
		f.barrier()
		synctest.Wait()
		assertNoFlowValue(t, calls)
		assertFlowBlacklist(t, lists, false)
		f.assertOutcomes(map[string]uint64{flowMetric("ban", "denied"): 1})
		f.assertTicketsReturned()
	})
}

func TestButtonPressedWhileOffStaysIgnoredAfterSwitchingOn(t *testing.T) {
	dir := storetest.TempDir(t)
	synctest.Test(t, func(t *testing.T) {
		db, lists := newFlowDatabase(t, dir)
		view := newFlowView()
		release := make(chan struct{})
		s, calls := newFlowTelegram(t, func(_ *http.Request, call flowBotCall) (string, error) {
			if call.method == "getChatMember" && call.form.Get("user_id") == "41" {
				<-release
				return flowCreator, nil
			}
			return "", nil
		})
		f := startCommandFlow(t, 1, db, commands.Deps{
			Chats: view, Sender: s, Authz: newFlowAuthz(t, view, s), Lists: lists,
		})
		startFlowSender(t, s)

		f.accept(flowChat, 101, "/ban 72")
		assertFlowCall(t, takeFlow(t, calls), "getChatMember", "41")
		f.setSetting("enabled", "false")
		f.acceptButton(201, flowOperator, "close", "close")
		f.barrier()
		f.setSetting("enabled", "true")
		close(release)
		f.barrier()
		synctest.Wait()
		for {
			select {
			case call := <-calls:
				if call.method == "answerCallbackQuery" || call.method == "deleteMessage" {
					t.Errorf("button pressed while off ran: %s", call.method)
				}
				continue
			default:
			}
			break
		}
		f.assertTicketsReturned()
	})
}

func TestCommandsEnabledByDefaultForStoredSettingsWithoutTheKey(t *testing.T) {
	dir := storetest.TempDir(t)
	synctest.Test(t, func(t *testing.T) {
		db, lists := newFlowDatabase(t, dir)
		view := newFlowView()
		s, _ := newFlowSender(t, nil)
		f := startCommandFlow(t, 1, db, commands.Deps{
			Chats: view, Sender: s, Authz: newFlowAuthz(t, view, s), Lists: lists,
		})
		spec := f.commandSpec()
		for _, field := range spec.Fields {
			if field.Key == "enabled" && string(field.Default) != "true" {
				t.Errorf("enabled default = %s, want true", field.Default)
			}
		}
		if got := string(spec.Values["enabled"]); got != "true" {
			t.Errorf("enabled for a chat without settings = %s, want true", got)
		}

		checkFlow(t, db.WriteWait(t.Context(), func(tx *sql.Tx) error {
			_, err := tx.Exec(`INSERT INTO chat_settings (chat_id, feature, version, rev, data, etag, updated_at)
				VALUES (?, 'commands', 1, 1, '{"access":"owner"}', '"legacy"', 0)`, flowChat)
			return err
		}))
		checkFlow(t, f.registry.Preload(t.Context()))
		values := f.commandSpec().Values
		var access string
		checkFlow(t, json.Unmarshal(values["access"], &access))
		if got := string(values["enabled"]); got != "true" || access != "owner" {
			t.Errorf("stored settings without enabled = %s, access %q; want true, owner", got, access)
		}
	})
}

func TestSummaryShowsAccessOrOff(t *testing.T) {
	dir := storetest.TempDir(t)
	synctest.Test(t, func(t *testing.T) {
		db, lists := newFlowDatabase(t, dir)
		view := newFlowView()
		s, _ := newFlowSender(t, nil)
		f := startCommandFlow(t, 1, db, commands.Deps{
			Chats: view, Sender: s, Authz: newFlowAuthz(t, view, s), Lists: lists,
		})
		assertSummary := func(lang, title, line string) {
			t.Helper()
			summary, ok := f.commands.Summary(t.Context(), flowChat, lang)
			if !ok || summary.Feature != "commands" || summary.Title != title || !slices.Equal(summary.Lines, []string{line}) {
				t.Fatalf("Summary(%q) = (%+v, %t), want commands, %q, %q", lang, summary, ok, title, line)
			}
		}
		assertSummary(i18n.En, "Moderation commands", "Group owner and admins with permission to ban")
		assertSummary(i18n.ZhHans, "群管理命令", "群主和有封禁权限的管理员")
		f.setAccess("owner")
		assertSummary(i18n.En, "Moderation commands", "Group owner only")
		assertSummary(i18n.ZhHans, "群管理命令", "仅群主")
		f.setSetting("enabled", "false")
		assertSummary(i18n.En, "Moderation commands", "Off")
		assertSummary(i18n.ZhHans, "群管理命令", "已关闭")
	})
}
