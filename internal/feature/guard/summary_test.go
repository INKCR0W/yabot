package guard

import (
	"slices"
	"testing"
	"time"

	"github.com/INKCR0W/yabot/internal/platform/dispatch"
	"github.com/INKCR0W/yabot/internal/platform/i18n"
	"github.com/INKCR0W/yabot/internal/platform/sender"
	"github.com/INKCR0W/yabot/internal/tenant/chats"
)

func TestSummaryReflectsVerificationSettingsAndLiveChatActivity(t *testing.T) {
	const chat, otherChat, missingChat int64 = -10070, -10071, -10072
	db := newGuardTestStore(t)
	view := &reconcileView{states: map[int64]chats.ChatState{chat: chats.Active, otherChat: chats.Active}}
	r := newRuntime(t, func(d *Deps, _ *dispatch.Deps) {
		d.Store, d.Chats = db, view
		d.MaxActiveTotal = 3
	})
	if got, ok := r.g.Summary(t.Context(), missingChat, i18n.En); ok {
		t.Fatalf("summary for a missing chat = %+v, want no summary", got)
	}
	assertSummary := func(chatID int64, lang, title string, lines ...string) {
		t.Helper()
		summary, ok := r.g.Summary(t.Context(), chatID, lang)
		if !ok || summary.Feature != "guard" || summary.Title != title || !slices.Equal(summary.Lines, lines) {
			t.Fatalf("Summary(%d, %q) = (%+v, %t), want guard, %q, %q", chatID, lang, summary, ok, title, lines)
		}
	}
	accept := func(chatID, user int64) {
		t.Helper()
		if err := r.accept(chatID, user, user, "summary-request").Wait(runtimeWait); err != nil {
			t.Fatal(err)
		}
	}
	assertSummary(chat, i18n.En, "Join request verification", "Enabled")
	assertVerifying := func(chatID int64, want int) {
		t.Helper()
		if got := r.g.Verifying(chatID); got != want {
			t.Fatalf("Verifying(%d) = %d, want %d", chatID, got, want)
		}
	}
	assertVerifying(chat, 0)
	patchRuntimeSettings(t, r, chat, "raid_rate", "1")
	accept(chat, 1)
	r.send().Done(sender.Result{Dropped: sender.Shutdown})
	accept(otherChat, 2)
	r.send().Done(sender.Result{Dropped: sender.Shutdown})
	assertSummary(chat, i18n.En, "Join request verification", "Enabled")
	assertVerifying(chat, 1)

	patchRuntimeSettings(t, r, chat, "enabled", "false")
	accept(chat, 3)
	req := r.send()
	req.Done(sender.Result{Dropped: sender.Shutdown})
	if req.Method != answerMethod {
		t.Fatalf("disabled chat sent %q, want %q", req.Method, answerMethod)
	}
	for user := int64(4); user <= 11; user++ {
		accept(chat, user)
	}
	assertSummary(chat, i18n.ZhHans, "入群验证", "已关闭")

	accept(chat, 12)
	assertSummary(chat, i18n.En, "Join request verification", "Disabled", "Join requests are surging")
	assertSummary(chat, i18n.ZhHans, "入群验证", "已关闭", "入群申请正在激增")
	assertSummary(otherChat, i18n.ZhHans, "入群验证", "已开启")
	assertVerifying(chat, 1)
	assertVerifying(otherChat, 1)

	r.advance(10 * time.Second)
	assertSummary(chat, i18n.ZhHans, "入群验证", "已关闭")
}
