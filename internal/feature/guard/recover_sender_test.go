package guard

import (
	"errors"
	"fmt"
	"io"
	"net/http"
	"path"
	"strings"
	"testing"
	"time"

	"github.com/INKCR0W/yabot/internal/platform/config"
	"github.com/INKCR0W/yabot/internal/platform/dispatch"
	"github.com/INKCR0W/yabot/internal/platform/sender"
	"github.com/INKCR0W/yabot/internal/platform/store"
	"github.com/go-telegram/bot"
)

func TestRecoverOldApprovalsWhenSenderChatQueueFills(t *testing.T) {
	const chat, total = -541, 300
	defaults := config.Default()
	db := newGuardTestStore(t)
	observed := recoveryCommitStore{Store: db, committed: make(chan error, total)}
	applies := make(chan recoveryApproval)
	upstream, err := bot.New("123456:fake", bot.WithSkipGetMe(), bot.WithServerURL("https://telegram.test"),
		bot.WithHTTPClient(guardTestWait, &http.Client{Transport: recoveryApprovalTransport(t, applies)}))
	if err != nil {
		t.Fatal(err)
	}
	var outbound *sender.Sender
	r := newRuntime(t, func(d *Deps, dispatcher *dispatch.Deps) {
		// One worker holds its reply until Start returns. The burst removes the need for a real-time refill.
		var err error
		outbound, err = sender.New(sender.Deps{Bot: upstream, Metrics: d.Metrics,
			Workers: 1, CapInteractive: 1, CapBackground: 1, GlobalRPS: defaults.Sender.GlobalRPS, GlobalBurst: total,
			ClassWeights: [4]int{1, 1, 1, 1}, ChatQueue: defaults.Sender.ChatQueue})
		if err != nil {
			t.Fatal(err)
		}
		d.Store, d.Sender = observed, outbound
		dispatcher.Inbox, dispatcher.TicketsPerShard = defaults.Dispatch.Inbox, defaults.Dispatch.TicketsPerShard
	})
	if err := outbound.Start(t.Context()); err != nil {
		t.Fatal(err)
	}
	r.cleanup(outbound.Stop)

	now := r.clock.Now()
	sessions := make([]Session, 0, total)
	wantQueries := make(map[string]bool, total)
	for user := range int64(total) {
		id := user + 1
		s := recoverySession(now.Add(-2*time.Hour), chat, id, id)
		s.State, s.Decision, s.Reason = StateDeciding, DecisionApprove, ReasonVerified
		s.DecidingSince = s.Deadline.Add(-time.Second)
		sessions = append(sessions, s)
		wantQueries[s.QueryID] = true
	}
	writeRecoverySessions(t, db, sessions...)
	startGuardForTest(t, r)
	busy := r.metrics.GetOrCreateCounter(`yabot_sender_dropped_total{class="decision",reason="busy"}`).Get()
	if busy == 0 || busy >= total {
		t.Fatalf("sender rejected %d of %d recovered approvals, want a partial overflow", busy, total)
	}
	closedErrors := r.metrics.GetOrCreateCounter(`yabot_guard_closed_total{result="error"}`)
	drain := func(count int) {
		for range count {
			approval := takeRuntime(t, applies)
			if !wantQueries[approval.query] {
				t.Errorf("unexpected or repeated Telegram approval for %q", approval.query)
			}
			delete(wantQueries, approval.query)
			close(approval.reply)
			if err := takeRuntime(t, observed.committed); err != nil {
				t.Fatal(err)
			}
		}
		r.flush(keyOf(chat, 1))
		if got := closedErrors.Get(); got != 0 {
			t.Fatalf("%d recovered approvals closed as error during sender backlog drain", got)
		}
	}
	drain(total - int(busy))
	advanceFlowTimer(t, r, now.Add(30*time.Second))
	drain(int(busy))

	if got := readGuardSessions(t, db); len(got) != 0 {
		t.Errorf("%d recovered approvals still active", len(got))
	}
	rows := readGuardRecentHistory(t, db, now.Add(-time.Second))
	if len(rows) != total {
		t.Errorf("history contains %d closures, want %d", len(rows), total)
	}
	wantHistory := make(map[int64][16]byte, total)
	for _, s := range sessions {
		wantHistory[s.User] = hashQuery(s.QueryID)
	}
	for _, row := range rows {
		hash, ok := wantHistory[row.User]
		if !ok || row.Chat != chat || row.QueryHash != hash || row.Result != ResultApproved {
			t.Errorf("unexpected recovery history row: %+v", row)
		}
		delete(wantHistory, row.User)
	}
}

type recoveryCommitStore struct {
	*store.Store
	committed chan error
}

func (s recoveryCommitStore) Write(op store.Op, done func(error)) error {
	return s.Store.Write(op, func(err error) {
		done(err)
		s.committed <- err
	})
}

type recoveryApproval struct {
	query string
	reply chan struct{}
}

func recoveryApprovalTransport(t *testing.T, applies chan<- recoveryApproval) flowTransport {
	return func(req *http.Request) (*http.Response, error) {
		if err := errors.Join(req.ParseMultipartForm(1<<10), req.Body.Close()); err != nil {
			return nil, err
		}
		if method, decision := path.Base(req.URL.Path), req.FormValue("result"); method != answerMethod || decision != string(DecisionApprove) {
			return nil, fmt.Errorf("unexpected Telegram request: %s with result %q", method, decision)
		}
		approval := recoveryApproval{query: req.FormValue("chat_join_request_query_id"), reply: make(chan struct{})}
		select {
		case applies <- approval:
		case <-req.Context().Done():
			return nil, req.Context().Err()
		case <-t.Context().Done():
			return nil, t.Context().Err()
		}
		select {
		case <-approval.reply:
		case <-req.Context().Done():
			return nil, req.Context().Err()
		case <-t.Context().Done():
			return nil, t.Context().Err()
		}
		return &http.Response{StatusCode: http.StatusOK, Header: make(http.Header),
			Body: io.NopCloser(strings.NewReader(`{"ok":true,"result":true}`))}, nil
	}
}
