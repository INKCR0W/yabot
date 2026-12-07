package maintainer_test

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"strings"
	"sync"
	"testing"
	"testing/synctest"

	"github.com/go-telegram/bot/models"

	"github.com/INKCR0W/yabot/internal/tenant/chats"
)

const announcementsPath = basePath + "/announcements"

func TestAnnouncementRoutesRequireMaintainer(t *testing.T) {
	f := newFixture(t)
	for _, method := range []string{"GET", "POST"} {
		assertError(t, f.request(t, method, announcementsPath, `{"text":"hi"}`, 0), 401, "unauthorized")
		assertError(t, f.request(t, method, announcementsPath, `{"text":"hi"}`, 72), 403, "forbidden")
	}
	assertJSON(t, f.request(t, "GET", announcementsPath, "", maintainerID), 200, `null`)
}

func TestAnnouncementSendsToChannelThenDistinctOwners(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		f, tg := newAnnouncementFixture(t, statusChannelID)
		const text = "Scheduled maintenance tonight"
		ctx, cancel := context.WithCancel(context.Background())
		assertJSON(t, f.requestContext(t, ctx, "POST", announcementsPath, announcementBody(text), maintainerID), 202, `{"ok":true}`)
		channel := tg.take(t)
		// The request ends and owner 600 hands over the chat while the channel message is in flight.
		cancel()
		f.chats.gone[600] = true
		if got := tg.answer(t, channel, http.StatusOK); got.chatID != statusChannelID || got.text != text {
			t.Fatalf("first message = %+v, want the announcement in the status channel", got)
		}
		owner := tg.take(t)
		assertJSON(t, f.request(t, "GET", announcementsPath, "", maintainerID), 200,
			`{"running":true,"total":4,"sent":1,"failed":0}`)
		if got := tg.answer(t, owner, http.StatusOK); got.chatID != 999 || got.text != text {
			t.Fatalf("second message = %+v, want the announcement to owner 999", got)
		}
		tg.expect(t, http.StatusForbidden, 500)
		tg.idle(t)
		assertJSON(t, f.request(t, "GET", announcementsPath, "", maintainerID), 200,
			`{"running":false,"total":4,"sent":2,"failed":2}`)
		for outcome, want := range map[string]uint64{"sent": 2, "failed": 1, "skipped": 1} {
			name := fmt.Sprintf(`yabot_maintainer_announcements_total{outcome=%q}`, outcome)
			if got := f.metrics.GetOrCreateCounter(name).Get(); got != want {
				t.Errorf("%s = %d, want %d", name, got, want)
			}
		}
		var summary bool
		for _, record := range f.log.records {
			if strings.Contains(record, text) || strings.Contains(record, privateReply) {
				t.Errorf("log contains private text: %s", record)
			}
			summary = summary || strings.HasPrefix(record, "INFO announcement finished [total 4 sent 2 failed 2]")
		}
		if !summary {
			t.Errorf("missing summary log: %v", f.log.records)
		}
	})
}

func TestAnnouncementRunsOneAtATime(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		f, tg := newAnnouncementFixture(t, 0)
		statuses := make(chan int, 2)
		var wg sync.WaitGroup
		for range 2 {
			wg.Go(func() {
				statuses <- f.request(t, "POST", announcementsPath, announcementBody("first"), maintainerID).Code
			})
		}
		wg.Wait()
		got := map[int]int{<-statuses: 1}
		got[<-statuses]++
		if got[http.StatusAccepted] != 1 || got[http.StatusConflict] != 1 {
			t.Fatalf("statuses = %v, want one 202 and one 409", got)
		}
		for range 3 {
			tg.reply(t, http.StatusOK)
		}
		tg.idle(t)
		requireStatus(t, f.request(t, "POST", announcementsPath, announcementBody("second"), maintainerID), 202)
		for range 3 {
			if got := tg.reply(t, http.StatusOK); got.text != "second" {
				t.Fatalf("message = %q, want the second announcement", got.text)
			}
		}
		tg.idle(t)
	})
}

func TestAnnouncementLengthCountsUTF16Units(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		f, tg := newAnnouncementFixture(t, 0)
		f.chats.refs = nil
		for _, tc := range []struct {
			name, body string
			status     int
		}{
			{"empty", announcementBody(""), 400},
			{"missing", `{}`, 400},
			{"null", `{"text":null}`, 400},
			{"limit with emoji", announcementBody(strings.Repeat("a", 4094) + "😀"), 202},
			{"emoji crossing limit", announcementBody(strings.Repeat("a", 4095) + "😀"), 400},
			{"only emoji", announcementBody(strings.Repeat("😀", 2048)), 202},
			{"one over", announcementBody(strings.Repeat("😀", 2048) + "a"), 400},
		} {
			response := f.request(t, "POST", announcementsPath, tc.body, maintainerID)
			if response.Code != tc.status {
				t.Errorf("%s: status = %d, want %d", tc.name, response.Code, tc.status)
			}
			tg.idle(t)
		}
		assertJSON(t, f.request(t, "GET", announcementsPath, "", maintainerID), 200,
			`{"running":false,"total":0,"sent":0,"failed":0}`)
	})
}

func TestStopEndsAnnouncementAfterRequestInFlight(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		f, tg := newAnnouncementFixture(t, statusChannelID)
		requireStatus(t, f.request(t, "POST", announcementsPath, announcementBody("bye"), maintainerID), 202)
		inFlight := tg.take(t)
		if err := f.component.Stop(context.Background()); err != nil {
			t.Fatal(err)
		}
		tg.answer(t, inFlight, http.StatusOK)
		tg.idle(t)
		assertJSON(t, f.request(t, "GET", announcementsPath, "", maintainerID), 200,
			`{"running":false,"total":4,"sent":1,"failed":0}`)
		assertError(t, f.request(t, "POST", announcementsPath, announcementBody("again"), maintainerID), 503, "busy")
	})
}

// newAnnouncementFixture has owners 999 (two chats), 500 and 600.
func newAnnouncementFixture(t *testing.T, channelID int64) (*fixture, *fakeTelegram) {
	t.Helper()
	f := newFixture(t)
	f.chats.refs = []chats.ChatRef{
		{ID: -8, Type: models.ChatTypeGroup, State: chats.Onboarding},
		{ID: -7, Type: models.ChatTypeSupergroup, State: chats.Active, OwnerID: 999},
		{ID: -6, Type: models.ChatTypeSupergroup, State: chats.Active, OwnerID: 999},
		{ID: -5, Type: models.ChatTypeSupergroup, State: chats.Active, OwnerID: 500},
		{ID: -4, Type: models.ChatTypeSupergroup, State: chats.Active, OwnerID: 600},
	}
	f.chats.gone = map[int64]bool{}
	tg := newFakeTelegram(t)
	f.deps.Sender = tg
	if channelID != 0 {
		storeAlertSettings(t, f, true, channelID)
	}
	f.mount(t)
	return f, tg
}

func announcementBody(text string) string {
	body, _ := json.Marshal(map[string]string{"text": text})
	return string(body)
}
