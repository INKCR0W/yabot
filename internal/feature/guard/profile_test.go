package guard

import (
	"context"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"testing"
	"testing/synctest"
	"time"

	"github.com/go-telegram/bot"
	"github.com/go-telegram/bot/models"

	"github.com/a0love/yabot/internal/platform/classifier"
	"github.com/a0love/yabot/internal/platform/dispatch"
	"github.com/a0love/yabot/internal/platform/sender"
	"github.com/a0love/yabot/internal/platform/store"
	"github.com/a0love/yabot/internal/platform/telegram"
	"github.com/a0love/yabot/internal/tenant/chats"
	"github.com/a0love/yabot/internal/tenant/erasure"
	"github.com/a0love/yabot/internal/verifier"
)

const (
	profileName = "Mika Lind"
	profileBio  = "see my channel"
)

type profileClassifier struct {
	check, review       classifier.Result
	checkErr, reviewErr error
	hangs               string // The step that waits for its context.
	beforeReview        func() // Runs before valid is checked.
	calls               []string
}

func (c *profileClassifier) answer(ctx context.Context, step string, m classifier.Message, result classifier.Result, err error) (classifier.Result, error) {
	c.calls = append(c.calls, strings.Join([]string{step, m.Text, m.Name, m.Bio}, "|")+m.Channel)
	if c.hangs == step {
		<-ctx.Done()
		return classifier.Result{}, ctx.Err()
	}
	return result, err
}

func (c *profileClassifier) Check(ctx context.Context, m classifier.Message) (classifier.Result, error) {
	return c.answer(ctx, "check", m, c.check, c.checkErr)
}

func (c *profileClassifier) Review(ctx context.Context, m classifier.Message, valid func() bool) (classifier.Result, error) {
	if c.beforeReview != nil {
		c.beforeReview()
	}
	if !valid() {
		return classifier.Result{}, classifier.ErrStale
	}
	return c.answer(ctx, "review", m, c.review, c.reviewErr)
}

type profileRuntime struct {
	*runtimeHarness
	view    *reconcileView
	verify  func() // Runs while the token is verified.
	outcome verifier.Outcome
	db      *store.Store
	gate    *erasure.Gate
	reports []string
	log     strings.Builder
}

// newProfileRuntime has an applicant who is about to pass verification.
func newProfileRuntime(t *testing.T, service Classifier, onAdProfile string) *profileRuntime {
	t.Helper()
	p := &profileRuntime{gate: erasure.New(), db: newGuardTestStore(t), verify: func() {}, outcome: verifier.Pass,
		view: &reconcileView{states: map[int64]chats.ChatState{apiChat: chats.Active}}}
	p.runtimeHarness = newRuntime(t, func(d *Deps, sh *dispatch.Deps) {
		d.Verifiers = guardVerifierRegistry(t, apiVerifier{check: func(context.Context, verifier.CheckInput) (verifier.Outcome, error) {
			p.verify()
			return p.outcome, nil
		}})
		d.Classifier, d.Erasure, d.Chats = service, p.gate, p.view
		d.ServiceResult = func(kind string, ok bool) { p.reports = append(p.reports, fmt.Sprint(kind, " ", ok)) }
		d.Log = slog.New(slog.NewTextHandler(&p.log, nil))
		sh.TicketsPerShard = 8
	})
	patchRuntimeSettings(t, p.runtimeHarness, apiChat, "on_ad_profile", `"`+onAdProfile+`"`)
	now := p.clock.Now()
	p.router.Accept(&models.Update{ID: 1, ChatJoinRequest: &models.ChatJoinRequest{
		Chat: models.Chat{ID: apiChat}, From: models.User{ID: apiUser, FirstName: "Mika", LastName: "Old"}, UserChatID: apiUser,
		QueryID: submitQuery, Date: int(now.Unix()),
	}}, now)
	commitFlowWrite(t, p.db, p.write())
	p.send().Done(flowResult(telegram.OK, telegram.ReasonNone))
	commitFlowWrite(t, p.db, p.write())
	p.flush(keyOf(apiChat, apiUser))
	return p
}

func (p *profileRuntime) submit() <-chan *httptest.ResponseRecorder {
	return requestSubmit(p.runtimeHarness, p.t.Context(), submitQuery, submitFirst)
}

// approve settles the approval that has to follow, and nothing else.
func (p *profileRuntime) approve() {
	p.t.Helper()
	answer := p.send()
	if answer.Method != answerMethod {
		p.t.Errorf("sent %s, want the approval", answer.Method)
	}
	answer.Done(flowResult(telegram.OK, telegram.ReasonNone))
	commitFlowWrite(p.t, p.db, p.write())
	p.flush(keyOf(apiChat, apiUser))
}

