package guard

import (
	"bytes"
	"encoding/json"
	"log/slog"
	"reflect"
	"strconv"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/INKCR0W/yabot/internal/platform/dispatch"
	"github.com/INKCR0W/yabot/internal/platform/sender"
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

func TestGuardNoticesUseCurrentChatStateAndOwnerLanguage(t *testing.T) {
	const chatID = -100122
	for _, tc := range []struct {
		name     string
		state    chats.ChatState
		chatType models.ChatType
		owner    int64
		language string
		disabled bool
		assigned bool
		copy     []string
	}{
		{"active_group_defaults_to_english", chats.Active, models.ChatTypeSupergroup, 41, "", false, false, []string{
			"Review the chat settings", "could not verify the applicants in a private chat either",
			"See which ones they are", "verifying new requests as usual",
			"Over 11 min: 21 applications, 4 approved, 2 declined, 3 sent for manual review",
		}},
		{"active_group_uses_owner_language", chats.Active, models.ChatTypeSupergroup, 41, "zh-CN", false, false, []string{
			"请在群设置中查看并完成指派", "私信申请人也没有成功", "请查看是哪些申请", "照常验证新申请",
			"统计 11 分钟：申请 21 条，通过 4 条，拒绝 2 条，转人工 3 条",
		}},
		{"assigned_group_keeps_each_kind", chats.Active, models.ChatTypeSupergroup, 41, "", false, true, []string{
			"Review the chat settings", "could not verify the applicants in a private chat either",
			"See which ones they are", "verifying new requests as usual",
			"Over 11 min: 21 applications, 4 approved, 2 declined, 3 sent for manual review",
		}},
		{"active_group_unknown_owner", chats.Active, models.ChatTypeSupergroup, 0, "", false, false, nil},
		{"channel", chats.Active, models.ChatTypeChannel, 41, "", false, false, nil},
		{"missing", chats.NoRecord, models.ChatTypeSupergroup, 41, "", false, false, nil},
		{"onboarding", chats.Onboarding, models.ChatTypeSupergroup, 41, "", false, false, nil},
		{"degraded", chats.Degraded, models.ChatTypeSupergroup, 41, "", false, false, nil},
		{"removed", chats.Removed, models.ChatTypeSupergroup, 41, "", false, false, nil},
		{"disabled", chats.Active, models.ChatTypeSupergroup, 41, "", true, false, nil},
		{"assigned_but_disabled", chats.Active, models.ChatTypeSupergroup, 41, "", true, true, nil},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var sent []notify.Notice
			r := newRuntime(t, func(d *Deps, _ *dispatch.Deps) {
				d.Chats = noticeTestView{d.Chats, chats.ChatSnapshot{
					ChatID: chatID, State: tc.state, Type: tc.chatType, OwnerID: tc.owner, Title: "<ops> & team",
					GuardAssigned: tc.assigned,
				}}
				d.Notifier = noticeSink(func(n notify.Notice) { sent = append(sent, n) })
				d.UserLanguage = func(id int64) string {
					if id != tc.owner {
						t.Errorf("language requested for user %d, want owner %d", id, tc.owner)
					}
					return tc.language
				}
			})
			if tc.disabled {
				patchRuntimeSettings(t, r, chatID, "enabled", "false")
			}
			kinds := []string{"guard_unassigned", "guard_bypassed", "guard_missed", "raid_started", "raid_summary"}
			for _, kind := range kinds[:len(kinds)-1] {
				r.g.sendNotice(chatID, kind, nil)
			}
			now := r.clock.Now()
			r.g.sendRaidSummary(&raidRecord{
				chatID: chatID, startedAt: now, lastExceededAt: now.Add(30 * time.Second),
				applications: 21, approved: 4, declined: 2, queued: 3,
			})
			if tc.state != chats.Active || tc.chatType == models.ChatTypeChannel || tc.disabled {
				if len(sent) != 0 {
					t.Fatalf("sent notices for an ineligible chat: %+v", sent)
				}
				return
			}
			cooldowns := []time.Duration{24 * time.Hour, 24 * time.Hour, time.Hour, 0, 0}
			if len(sent) != len(kinds) {
				t.Fatalf("sent %d notices, want %d", len(sent), len(kinds))
			}
			for i, n := range sent {
				if n.ChatID != chatID || n.OwnerID != tc.owner ||
					n.Kind != kinds[i] || n.Cooldown != cooldowns[i] {
					t.Errorf("unexpected %s notice: %+v", kinds[i], n)
				}
				var link string
				if len(n.Buttons) == 1 && len(n.Buttons[0]) == 1 && n.Buttons[0][0].Text != "" {
					link = n.Buttons[0][0].URL
				}
				wantLink := ""
				if kinds[i] == "guard_missed" || kinds[i] == "guard_bypassed" {
					wantLink = "https://t.me/guard_example_bot?startapp=m-100122"
				}
				if link != wantLink || (wantLink == "") != (len(n.Buttons) == 0) {
					t.Errorf("%s notice buttons = %+v, want a link to %q", kinds[i], n.Buttons, wantLink)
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
				d.UserLanguage = func(int64) string { return language }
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

type assignableView struct {
	chats.View
	assigned atomic.Bool
}

func (v *assignableView) State(chatID int64) (chats.ChatSnapshot, bool) {
	return chats.ChatSnapshot{ChatID: chatID, State: chats.Active, Title: "team", GuardAssigned: v.assigned.Load()}, true
}

type countingSender struct{ sent atomic.Int64 }

func (s *countingSender) Enqueue(r sender.Request) error {
	s.sent.Add(1)
	r.Done(sender.Result{})
	return nil
}

func TestUnqueriedApplicationNotifiesOnlyUnassignedChats(t *testing.T) {
	const chatID = -100122
	type delivery struct {
		kind     string
		enqueued bool
	}
	var got []delivery
	view := &assignableView{}
	out := &countingSender{}
	r := newRuntime(t, func(d *Deps, _ *dispatch.Deps) {
		d.Chats = view
		d.UserLanguage = func(int64) string { return "zh-Hans" }
	})
	notifier, err := notify.New(notify.Deps{Sender: out, Now: r.clock.Now})
	if err != nil {
		t.Fatal(err)
	}
	var texts []string
	r.g.deps.Notifier = noticeSink(func(n notify.Notice) {
		if n.Cooldown != 24*time.Hour {
			t.Errorf("%s cooldown = %s, want 24h", n.Kind, n.Cooldown)
		}
		before := out.sent.Load()
		notifier.Send(n)
		got = append(got, delivery{n.Kind, out.sent.Load() > before})
		texts = append(texts, n.Text)
	})
	updateID := int64(0)
	apply := func(user int64) {
		t.Helper()
		updateID++
		assertApplicationsAck(t, r.accept(chatID, user, updateID, ""))
	}
	apply(21)
	apply(21)
	r.clock.Advance(24 * time.Hour)
	apply(21)
	want := []delivery{{"guard_unassigned", true}, {"guard_unassigned", false}, {"guard_unassigned", true}}
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("notices = %+v, want %+v", got, want)
	}
	if !strings.Contains(texts[0], "尚未被设为本群的入群审核机器人") {
		t.Fatalf("notice texts = %q", texts)
	}
	assertFlowEmpty(t, r.writes)

	// An assigned chat verifies the applicant privately instead of notifying the owner.
	view.assigned.Store(true)
	updateID++
	receipt := r.accept(chatID, 22, updateID, "")
	created := r.write()
	created.done(nil)
	assertApplicationsAck(t, receipt)
	request := r.send()
	request.Done(runtimeShutdownResult())
	if request.Method != sendMessageMethod {
		t.Fatalf("assigned chat sent %s, want a private message", request.Method)
	}
	if len(got) != len(want) {
		t.Fatalf("assigned chat notified the owner: %+v", got[len(want):])
	}
}

func TestBypassedNoticeCopy(t *testing.T) {
	for _, tc := range []struct{ language, want string }{
		{"en", "could not verify the applicants in a private chat either"},
		{"zh-Hans", "私信申请人也没有成功，已留给管理员审批"},
	} {
		t.Run(tc.language, func(t *testing.T) {
			var sent []notify.Notice
			view := &assignableView{}
			view.assigned.Store(true)
			r := newRuntime(t, func(d *Deps, _ *dispatch.Deps) {
				d.Chats = view
				d.Notifier = noticeSink(func(n notify.Notice) { sent = append(sent, n) })
				d.UserLanguage = func(int64) string { return tc.language }
			})
			r.g.sendNotice(-100122, noticeBypassed, nil)
			if len(sent) != 1 || sent[0].Kind != "guard_bypassed" || !strings.Contains(sent[0].Text, "<b>team</b>") ||
				!strings.Contains(sent[0].Text, tc.want) {
				t.Fatalf("sent = %+v, want a bypassed notice containing %q", sent, tc.want)
			}
		})
	}
}

func TestUnqueriedApplicationLogsInviteLinkFlagsOnly(t *testing.T) {
	const chatID = -100122
	const link = "https://t.me/+SecretInviteHash"
	for _, tc := range []struct {
		name                 string
		invite               *models.ChatInviteLink
		viaLink, primaryLink bool
	}{
		{"no_link", nil, false, false},
		{"additional_link", &models.ChatInviteLink{InviteLink: link, Name: "SecretName", CreatesJoinRequest: true}, true, false},
		{"primary_link", &models.ChatInviteLink{InviteLink: link, Name: "SecretName", IsPrimary: true}, true, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var logs bytes.Buffer
			r := newRuntime(t, func(d *Deps, _ *dispatch.Deps) {
				d.Log = slog.New(slog.NewJSONHandler(&logs, nil))
			})
			now := r.clock.Now()
			assertApplicationsAck(t, r.router.Accept(&models.Update{ID: 1, ChatJoinRequest: &models.ChatJoinRequest{
				Chat: models.Chat{ID: chatID}, From: models.User{ID: 21}, Date: int(now.Unix()), InviteLink: tc.invite,
			}}, now))
			if text := logs.String(); strings.Contains(text, "SecretInviteHash") || strings.Contains(text, "SecretName") {
				t.Fatalf("log contains invite link content: %s", text)
			}
			var entries []map[string]any
			for line := range bytes.Lines(logs.Bytes()) {
				var entry map[string]any
				if err := json.Unmarshal(line, &entry); err != nil {
					t.Fatal(err)
				}
				if entry["metric"] == "yabot_guard_unassigned_total" {
					entries = append(entries, entry)
				}
			}
			if len(entries) != 1 || entries[0]["via_link"] != tc.viaLink || entries[0]["primary_link"] != tc.primaryLink ||
				entries[0]["chat_id"] != float64(chatID) {
				t.Fatalf("unassigned logs = %+v, want via_link=%v primary_link=%v", entries, tc.viaLink, tc.primaryLink)
			}
		})
	}
}
