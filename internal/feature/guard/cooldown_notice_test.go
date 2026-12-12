package guard

import (
	"strings"
	"testing"
	"time"

	"github.com/go-telegram/bot/models"

	"github.com/INKCR0W/yabot/internal/platform/dispatch"
	"github.com/INKCR0W/yabot/internal/platform/sender"
	"github.com/INKCR0W/yabot/internal/platform/telegram"
)

// takeCooldownNotice checks the notice's delivery terms; the caller settles the request.
func takeCooldownNotice(t *testing.T, r *runtimeHarness, user int64) sender.Request {
	t.Helper()
	req := r.send()
	if req.Method != "sendMessage" || req.Class != sender.Background || req.ChatID != user || !req.NoRetry ||
		!req.Deadline.Equal(r.clock.Now().Add(2*time.Second)) {
		req.Done(runtimeShutdownResult())
		t.Fatalf("cooldown notice = %s %v to %d until %v, retry disabled = %t", req.Method, req.Class, req.ChatID, req.Deadline, req.NoRetry)
	}
	return req
}

func finishCooldownNotice(t *testing.T, r *runtimeHarness, user int64) {
	t.Helper()
	takeCooldownNotice(t, r, user).Done(flowResult(telegram.OK, telegram.ReasonNone))
}

// declineByTimeout runs one application into a timeout, which starts a cooldown.
func (p *privateRuntime) declineByTimeout(t *testing.T, update int64, query string) {
	t.Helper()
	p.applyQuery(t, update, query)
	p.send().Done(flowResult(telegram.OK, telegram.ReasonNone))
	p.db.awaitCommit(t)
	advanceFlowTimer(t, p.runtimeHarness, p.clock.Now().Add(5*time.Minute))
	p.db.awaitCommit(t)
	p.finishAnswer(t, query)
}

func (p *privateRuntime) applyQuery(t *testing.T, update int64, query string) {
	t.Helper()
	receipt := p.accept(apiChat, apiUser, update, query)
	p.db.awaitCommit(t)
	assertApplicationsAck(t, receipt)
}

func (p *privateRuntime) finishAnswer(t *testing.T, query string) {
	t.Helper()
	answer := p.send()
	assertFlowRequest(t, answer, answerMethod, answer.Class, apiChat, answer.Deadline,
		map[string][]string{"chat_join_request_query_id": {query}, "result": {"decline"}})
	answer.Done(flowResult(telegram.OK, telegram.ReasonNone))
	p.db.awaitCommit(t)
	p.flush(keyOf(apiChat, apiUser))
}

func TestCooldownNoticePrecedesTheDeclineWhateverItsResult(t *testing.T) {
	for name, result := range map[string]sender.Result{
		"ok":        flowResult(telegram.OK, telegram.ReasonNone),
		"forbidden": flowResult(telegram.Forbidden, telegram.ReasonNone),
		"retry":     {Outcome: telegram.Outcome{Class: telegram.Retry, RateLimited: true, RetryAfter: time.Second}},
		"expired":   sender.DroppedResult(sender.Expired, nil),
	} {
		t.Run(name, func(t *testing.T) {
			p := newPrivateRuntime(t, nil)
			p.declineByTimeout(t, 1, "first")
			p.advance(time.Minute)
			presentBy := p.clock.Now().Add(8 * time.Second)
			p.applyQuery(t, 2, "second")
			notice := takeCooldownNotice(t, p.runtimeHarness, apiUser)
			p.flush(keyOf(apiChat, apiUser))
			assertFlowEmpty(t, p.sends)
			if got := readGuardSessions(t, p.db.Store); len(got) != 1 || got[0].UserChatID != 0 || got[0].Reason != ReasonCooldown {
				t.Fatalf("session during the notice = %+v", got)
			}
			notice.Done(result)
			answer := p.send()
			assertFlowRequest(t, answer, answerMethod, sender.Deadline, apiChat, presentBy,
				map[string][]string{"chat_join_request_query_id": {"second"}, "result": {"decline"}})
			answer.Done(flowResult(telegram.OK, telegram.ReasonNone))
			p.db.awaitCommit(t)
			if got := p.metrics.GetOrCreateCounter(metricLabel("yabot_guard_cooldown_notice_total", "reason", name)).Get(); got != 1 {
				t.Fatalf("cooldown notices counted as %s = %d, want 1", name, got)
			}

			p.applyQuery(t, 3, "third")
			p.finishAnswer(t, "third")
			p.advance(9 * time.Minute)
			p.declineByTimeout(t, 4, "fourth")
			p.applyQuery(t, 5, "fifth")
			finishCooldownNotice(t, p.runtimeHarness, apiUser)
			p.finishAnswer(t, "fifth")
			assertFlowEmpty(t, p.sends)
		})
	}
}