// answerProfile runs the lookup of the applicant. Without a body, Telegram answers with an error.
func (p *profileRuntime) answerProfile(body string) {
	p.t.Helper()
	req := p.send()
	left := time.Until(req.Deadline)
	if req.Method != "getChat" || req.Class != sender.Interactive || req.ChatID != apiUser || !req.NoRetry || left <= 0 || left > 5*time.Second {
		p.t.Errorf("request = %s %v for %d, NoRetry %t, expires in %v", req.Method, req.Class, req.ChatID, req.NoRetry, left)
	}
	if body == "" {
		body = `{"ok":false,"error_code":400,"description":"Bad Request: chat not found"}`
	}
	upstream, err := bot.New("123456:fake", bot.WithSkipGetMe(), bot.WithHTTPClient(runtimeWait, &http.Client{Transport: flowTransport(
		func(*http.Request) (*http.Response, error) {
			return &http.Response{StatusCode: http.StatusOK, Header: http.Header{}, Body: io.NopCloser(strings.NewReader(body))}, nil
		})}))
	if err != nil {
		p.t.Fatal(err)
	}
	err = req.Do(p.t.Context(), upstream)
	req.Done(sender.Result{Outcome: telegram.Classify(err), Err: err})
}

const profileReply = `{"ok":true,"result":{"id":1,"type":"private","first_name":"Mika","last_name":"Lind","bio":"` + profileBio + `",
	"personal_chat":{"id":-100700,"type":"channel","title":"Shop"}}}`

