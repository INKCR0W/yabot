package sender

import (
	"context"
	"sync"
	"testing"
	"testing/synctest"
	"time"

	"github.com/go-telegram/bot"
)

// slowRequest holds its worker for rtt.
func slowRequest(class Class, chatID int64, method string, deadline time.Time, rtt time.Duration) Request {
	return Request{
		Class: class, ChatID: chatID, Method: method, Deadline: deadline,
		Do: func(ctx context.Context, _ *bot.Bot) error {
			select {
			case <-time.After(rtt):
				return nil
			case <-ctx.Done():
				return ctx.Err()
			}
		},
		Done: func(Result) {},
	}
}

func joinRequestResult(t *testing.T, s *Sender, chatID int64, budget time.Duration) Result {
	t.Helper()
	done := make(chan Result, 1)
	r := slowRequest(Deadline, chatID, "sendChatJoinRequestWebApp", time.Now().Add(budget), throughputRTT)
	r.Done = func(res Result) { done <- res }
	gateRuntimeEnqueue(t, s, r)
	time.Sleep(budget)
	synctest.Wait()
	return gateRuntimeResult(t, done)
}

func TestFairnessMessageTokensFollowClassWeights(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		s := gateRuntimeStart(t, throughputDeps(t))
		defer gateRuntimeStop(t, s)
		far := time.Now().Add(time.Minute)
		// The burst and the first second go to whichever classes were queued first.
		measureFrom := time.Now().Add(time.Second)
		var mu sync.Mutex
		var sent [Background + 1]int
		for class := Deadline; class <= Background; class++ {
			for i := range 300 {
				r := throughputRequest(class, int64(class)*1000+int64(i), "sendMessage", far, nil, nil)
				do := r.Do
				r.Do = func(ctx context.Context, b *bot.Bot) error {
					if !time.Now().Before(measureFrom) {
						mu.Lock()
						sent[class]++
						mu.Unlock()
					}
					return do(ctx, b)
				}
				gateRuntimeEnqueue(t, s, r)
				// Other requests in every class must not change the message split.
				gateRuntimeEnqueue(t, s, throughputRequest(class, -int64(i%50)-1, "getChat", far, nil, nil))
			}
		}
		time.Sleep(5*time.Second + throughputRTT)
		synctest.Wait()
		mu.Lock()
		defer mu.Unlock()
		total := sent[Deadline] + sent[Decision] + sent[Interactive] + sent[Background]
		t.Logf("messages sent by class = %v", sent[Deadline:])
		for class, weight := range [Background + 1]int{0, 8, 4, 2, 1} {
			if class == 0 {
				continue
			}
			share, want := float64(sent[class])/float64(total), float64(weight)/15
			if share < want-0.03 || share > want+0.03 {
				t.Errorf("%v message share = %.3f, want %.3f ± 0.03", Class(class), share, want)
			}
		}
	})
}