func TestPrivateCooldownNoticePrecedesTheDecline(t *testing.T) {
	p := newPrivateRuntime(t, nil)
	p.declineByTimeout(t, 1, "first")
	receipt := p.apply(apiUser, 2, 0, "zh-hans")
	p.db.awaitCommit(t)
	assertApplicationsAck(t, receipt)
	notice := takeCooldownNotice(t, p.runtimeHarness, apiUser)
	assertFlowRequest(t, notice, "sendMessage", sender.Background, apiUser, p.clock.Now().Add(2*time.Second), map[string][]string{
		"chat_id": {"70"}, "parse_mode": {"HTML"},
		"text": {"你之前申请加入 <b>&lt;ops&gt; &amp; team</b> 时没有通过验证，目前处于冷却期。请在 10 分钟后重新申请。"},
	})
	notice.Done(flowResult(telegram.OK, telegram.ReasonNone))
	decline := p.send()
	assertFlowRequest(t, decline, declineMethod, sender.Decision, apiChat, time.Time{},
		map[string][]string{"chat_id": {"-109"}, "user_id": {"70"}})
	decline.Done(flowResult(telegram.OK, telegram.ReasonNone))
	p.db.awaitCommit(t)
}

func TestCooldownNoticeIsNotRepeatedAfterARestart(t *testing.T) {
	for _, tc := range []struct {
		name   string
		active bool
	}{{"decline already delivered", false}, {"decline still pending", true}} {
		t.Run(tc.name, func(t *testing.T) {
			p := newPrivateRuntime(t, nil)
			now := p.clock.Now()
			failed := Session{Chat: apiChat, User: apiUser, QueryID: "failed", ReqDate: now.Unix() - 120, UpdateID: 1, RecvAt: now.Add(-2 * time.Minute), Reason: ReasonTimeout}
			notified := Session{Chat: apiChat, User: apiUser, QueryID: "notified", State: StateDeciding, Decision: DecisionDecline, Reason: ReasonCooldown,
				ReqDate: now.Unix() - 2, UpdateID: 2, RecvAt: now.Add(-2 * time.Second), PresentBy: now.Add(6 * time.Second), DecidingSince: now.Add(-time.Second), Seq: 1}
			writes := newSessionWrites(p.db.Store)
			writeGuardOp(t, p.db.Store, writes.closeOp(failed, ResultDeclined, now.Add(-time.Minute)))
			if tc.active {
				writeGuardOp(t, p.db.Store, writes.upsertOp(notified))
			} else {
				writeGuardOp(t, p.db.Store, writes.closeOp(notified, ResultDeclined, now.Add(-time.Second)))
			}
			startGuardForTest(t, p.runtimeHarness)
			if tc.active {
				p.finishAnswer(t, "notified")
			}
			p.applyQuery(t, 3, "next")
			p.finishAnswer(t, "next")
			assertFlowEmpty(t, p.sends)
		})
	}
}

