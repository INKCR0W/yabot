package guard

import (
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/INKCR0W/yabot/internal/platform/dispatch"
	"github.com/INKCR0W/yabot/internal/tenant/chats"
	"github.com/INKCR0W/yabot/internal/tenant/notify"
	"github.com/go-telegram/bot/models"
)

type noticeTestView struct {
	chats.View
	chat chats.ChatSnapshot
}

func (v noticeTestView) State(chatID int64) (chats.ChatSnapshot, bool) {
	if v.chat.ChatID != chatID || v.chat.State == chats.NoRecord {
		return chats.ChatSnapshot{}, false
	}
	return v.chat, true
}

func TestGuardNoticesUseCurrentChatStateAndLanguage(t *testing.T) {
	const chatID = -100122
	for _, tc := range []struct {
		name     string
		state    chats.ChatState
		chatType models.ChatType
		owner    int64
		language string
		disabled bool
		copy     []string
	}{
		{"active_group_defaults_to_english", chats.Active, models.ChatTypeSupergroup, 41, "", false, []string{
			"Review the chat settings", "Please check the pending join requests", "verifying new requests as usual",
			"Over 11 min: 21 applications, 4 approved, 2 declined, 3 sent for manual review",
		}},
		{"active_channel_uses_chat_language", chats.Active, models.ChatTypeChannel, 41, "zh-CN", false, []string{
			"请在群设置中查看并完成指派", "请查看入群申请列表", "照常验证新申请",
			"统计 11 分钟：申请 21 条，通过 4 条，拒绝 2 条，转人工 3 条",
		}},
		{"active_group_unknown_owner", chats.Active, models.ChatTypeSupergroup, 0, "", false, nil},
		{"active_channel_unknown_owner", chats.Active, models.ChatTypeChannel, 0, "", false, nil},
		{"missing", chats.NoRecord, models.ChatTypeSupergroup, 41, "", false, nil},
		{"onboarding", chats.Onboarding, models.ChatTypeSupergroup, 41, "", false, nil},
		{"degraded", chats.Degraded, models.ChatTypeSupergroup, 41, "", false, nil},
		{"removed", chats.Removed, models.ChatTypeSupergroup, 41, "", false, nil},
		{"disabled", chats.Active, models.ChatTypeSupergroup, 41, "", true, nil},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var sent []notify.Notice
			r := newRuntime(t, func(d *Deps, _ *dispatch.Deps) {
				d.Chats = noticeTestView{d.Chats, chats.ChatSnapshot{
					ChatID: chatID, State: tc.state, Type: tc.chatType, OwnerID: tc.owner, Title: "<ops> & team",
				}}
				d.Notifier = noticeSink(func(n notify.Notice) { sent = append(sent, n) })
				d.Language = func(id int64) string {
					if id != chatID {
						t.Errorf("language requested for chat %d, want %d", id, chatID)
					}
					return tc.language
				}
			})
			if tc.disabled {
				patchRuntimeSettings(t, r, chatID, "enabled", "false")
			}
			kinds := []string{"guard_unassigned", "guard_missed", "raid_started", "raid_summary"}
			for _, kind := range kinds[:len(kinds)-1] {
				r.g.sendNotice(chatID, kind, nil)
			}
			now := r.clock.Now()
			r.g.sendRaidSummary(&raidRecord{
				chatID: chatID, startedAt: now, lastExceededAt: now.Add(30 * time.Second),
				applications: 21, approved: 4, declined: 2, queued: 3,
			})
			if tc.state != chats.Active || tc.disabled {
				if len(sent) != 0 {
					t.Fatalf("sent notices for an ineligible chat: %+v", sent)
				}
				return
			}
			if len(sent) != len(kinds) {
				t.Fatalf("sent %d notices, want %d", len(sent), len(kinds))
			}
			cooldowns := []time.Duration{24 * time.Hour, time.Hour, 0, 0}
			for i, n := range sent {
				if n.ChatID != chatID || n.OwnerID != tc.owner || n.Channel != (tc.chatType == models.ChatTypeChannel) ||
					n.Kind != kinds[i] || n.Cooldown != cooldowns[i] || len(n.Buttons) != 0 {
					t.Errorf("unexpected %s notice: %+v", kinds[i], n)
				}
				if !strings.Contains(n.Text, "<b>&lt;ops&gt; &amp; team</b>") {
					t.Errorf("notice text does not contain the escaped title: %q", n.Text)
				}
				if tc.copy != nil && !strings.Contains(n.Text, tc.copy[i]) {
					t.Errorf("notice text = %q, want %q", n.Text, tc.copy[i])
				}
			}
		})
	}
}

func TestGuardRaidStartedNoticeDescribesCurrentPolicy(t *testing.T) {
	const chatID = -100122
	for _, language := range []string{"en", "zh-Hans"} {
		t.Run(language, func(t *testing.T) {
			var sent []notify.Notice
			r := newRuntime(t, func(d *Deps, _ *dispatch.Deps) {
				d.Notifier = noticeSink(func(n notify.Notice) { sent = append(sent, n) })
				d.Language = func(int64) string { return language }
			})
			for _, tc := range []struct{ policy, english, chinese string }{
				{"challenge", "verifying new requests as usual", "照常验证新申请"},
				{"queue", "sending new requests to administrators for review", "将新申请交由管理员审核"},
				{"decline", "declining new requests", "拒绝新申请"},
				{"ignore", "leaving new requests pending for administrators", "不处理新申请，请管理员审核"},
			} {
				t.Run(tc.policy, func(t *testing.T) {
					patchRuntimeSettings(t, r, chatID, "raid_policy", strconv.Quote(tc.policy))
					sent = nil
					r.g.sendNotice(chatID, noticeRaidStarted, nil)
					want := tc.english
					if language == "zh-Hans" {
						want = tc.chinese
					}
					if len(sent) != 1 || !strings.Contains(sent[0].Text, want) {
						t.Fatalf("sent notices = %+v, want one describing %q", sent, want)
					}
				})
			}
		})
	}
}