func TestVerifiedApplicantsAreCheckedForAds(t *testing.T) {
	result := func(ad classifier.Verdict, part classifier.Part) classifier.Result {
		return classifier.Result{Ad: ad, Part: part, Model: "test"}
	}
	unsure := result(classifier.Unsure, classifier.Name)
	const checked, reviewed = "check||" + profileName + "|" + profileBio, "review||" + profileName + "|" + profileBio
	failed := errors.New("status 502")
	for name, test := range map[string]struct {
		classifier profileClassifier
		setting    string
		want       Decision
		reason     Reason
		calls      []string
		reports    []string // After the one of the verifier.
		outcomes   []string // By the metrics, of the check and the review.
	}{
		"nothing suspicious": {profileClassifier{check: result(classifier.No, "")}, "decline",
			DecisionApprove, ReasonVerified, []string{checked}, []string{"ad_check true"}, []string{"no"}},
		"name is ad": {profileClassifier{check: unsure, review: result(classifier.Yes, classifier.Name)}, "queue",
			DecisionQueue, ReasonAdName, []string{checked, reviewed}, []string{"ad_check true", "ad_review true"}, []string{"unsure", "yes"}},
		"bio is ad": {profileClassifier{check: unsure, review: result(classifier.Yes, classifier.Bio)}, "decline",
			DecisionDecline, ReasonAdBio, []string{checked, reviewed}, []string{"ad_check true", "ad_review true"}, []string{"unsure", "yes"}},
		"ad without a review": {profileClassifier{check: result(classifier.Yes, classifier.Bio)}, "decline",
			DecisionDecline, ReasonAdBio, []string{checked}, []string{"ad_check true"}, []string{"yes"}},
		"ad in no part": {profileClassifier{check: result(classifier.Yes, classifier.Text)}, "decline",
			DecisionApprove, ReasonVerified, []string{checked}, []string{"ad_check true"}, []string{"yes"}},
		"review finds nothing": {profileClassifier{check: unsure, review: result(classifier.No, "")}, "decline",
			DecisionApprove, ReasonVerified, []string{checked, reviewed}, []string{"ad_check true", "ad_review true"}, []string{"unsure", "no"}},
		"review is unsure": {profileClassifier{check: unsure, review: unsure}, "decline",
			DecisionApprove, ReasonVerified, []string{checked, reviewed}, []string{"ad_check true", "ad_review true"}, []string{"unsure", "unsure"}},
		"check fails": {profileClassifier{checkErr: failed}, "decline",
			DecisionApprove, ReasonVerified, []string{checked}, []string{"ad_check false"}, []string{"error"}},
		"review fails": {profileClassifier{check: unsure, reviewErr: failed}, "decline",
			DecisionApprove, ReasonVerified, []string{checked, reviewed}, []string{"ad_check true", "ad_review false"}, []string{"unsure", "error"}},
		"no AI service": {profileClassifier{check: unsure, reviewErr: classifier.ErrReviewDisabled}, "decline",
			DecisionApprove, ReasonVerified, []string{checked, reviewed}, []string{"ad_check true"}, []string{"unsure", "disabled"}},
	} {
		t.Run(name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				p := newProfileRuntime(t, &test.classifier, test.setting)
				reply := p.submit()
				p.answerProfile(profileReply)
				commitFlowWrite(t, p.db, p.write())
				rows := readGuardSessions(t, p.db)
				if len(rows) != 1 || rows[0].Decision != test.want || rows[0].Reason != test.reason {
					t.Fatalf("sessions = %+v, want %s for %s", rows, test.want, test.reason)
				}
				if test.want == DecisionApprove {
					p.send().Done(flowResult(telegram.OK, telegram.ReasonNone))
				} else {
					want, delay := `{"result":"queued"}`, 3*time.Second
					if test.want == DecisionDecline {
						want, delay = `{"result":"declined","ad_profile":true}`, 6*time.Second // It says what to change, too.
					}
					assertGuardJSON(t, takeRuntime(t, reply), http.StatusOK, want)
					// Until the answer goes out, another page may still submit or report.
					assertGuardJSON(t, takeRuntime(t, p.submit()), http.StatusOK, want)
					assertGuardJSON(t, takeRuntime(t, p.startGuardRequest("report", submitQuery, apiReportBody)),
						http.StatusOK, fmt.Sprintf(`{"result":%q}`, decisionResult(test.want)))
					passDisplay(t, p.runtimeHarness, delay)
					p.send().Done(flowResult(telegram.OK, telegram.ReasonNone))
				}
				commitFlowWrite(t, p.db, p.write())
				synctest.Wait()
				if test.want == DecisionApprove {
					assertGuardJSON(t, takeRuntime(t, reply), http.StatusOK, `{"result":"approved"}`)
				}
				recent, ok := recoveredRecent(t, p.runtimeHarness, Session{Chat: apiChat, User: apiUser}, p.clock.Now())
				if !ok || recent.Result != decisionResult(test.want) || !recent.DeclinedAt.IsZero() {
					t.Errorf("recent = %+v, want %s without a cooldown", recent, decisionResult(test.want))
				}
				if !slices.Equal(test.classifier.calls, test.calls) {
					t.Errorf("calls = %q, want %q", test.classifier.calls, test.calls)
				}
				if want := append([]string{"test true"}, test.reports...); !slices.Equal(p.reports, want) {
					t.Errorf("reports = %q, want %q", p.reports, want)
				}
				for i, outcome := range test.outcomes {
					name := metricLabel([]string{"yabot_guard_profile_checks_total", "yabot_guard_profile_reviews_total"}[i], "outcome", outcome)
					if n := p.metrics.GetOrCreateCounter(name).Get(); n != 1 {
						t.Errorf("%s = %d, want 1", name, n)
					}
				}
				if log := p.log.String(); strings.Contains(log, "Mika") || strings.Contains(log, profileBio) {
					t.Errorf("log contains the name or the bio: %s", log)
				}
			})
		})
	}
}

func TestProfileCheckIsOffByDefault(t *testing.T) {
	service := &profileClassifier{}
	for _, p := range []*profileRuntime{
		newProfileRuntime(t, service, "approve"),
		newProfileRuntime(t, nil, "decline"),
	} {
		p.submit()
		commitFlowWrite(t, p.db, p.write())
		p.approve()
	}
	if len(service.calls) != 0 {
		t.Errorf("calls = %q, want none", service.calls)
	}
}

func TestOnlyVerifiedApplicantsAreCheckedForAds(t *testing.T) {
	for outcome, want := range map[verifier.Outcome]string{
		verifier.Retry: `{"result":"retry","attempt":2}`, verifier.Fail: `{"result":"declined"}`} {
		service := &profileClassifier{}
		p := newProfileRuntime(t, service, "decline")
		p.outcome = outcome
		reply := p.submit()
		commitFlowWrite(t, p.db, p.write())
		assertGuardJSON(t, takeRuntime(t, reply), http.StatusOK, want)
		assertNoRuntimeEffects(t, p.runtimeHarness)
		if len(service.calls) != 0 {
			t.Errorf("calls = %q, want none", service.calls)
		}
	}
}

