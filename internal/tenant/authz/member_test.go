package authz_test

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"log/slog"
	"strings"
	"testing"
	"testing/synctest"
	"time"

	"github.com/VictoriaMetrics/metrics"

	"github.com/INKCR0W/yabot/internal/platform/sender"
	"github.com/INKCR0W/yabot/internal/platform/telegram"
	"github.com/INKCR0W/yabot/internal/tenant/authz"
	"github.com/INKCR0W/yabot/internal/tenant/chats"
)

type memberResult struct {
	member authz.Member
	err    error
}

func startMember(z *authz.Authz, ctx context.Context) <-chan memberResult {
	done := make(chan memberResult, 1)
	go func() {
		member, err := z.Member(ctx, userID, chatID)
		done <- memberResult{member, err}
	}()
	return done
}

func checkMember(t *testing.T, done <-chan memberResult, want authz.Member, wantErr error) {
	t.Helper()
	if got := receive(t, done); got.member != want || !errors.Is(got.err, wantErr) {
		t.Errorf("Member = (%+v, %v), want (%+v, %v)", got.member, got.err, want, wantErr)
	}
}

func assertMemberCounter(t *testing.T, set *metrics.Set, outcome string, want uint64) {
	t.Helper()
	assertCounter(t, set, fmt.Sprintf(`yabot_authz_member_checks_total{outcome=%q}`, outcome), want)
	for _, name := range set.ListMetricNames() {
		if strings.HasPrefix(name, "yabot_authz_owner_checks_total{") {
			t.Errorf("Member recorded an owner check metric: %s", name)
		}
	}
}

func assertMemberFailureLog(t *testing.T, log, level, outcome string) {
	t.Helper()
	if strings.Count(log, "\n") != 1 ||
		!strings.Contains(log, fmt.Sprintf(`"level":%q`, level)) ||
		!strings.Contains(log, `"msg":"member check failed"`) ||
		!strings.Contains(log, fmt.Sprintf(`"outcome":%q`, outcome)) || strings.Contains(log, `"user_id"`) {
		t.Errorf("Member log = %q, want one %s log with outcome %q and no user ID", log, level, outcome)
	}
}

func TestMemberMapsTelegramStatuses(t *testing.T) {
	for _, tt := range []struct {
		name    string
		body    string
		want    authz.Member
		outcome string
	}{
		{"creator", creatorBody(userID, true), authz.Member{Admin: true, CanBan: true, Present: true}, "admin"},
		{"administrator with ban permission", `{"ok":true,"result":{"status":"administrator","user":{"id":42},"can_restrict_members":true}}`, authz.Member{Admin: true, CanBan: true, Present: true}, "admin"},
		{"administrator without ban permission", administratorBody, authz.Member{Admin: true, Present: true}, "admin"},
		{"member", `{"ok":true,"result":{"status":"member","user":{"id":42}}}`, authz.Member{Present: true}, "member"},
		{"restricted present", `{"ok":true,"result":{"status":"restricted","user":{"id":42},"is_member":true}}`, authz.Member{Present: true}, "member"},
		{"restricted absent", `{"ok":true,"result":{"status":"restricted","user":{"id":42},"is_member":false}}`, authz.Member{}, "absent"},
		{"left", `{"ok":true,"result":{"status":"left","user":{"id":42}}}`, authz.Member{}, "absent"},
		{"kicked", `{"ok":true,"result":{"status":"kicked","user":{"id":42}}}`, authz.Member{}, "absent"},
	} {
		t.Run(tt.name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				f := newFixture(t)
				f.snapshots[chatID] = chats.ChatSnapshot{State: chats.Active, OwnerID: userID + 1}
				done := startMember(f.check, t.Context())
				if err := complete(t, f.request(t, chatID), userID, chatID, tt.body); err != nil {
					t.Fatal(err)
				}
				checkMember(t, done, tt.want, nil)
				assertMemberCounter(t, f.metrics, tt.outcome, 1)
				f.assertIdle(t)
				if f.logs.Len() != 0 {
					t.Errorf("successful Member logged %s", &f.logs)
				}
			})
		})
	}
}

