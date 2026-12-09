package guard

import (
	"context"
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
	"github.com/INKCR0W/yabot/internal/platform/telegram"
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

func TestRecoveredDecisionsLeaveTicketsForNewApplications(t *testing.T) {
	const chat, newChat, total, tickets = -545, -546, 20, 16
	const admitted = tickets - tickets/4
	db := newGuardTestStore(t)
	r := newRuntime(t, func(d *Deps, dispatcher *dispatch.Deps) {
		d.Store, dispatcher.TicketsPerShard = db, tickets
	})
	now := r.clock.Now()
	var sessions []Session
	for user := range int64(total) {
		id := user + 1
		s := recoverySession(now.Add(-2*time.Hour), chat, id, id)
		s.State, s.Decision, s.Reason = StateDeciding, DecisionApprove, ReasonVerified
		s.DecidingSince = s.Deadline.Add(-time.Second)
		sessions = append(sessions, s)
	}
	writeRecoverySessions(t, db, sessions...)
	startGuardForTest(t, r)

	// The sender holds every recovered answer it accepted, as it does while working through a backlog.
	var held []sender.Request
	for range admitted {
		answer := r.send()
		if answer.Method != answerMethod || answer.Class != sender.Decision {
			t.Fatalf("recovered request = %s %v, want a decision answer", answer.Method, answer.Class)
		}
		held = append(held, answer)
	}
	r.flush(keyOf(chat, 1))
	assertFlowEmpty(t, r.sends)

	assertApplicationsAck(t, r.accept(newChat, 1, 1, "new-application"))
	p0 := r.send()
	if p0.Method != p0Method {
		t.Fatalf("new application sent %s, want %s", p0.Method, p0Method)
	}
	if got := r.metrics.GetOrCreateCounter(`yabot_guard_missed_total{reason="admission"}`).Get(); got != 0 {
		t.Fatalf("new application missed for admission %d times", got)
	}
	p0.Done(runtimeShutdownResult())

	settle := func(requests []sender.Request) {
		for _, answer := range requests {
			answer.Done(flowResult(telegram.OK, telegram.ReasonNone))
			settleRecoveryWrite(t, r, db, keyOf(chat, 1))
		}
	}
	settle(held)
	assertFlowEmpty(t, r.sends)
	advanceFlowTimer(t, r, now.Add(30*time.Second))
	var resent []sender.Request
	for range total - admitted {
		resent = append(resent, r.send())
	}
	settle(resent)

	if got := readGuardSessions(t, db); len(got) != 1 || got[0].QueryID != "new-application" {
		t.Errorf("active sessions after the backlog = %+v, want only the new application", got)
	}
	approved := 0
	for _, row := range readGuardRecentHistory(t, db, now.Add(-time.Second)) {
		if row.Chat == chat && row.Result == ResultApproved {
			approved++
		}
	}
	if approved != total {
		t.Errorf("recovered approvals closed = %d, want %d", approved, total)
	}
}

func TestDeferredDecisionsLeaveTicketsForNewApplications(t *testing.T) {
	for _, tc := range []struct {
		name     string
		mode     Mode
		decision Decision
		reason   Reason
		method   string
		result   Result
	}{
		{"query approval fallback", ModeQuery, DecisionApprove, ReasonVerified, approveMethod, ResultApproved},
		{"query decline fallback", ModeQuery, DecisionDecline, ReasonTimeout, declineMethod, ResultDeclined},
		{"private approval", ModePrivate, DecisionApprove, ReasonVerified, approveMethod, ResultApproved},
		{"private decline", ModePrivate, DecisionDecline, ReasonTimeout, declineMethod, ResultDeclined},
	} {
		t.Run(tc.name, func(t *testing.T) {
			// With four tickets, a deferrable request may take only three.
			const chat, newChat, user = -547, -548, 1
			db := newGuardTestStore(t)
			r := newRuntime(t, func(d *Deps, dispatcher *dispatch.Deps) {
				d.Store, dispatcher.Shards, dispatcher.TicketsPerShard = db, 1, 4
			})
			now := r.clock.Now()
			s := recoverySession(now.Add(-2*time.Hour), chat, user, 1)
			s.State, s.Decision, s.Reason = StateDeciding, tc.decision, tc.reason
			s.DecidingSince = now.Add(-time.Second)
			if tc.mode == ModePrivate {
				s.Mode, s.UserChatID, s.QueryID = ModePrivate, user, privateQueryPrefix+"deferred"
			}
			writeRecoverySessions(t, db, s)
			startGuardForTest(t, r)
			k := keyOf(chat, user)

			first := r.send()
			var held []sender.Request
			for u := range int64(3) {
				assertApplicationsAck(t, r.accept(newChat, u+1, u+1, fmt.Sprintf("new-%d", u)))
				held = append(held, r.send())
			}
			if tc.mode == ModeQuery {
				if first.Method != answerMethod {
					t.Fatalf("recovered request = %s, want %s", first.Method, answerMethod)
				}
				first.Done(flowResult(telegram.Done, telegram.QueryExpired))
			} else {
				if first.Method != tc.method {
					t.Fatalf("recovered request = %s, want %s", first.Method, tc.method)
				}
				first.Done(flowResult(telegram.Retry, telegram.ReasonNone))
				advanceFlowTimer(t, r, r.clock.Now().Add(decisionRetryDelay))
			}
			// The fallback or resend finds only the reserved ticket free and waits for the next retry.
			retryAt := r.clock.Now().Add(decisionRetryDelay)
			ctx, cancel := context.WithTimeout(t.Context(), runtimeWait)
			defer cancel()
			if err := r.clock.WaitForTimer(ctx, retryAt); err != nil {
				t.Fatalf("retry timer at %v: %v", retryAt, err)
			}
			assertFlowEmpty(t, r.sends)

			for _, p0 := range held {
				p0.Done(runtimeShutdownResult())
			}
			r.flush(k)
			advanceFlowTimer(t, r, retryAt)
			if tc.mode == ModeQuery {
				// The resend asks the expired query again before falling back.
				answer := r.send()
				if answer.Method != answerMethod {
					t.Fatalf("resend = %s, want %s", answer.Method, answerMethod)
				}
				answer.Done(flowResult(telegram.Done, telegram.QueryExpired))
			}
			decision := r.send()
			if decision.Method != tc.method || decision.Class != sender.Decision {
				t.Fatalf("decision after tickets freed = %s %v, want %s", decision.Method, decision.Class, tc.method)
			}
			decision.Done(flowResult(telegram.OK, telegram.ReasonNone))
			settleRecoveryWrite(t, r, db, k)
			closed := 0
			for _, row := range readGuardRecentHistory(t, db, now.Add(-3*time.Hour)) {
				if row.Chat == chat && row.Result == tc.result {
					closed++
				}
			}
			if closed != 1 {
				t.Errorf("closed %s sessions = %d, want 1", tc.result, closed)
			}
		})
	}
}

func TestTimedDecisionUsesReservedTicket(t *testing.T) {
	// Three recovered decisions take every ticket a deferrable request may use.
	const chat, newChat, held = -549, -550, 3
	db := newGuardTestStore(t)
	r := newRuntime(t, func(d *Deps, dispatcher *dispatch.Deps) {
		d.Store, dispatcher.Shards, dispatcher.TicketsPerShard = db, 1, 4
		d.Blacklisted = func(c, _ int64) bool { return c == newChat }
	})
	now := r.clock.Now()
	var sessions []Session
	for user := range int64(held) {
		s := recoverySession(now.Add(-2*time.Hour), chat, user+1, user+1)
		s.State, s.Decision, s.Reason = StateDeciding, DecisionApprove, ReasonVerified
		s.DecidingSince = s.Deadline.Add(-time.Second)
		sessions = append(sessions, s)
	}
	writeRecoverySessions(t, db, sessions...)
	startGuardForTest(t, r)

	var answers []sender.Request
	for range held {
		answer := r.send()
		if answer.Method != answerMethod || answer.Class != sender.Decision {
			t.Fatalf("recovered request = %s %v, want a decision answer", answer.Method, answer.Class)
		}
		answers = append(answers, answer)
	}
	r.flush(keyOf(chat, 1))
	assertFlowEmpty(t, r.sends)

	assertApplicationsAck(t, r.accept(newChat, 1, 1, "blacklisted"))
	decline := r.send()
	if decline.Method != answerMethod || decline.Class != sender.Deadline || decline.ChatID != newChat {
		t.Fatalf("blacklisted application sent %s %v to %d, want a timed answer to %d",
			decline.Method, decline.Class, decline.ChatID, newChat)
	}
	decline.Done(flowResult(telegram.OK, telegram.ReasonNone))
	settleRecoveryWrite(t, r, db, keyOf(newChat, 1))
	for _, answer := range answers {
		answer.Done(flowResult(telegram.OK, telegram.ReasonNone))
		settleRecoveryWrite(t, r, db, keyOf(chat, 1))
	}

	declined := 0
	for _, row := range readGuardRecentHistory(t, db, now.Add(-3*time.Hour)) {
		if row.Chat == newChat && row.Result == ResultDeclined {
			declined++
		}
	}
	if declined != 1 {
		t.Errorf("declined blacklisted applications = %d, want 1", declined)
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
