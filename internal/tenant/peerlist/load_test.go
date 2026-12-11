package peerlist_test

import (
	"context"
	"io"
	"net/http"
	"slices"
	"strings"
	"sync"
	"testing"
	"testing/synctest"
	"time"

	"github.com/go-telegram/bot"

	"github.com/INKCR0W/yabot/internal/platform/config"
	"github.com/INKCR0W/yabot/internal/platform/sender"
	"github.com/INKCR0W/yabot/internal/platform/telegram"
	"github.com/INKCR0W/yabot/internal/tenant/peerlist"
)

const (
	loadOwners    = 200
	loadRoundTrip = 150 * time.Millisecond
	// Saves start after the name batches are queued, as when owners save while others open their lists.
	loadSaveDelay = 200 * time.Millisecond
)

type loadResult struct {
	confirmP50, confirmP99 time.Duration
	namesFound, names      int
}

// runOwnerLoad has loadOwners owners each request one full batch of names in their chat while as many other
// owners save settings, which first confirms ownership with one Interactive getChatMember. It uses the
// default sender configuration and a Telegram that answers after loadRoundTrip.
func runOwnerLoad(t *testing.T, withNames bool) loadResult {
	var result loadResult
	synctest.Test(t, func(t *testing.T) {
		client, err := bot.New("900:load-test-token", bot.WithSkipGetMe(), bot.WithHTTPClient(0, &http.Client{Transport: roundTripFunc(
			func(r *http.Request) (*http.Response, error) {
				time.Sleep(loadRoundTrip)
				return &http.Response{StatusCode: http.StatusOK, Body: io.NopCloser(strings.NewReader(
					`{"ok":true,"result":{"status":"member","user":{"id":1,"first_name":"Ann"}}}`))}, nil
			})}))
		if err != nil {
			t.Fatal(err)
		}
		c := config.Default().Sender
		s, err := sender.New(sender.Deps{
			Bot: client, Workers: config.SenderWorkers,
			ReservedDeadline: config.SenderReservedDeadline, ReservedDecision: config.SenderReservedDecision,
			CapInteractive: config.SenderCapInteractive, CapBackground: config.SenderCapBackground,
			MessageRPS: c.MessageRPS, MessageBurst: c.MessageBurst, MessageWorkers: config.SenderMessageWorkers,
			ClassWeights: [4]int{config.SenderWeightDeadline, config.SenderWeightDecision, config.SenderWeightInteractive, config.SenderWeightBackground},
			ChatQueue:    config.SenderChatQueue, MaxRetries: config.SenderMaxRetries,
		})
		if err != nil {
			t.Fatal(err)
		}
		if err := s.Start(t.Context()); err != nil {
			t.Fatal(err)
		}

		var wg sync.WaitGroup
		var mu sync.Mutex
		if withNames {
			for owner := range loadOwners {
				wg.Go(func() {
					chatID := -1_000_000 - int64(owner)
					lookups := make([]peerlist.NameLookup, peerlist.MaxNameIDs)
					for i := range lookups {
						lookups[i] = peerlist.MemberLookup(chatID, int64(i+1))
					}
					found := 0
					for _, name := range peerlist.LookupNames(context.Background(), s, lookups) {
						if name.Found() {
							found++
						}
					}
					mu.Lock()
					result.namesFound += found
					result.names += len(lookups)
					mu.Unlock()
				})
			}
		}
		time.Sleep(loadSaveDelay)
		confirmations := make([]time.Duration, 0, loadOwners)
		for owner := range loadOwners {
			start := time.Now()
			chatID := -2_000_000 - int64(owner)
			done := make(chan struct{})
			err := s.Enqueue(sender.Request{
				Class: sender.Interactive, ChatID: chatID, Method: "getChatMember", Deadline: start.Add(5 * time.Second),
				Do: func(ctx context.Context, b *bot.Bot) error {
					_, err := b.GetChatMember(ctx, &bot.GetChatMemberParams{ChatID: chatID, UserID: 42})
					return err
				},
				Done: func(r sender.Result) {
					if r.Outcome.Class != telegram.OK {
						t.Errorf("confirmation in chat %d = %+v", chatID, r)
					}
					mu.Lock()
					confirmations = append(confirmations, time.Since(start))
					mu.Unlock()
					close(done)
				},
			})
			if err != nil {
				t.Fatal(err)
			}
			wg.Go(func() { <-done })
		}
		wg.Wait()
		if err := s.Stop(context.Background()); err != nil {
			t.Fatal(err)
		}
		slices.Sort(confirmations)
		result.confirmP50 = confirmations[len(confirmations)/2]
		result.confirmP99 = confirmations[len(confirmations)*99/100]
	})
	return result
}

// Name batches use their own worker share, so saving settings confirms as fast as when nobody opens a list.
func TestNameBatchesDoNotDelaySettingsConfirmation(t *testing.T) {
	alone := runOwnerLoad(t, false)
	loaded := runOwnerLoad(t, true)
	t.Logf("%d saves, %s round trip: confirmation p50/p99 %s/%s alone, %s/%s while %d owners load names (%d of %d found)",
		loadOwners, loadRoundTrip, alone.confirmP50, alone.confirmP99, loaded.confirmP50, loaded.confirmP99,
		loadOwners, loaded.namesFound, loaded.names)
	if loaded.confirmP50 != alone.confirmP50 || loaded.confirmP99 != alone.confirmP99 {
		t.Errorf("confirmation p50/p99 = %s/%s with name batches, want %s/%s as without", loaded.confirmP50,
			loaded.confirmP99, alone.confirmP50, alone.confirmP99)
	}
	if loaded.names != loadOwners*peerlist.MaxNameIDs || loaded.namesFound == 0 {
		t.Errorf("found %d of %d names, want some of every batch", loaded.namesFound, loaded.names)
	}
}