func TestMemberTreatsMissingUserAsAbsent(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		f := newFixture(t)
		done := startMember(f.check, t.Context())
		err := complete(t, f.request(t, chatID), userID, chatID,
			`{"ok":false,"error_code":400,"description":"Bad Request: user not found"}`)
		want := telegram.Outcome{Class: telegram.Done, Reason: telegram.UserMissing}
		if got := telegram.Classify(err); got != want {
			t.Fatalf("sender error outcome = %+v, want %+v", got, want)
		}
		checkMember(t, done, authz.Member{}, nil)
		assertMemberCounter(t, f.metrics, "absent", 1)
		f.assertIdle(t)
		if f.logs.Len() != 0 {
			t.Errorf("missing user logged %s", &f.logs)
		}
	})
}

func TestMemberSenderFailures(t *testing.T) {
	for _, tt := range []struct {
		name    string
		result  sender.Result
		outcome string
		level   string
	}{
		{"retry", sender.Result{Outcome: telegram.Outcome{Class: telegram.Retry}}, "retry", "INFO"},
		{"expired", sender.DroppedResult(sender.Expired, nil), "expired", "INFO"},
		{"shutdown", sender.DroppedResult(sender.Shutdown, nil), "shutdown", "INFO"},
		{"busy", sender.DroppedResult(sender.Busy, nil), "busy", "INFO"},
		{"chat gone", sender.Result{Outcome: telegram.Outcome{Class: telegram.Done, Reason: telegram.ChatGone}}, "chat_gone", "INFO"},
		{"unexpected done", sender.Result{Outcome: telegram.Outcome{Class: telegram.Done, Reason: telegram.MessageGone}}, "fatal", "ERROR"},
		{"forbidden", sender.Result{Outcome: telegram.Outcome{Class: telegram.Forbidden}}, "forbidden", "INFO"},
		{"permission", sender.Result{Outcome: telegram.Outcome{Class: telegram.Permission}}, "permission", "INFO"},
		{"missing migration target", sender.Result{Outcome: telegram.Outcome{Class: telegram.Migrated}}, "fatal", "ERROR"},
		{"conflict", sender.Result{Outcome: telegram.Outcome{Class: telegram.Conflict}}, "conflict", "ERROR"},
		{"unauthorized", sender.Result{Outcome: telegram.Outcome{Class: telegram.Unauthorized}}, "unauthorized", "ERROR"},
		{"fatal", sender.Result{Outcome: telegram.Outcome{Class: telegram.Fatal}}, "fatal", "ERROR"},
		{"fatal attempt logged by sender", sender.Result{Outcome: telegram.Outcome{Class: telegram.Fatal}, Attempts: 1}, "fatal", "INFO"},
		{"unknown", sender.Result{Outcome: telegram.Outcome{Class: telegram.Unknown}}, "unknown", "ERROR"},
	} {
		t.Run(tt.name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				f := newFixture(t)
				done := startMember(f.check, t.Context())
				f.request(t, chatID).Done(tt.result)
				checkMember(t, done, authz.Member{}, authz.ErrUnavailable)
				assertMemberCounter(t, f.metrics, tt.outcome, 1)
				f.assertIdle(t)
				assertMemberFailureLog(t, f.logs.String(), tt.level, tt.outcome)
			})
		})
	}
}

func TestMemberRejectsMalformedTelegramResults(t *testing.T) {
	for _, tt := range []struct{ name, body string }{
		{"no result", `{"ok":true}`},
		{"null result", `{"ok":true,"result":null}`},
		{"missing status", `{"ok":true,"result":{"user":{"id":42}}}`},
		{"unknown status", `{"ok":true,"result":{"status":"future_status","user":{"id":42}}}`},
	} {
		t.Run(tt.name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				f := newFixture(t)
				done := startMember(f.check, t.Context())
				err := complete(t, f.request(t, chatID), userID, chatID, tt.body)
				if err != nil && telegram.Classify(err).Class != telegram.Fatal {
					t.Errorf("malformed response returned unexpected sender error: %v", err)
				}
				checkMember(t, done, authz.Member{}, authz.ErrUnavailable)
				assertMemberCounter(t, f.metrics, "fatal", 1)
				f.assertIdle(t)
				// The sender logs the failed attempt at Error.
				assertMemberFailureLog(t, f.logs.String(), "INFO", "fatal")
			})
		})
	}
}