func TestProfileCheckUsesTheNameOfTheRequestIfTheLookupFails(t *testing.T) {
	service := &profileClassifier{check: classifier.Result{Ad: classifier.No, Model: "test"}}
	p := newProfileRuntime(t, service, "decline")
	p.submit()
	p.answerProfile("")
	commitFlowWrite(t, p.db, p.write())
	p.approve()
	if want := []string{"check||Mika Old|"}; !slices.Equal(service.calls, want) {
		t.Errorf("calls = %q, want %q", service.calls, want)
	}
}

func TestSlowProfileCheckApproves(t *testing.T) {
	// All of it has 8 seconds, of which the verification takes 2 and the lookup at most 5.
	for step, want := range map[string]time.Duration{"lookup": 7 * time.Second, "check": 8 * time.Second, "review": 8 * time.Second} {
		t.Run(step, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				service := &profileClassifier{hangs: step, check: classifier.Result{Ad: classifier.Unsure, Part: classifier.Name, Model: "test"},
					review: classifier.Result{Ad: classifier.No, Model: "test"}}
				p := newProfileRuntime(t, service, "decline")
				p.verify = func() { time.Sleep(2 * time.Second) }
				start := time.Now()
				p.submit()
				if step == "lookup" {
					p.send()
				} else {
					p.answerProfile(profileReply)
				}
				select {
				case write := <-p.writes:
					commitFlowWrite(t, p.db, write)
				case <-time.After(time.Minute):
					t.Fatal("no decision")
				}
				if took := time.Since(start); took != want {
					t.Errorf("decided after %v, want %v", took, want)
				}
				if rows := readGuardSessions(t, p.db); len(rows) != 1 || rows[0].Decision != DecisionApprove {
					t.Errorf("sessions = %+v, want an approval", rows)
				}
				p.approve()
				if slices.Contains(p.reports, "ad_check false") || slices.Contains(p.reports, "ad_review false") {
					t.Errorf("reports = %q, want no failure for a check that ran out of time", p.reports)
				}
			})
		})
	}
}

func TestProfileIsNotReviewedAfterAChange(t *testing.T) {
	for name, change := range map[string]func(*profileRuntime){
		"the applicant deletes their data":                   func(p *profileRuntime) { p.gate.Begin(apiUser)() },
		"the applicant deletes their data before the lookup": func(p *profileRuntime) { p.gate.Begin(apiUser)() },
		"the bot leaves": func(p *profileRuntime) { p.view.set(apiChat, chats.Removed) },
		"the owner turns the check off": func(p *profileRuntime) {
			patchRuntimeSettings(p.t, p.runtimeHarness, apiChat, "on_ad_profile", `"approve"`)
		},
	} {
		t.Run(name, func(t *testing.T) {
			service := &profileClassifier{check: classifier.Result{Ad: classifier.Unsure, Part: classifier.Name, Model: "test"}}
			p := newProfileRuntime(t, service, "decline")
			if name == "the applicant deletes their data before the lookup" {
				p.verify = func() { change(p) }
			} else {
				service.beforeReview = func() { change(p) }
			}
			p.submit()
			p.answerProfile(profileReply)
			commitFlowWrite(t, p.db, p.write())
			if rows := readGuardSessions(t, p.db); len(rows) != 1 || rows[0].Decision != DecisionApprove {
				t.Errorf("sessions = %+v, want an approval", rows)
			}
			p.approve()
			if len(service.calls) != 1 {
				t.Errorf("calls = %q, want only the check", service.calls)
			}
		})
	}
}

func TestProfileIsNotCheckedAfterTheBotLeft(t *testing.T) {
	service := &profileClassifier{}
	p := newProfileRuntime(t, service, "decline")
	p.verify = func() { p.view.set(apiChat, chats.Removed) }
	p.submit()
	commitFlowWrite(t, p.db, p.write())
	p.approve()
	if len(service.calls) != 0 {
		t.Errorf("calls = %q, want none", service.calls)
	}
}

func TestPanicInProfileCheckApproves(t *testing.T) {
	service := &profileClassifier{check: classifier.Result{Ad: classifier.Unsure, Part: classifier.Name, Model: "test"},
		beforeReview: func() { panic("injected") }}
	p := newProfileRuntime(t, service, "decline")
	p.submit()
	p.answerProfile(profileReply)
	commitFlowWrite(t, p.db, p.write())
	if rows := readGuardSessions(t, p.db); len(rows) != 1 || rows[0].Decision != DecisionApprove {
		t.Errorf("sessions = %+v, want an approval", rows)
	}
	p.approve()
	assertSubmitTicketsReturned(t, p.runtimeHarness, 8)
}