func TestCooldownNoticeTerms(t *testing.T) {
	for _, tc := range []struct {
		name          string
		mode          Mode
		waited, since time.Duration
		minutes       uint16
	}{
		{"fresh request", ModeQuery, time.Second, time.Second, 10},
		{"last moment for a notice", ModeQuery, 4 * time.Second, 9*time.Minute + time.Nanosecond, 1},
		{"whole minutes", ModeQuery, time.Second, 9 * time.Minute, 1},
		{"private request", ModePrivate, time.Minute, 10*time.Minute - time.Nanosecond, 1},
	} {
		t.Run(tc.name, func(t *testing.T) {
			in, facts := applicationFixture()
			in.active, in.mode, in.userChatID = nil, tc.mode, 70
			in.now = in.recvAt.Add(tc.waited)
			in.declinedAt = in.now.Add(-tc.since)
			got, _, _ := facts.decide(in)
			stored := applicationPersistedSession(t, got)
			if wantChat := map[Mode]int64{ModePrivate: 70}[tc.mode]; stored.UserChatID != wantChat {
				t.Fatalf("stored private chat = %d, want %d", stored.UserChatID, wantChat)
			}
			want := sendEffect{Method: "sendMessage", Class: sender.Background, Deadline: in.now.Add(2 * time.Second),
				Chat: in.chat, User: in.user, UserChatID: 70, QueryID: in.queryID, Seq: 1, RetryMinutes: tc.minutes}
			if sent := got.effects[len(got.effects)-1].Send; sent == nil || *sent != want {
				t.Fatalf("send = %+v, want %+v", sent, want)
			}
		})
	}
}

func TestCooldownDeclineSkipsTheNotice(t *testing.T) {
	for name, configure := range map[string]func(*application, *applicationTestFacts){
		"already notified": func(in *application, _ *applicationTestFacts) { in.cooldownNotified = true },
		"too late":         func(in *application, _ *applicationTestFacts) { in.now = in.recvAt.Add(4*time.Second + 1) },
		"blacklisted":      func(_ *application, f *applicationTestFacts) { f.blacklisted = true },
	} {
		t.Run(name, func(t *testing.T) {
			in, facts := applicationFixture()
			in.declinedAt = in.now.Add(-time.Minute)
			configure(&in, &facts)
			got, _, _ := facts.decide(in)
			var sends []sendEffect
			for _, e := range got.effects {
				if e.Send != nil {
					sends = append(sends, *e.Send)
				}
			}
			if len(sends) != 1 || sends[0].Method != answerMethod || sends[0].Decision != DecisionDecline {
				t.Fatalf("sends = %+v, want only the decline", sends)
			}
		})
	}
}

func TestCooldownNoticeFollowsTheLanguagePreference(t *testing.T) {
	p := newPrivateRuntime(t, func(d *Deps) { d.UserLanguage = func(int64) string { return "en" } })
	msg := p.g.cooldownMessage(sendEffect{Chat: apiChat, User: apiUser, UserChatID: apiUser, RetryMinutes: 3}, "zh-hans")
	if !strings.HasPrefix(msg.Text, "You did not pass verification for an earlier request to join <b>&lt;ops&gt; &amp; team</b>") ||
		!strings.HasSuffix(msg.Text, "in 3 min.") || msg.ParseMode != models.ParseModeHTML {
		t.Fatalf("message = %+v", msg)
	}
}

func TestSupersededCooldownNoticeDoesNotDecline(t *testing.T) {
	p := newPrivateRuntime(t, nil)
	p.declineByTimeout(t, 1, "first")
	p.applyQuery(t, 2, "second")
	notice := takeCooldownNotice(t, p.runtimeHarness, apiUser)
	p.applyQuery(t, 3, "third")
	answer := p.send()
	notice.Done(flowResult(telegram.OK, telegram.ReasonNone))
	p.flush(dispatch.Key{Space: SpaceGuard, A: apiChat, B: apiUser})
	assertFlowEmpty(t, p.sends)
	assertFlowRequest(t, answer, answerMethod, sender.Deadline, apiChat, p.clock.Now().Add(8*time.Second),
		map[string][]string{"chat_join_request_query_id": {"third"}, "result": {"decline"}})
	answer.Done(flowResult(telegram.OK, telegram.ReasonNone))
	p.db.awaitCommit(t)
}