func TestMemberEnqueueRejections(t *testing.T) {
	const private = "private enqueue error"
	for _, tt := range []struct {
		err     error
		outcome string
		level   string
	}{
		{sender.ErrBusy, "busy", "INFO"},
		{sender.ErrWouldMiss, "would_miss", "INFO"},
		{sender.ErrClosed, "shutdown", "INFO"},
		{errors.New(private), "enqueue_error", "ERROR"},
	} {
		t.Run(tt.outcome, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				var logs bytes.Buffer
				counters := metrics.NewSet()
				z := newAuthz(t, authz.Deps{
					Chats:    chatSnapshots{},
					Reporter: reporterFunc(func(id int64) { t.Errorf("unexpected stale owner report for %d", id) }),
					Sender:   senderFunc(func(sender.Request) error { return tt.err }),
					Log:      slog.New(slog.NewJSONHandler(&logs, nil)),
					Metrics:  counters,
				})
				checkMember(t, startMember(z, t.Context()), authz.Member{}, authz.ErrUnavailable)
				assertMemberCounter(t, counters, tt.outcome, 1)
				assertMemberFailureLog(t, logs.String(), tt.level, tt.outcome)
				if strings.Contains(logs.String(), private) {
					t.Errorf("Member log contains the raw enqueue error: %s", &logs)
				}
			})
		})
	}
}

func TestMemberReportsMigration(t *testing.T) {
	for _, tt := range []struct {
		name     string
		deadline bool
	}{
		{name: "while waiting"},
		{name: "after caller deadline", deadline: true},
	} {
		t.Run(tt.name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				f := newFixture(t)
				ctx := t.Context()
				if tt.deadline {
					var cancel context.CancelFunc
					ctx, cancel = context.WithTimeout(ctx, time.Second)
					defer cancel()
				}
				done := startMember(f.check, ctx)
				request := f.request(t, chatID)
				if tt.deadline {
					<-ctx.Done()
					checkMember(t, done, authz.Member{}, context.DeadlineExceeded)
					assertMemberCounter(t, f.metrics, "canceled", 1)
					assertMemberFailureLog(t, f.logs.String(), "INFO", "canceled")
					f.logs.Reset()
				}
				request.Done(sender.Result{Outcome: telegram.Outcome{Class: telegram.Migrated, MigrateTo: migratedChatID}})
				if !tt.deadline {
					checkMember(t, done, authz.Member{}, chats.ErrMembershipChanged)
				}
				f.assertMigration(t, migrationReport{chatID, migratedChatID})
				assertMemberCounter(t, f.metrics, "migrated", 1)
				assertMemberFailureLog(t, f.logs.String(), "INFO", "migrated")
			})
		})
	}
}

func TestMemberDoesNotShareOrCacheChecks(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		f := newFixture(t)
		first := startMember(f.check, t.Context())
		firstRequest := f.request(t, chatID)
		second := startMember(f.check, t.Context())
		secondRequest := f.request(t, chatID)
		// The first lookup finishes but its result is delivered after the second lookup.
		deliver := firstRequest.Done
		var held sender.Result
		firstRequest.Done = func(result sender.Result) { held = result }
		if err := complete(t, firstRequest, userID, chatID, creatorBody(userID, false)); err != nil {
			t.Fatal(err)
		}
		if err := complete(t, secondRequest, userID, chatID, administratorBody); err != nil {
			t.Fatal(err)
		}
		checkMember(t, second, authz.Member{Admin: true, Present: true}, nil)
		deliver(held)
		checkMember(t, first, authz.Member{Admin: true, CanBan: true, Present: true}, nil)

		third := startMember(f.check, t.Context())
		if err := complete(t, f.request(t, chatID), userID, chatID, `{"ok":true,"result":{"status":"left","user":{"id":42}}}`); err != nil {
			t.Fatal(err)
		}
		checkMember(t, third, authz.Member{}, nil)
		assertMemberCounter(t, f.metrics, "admin", 2)
		assertMemberCounter(t, f.metrics, "absent", 1)
		f.assertIdle(t)
	})
}