func TestCooldownNoticesArePaced(t *testing.T) {
	p := newPrivateRuntime(t, nil)
	applyReceived := func(user int64, ago time.Duration, notified bool) {
		t.Helper()
		k, now := keyOf(apiChat, user), p.clock.Now()
		p.onShard(k, func(sh *dispatch.Shard) {
			failed := Session{State: StateClosed, Result: ResultDeclined, Reason: ReasonTimeout, ReqDate: now.Unix() - 60, UpdateID: 1, RecvAt: now}
			p.g.shards.Get(sh).recent.record(k, failed, now, now.Add(-time.Minute))
		})
		receipt := p.router.Accept(&models.Update{ID: user, ChatJoinRequest: &models.ChatJoinRequest{
			Chat: models.Chat{ID: apiChat}, From: models.User{ID: user}, UserChatID: user, QueryID: "query", Date: int(now.Unix()),
		}}, now.Add(-ago))
		p.db.awaitCommit(t)
		assertApplicationsAck(t, receipt)
		if notified {
			finishCooldownNotice(t, p.runtimeHarness, user)
		}
		p.finishAnswer(t, "query")
	}
	apply := func(user int64, notified bool) {
		t.Helper()
		applyReceived(user, 0, notified)
	}
	for user := range int64(3) {
		apply(100+user, true)
	}
	apply(200, false)
	p.advance(time.Second - time.Nanosecond)
	apply(201, false)
	p.advance(time.Nanosecond)
	apply(202, true)
	apply(203, false)
	p.advance(time.Hour)
	// A backlog handled at once shares one burst, whenever its requests arrived.
	for user := range int64(3) {
		applyReceived(300+user, time.Second, true)
	}
	apply(400, false)
}

func TestRestoredHistoryNotifiesOncePerCooldown(t *testing.T) {
	now := time.Unix(1_800_000_000, 0)
	k := keyOf(apiChat, apiUser)
	table := newRecentTable()
	for i, tc := range []struct {
		reason   Reason
		notified bool
	}{{ReasonVerifyFailed, false}, {ReasonCooldown, true}, {ReasonBlacklisted, true}, {ReasonTimeout, false}} {
		at := now.Add(time.Duration(i) * time.Minute)
		restoreRecentHistory(table, k, historyRow{Chat: k.A, User: k.B, Order: dispatch.Order{Date: at.Unix(), ID: int64(i + 1)},
			RecvAt: at, Result: ResultDeclined, Reason: tc.reason, ClosedAt: at}, now)
		if got, ok := table.get(k, now); !ok || got.CooldownNotified != tc.notified {
			t.Fatalf("after %s: notified = %t, present = %t, want %t", tc.reason, got.CooldownNotified, ok, tc.notified)
		}
	}
}

func TestDeleteUserDropsTheRecentApplication(t *testing.T) {
	p := newPrivateRuntime(t, nil)
	p.declineByTimeout(t, 1, "first")
	if _, ok := recoveredRecent(t, p.runtimeHarness, Session{Chat: apiChat, User: apiUser}, p.clock.Now()); !ok {
		t.Fatal("declined application was not remembered")
	}
	privacyDelete(t, p.runtimeHarness)
	if got, ok := recoveredRecent(t, p.runtimeHarness, Session{Chat: apiChat, User: apiUser}, p.clock.Now()); ok {
		t.Fatalf("deleted user's application is still remembered: %+v", got)
	}
}

func TestCooldownNoticeGivesWayWhenItCannotBeSent(t *testing.T) {
	for name, block := range map[string]func(*testing.T, *privateRuntime) (release func()){
		"tickets reserved for new applications": func(t *testing.T, p *privateRuntime) func() {
			var held []dispatch.Ticket
			k := keyOf(apiChat, apiUser)
			p.onShard(k, func(sh *dispatch.Shard) {
				for ticket, ok := sh.AdmitDeferrable(); ok; ticket, ok = sh.AdmitDeferrable() {
					held = append(held, ticket)
				}
			})
			return func() {
				p.onShard(k, func(*dispatch.Shard) {
					for _, ticket := range held {
						ticket.Cancel()
					}
				})
			}
		},
		"sender queue is full": func(_ *testing.T, p *privateRuntime) func() {
			p.sender.failNext(sender.ErrBusy)
			return func() {}
		},
	} {
		t.Run(name, func(t *testing.T) {
			p := newPrivateRuntime(t, nil)
			p.declineByTimeout(t, 1, "first")
			release := block(t, p)
			p.applyQuery(t, 2, "second")
			p.finishAnswer(t, "second")
			release()
			assertFlowEmpty(t, p.sends)
			if got := p.metrics.GetOrCreateCounter(metricLabel("yabot_guard_cooldown_notice_total", "reason", "busy")).Get(); got != 1 {
				t.Fatalf("notices skipped as busy = %d, want 1", got)
			}
		})
	}
}
