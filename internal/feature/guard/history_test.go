package guard

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"slices"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/go-telegram/bot/models"

	"github.com/INKCR0W/yabot/internal/platform/dispatch"
	"github.com/INKCR0W/yabot/internal/platform/i18n"
	"github.com/INKCR0W/yabot/internal/platform/janitor"
	"github.com/INKCR0W/yabot/internal/platform/store"
	"github.com/INKCR0W/yabot/internal/platform/telegram"
	"github.com/INKCR0W/yabot/internal/tenant/contract"
	"github.com/INKCR0W/yabot/internal/tenant/settings"
	"github.com/INKCR0W/yabot/internal/verifier"
)

const day = 24 * time.Hour

func newHistoryRuntime(t *testing.T) (*runtimeHarness, *store.Store) {
	t.Helper()
	r, db := newPrivacyRuntime(t, nil)
	return r, db.Store
}

func historySession(chat, user int64, recvAt time.Time, reason Reason) Session {
	return Session{Chat: chat, User: user, QueryID: fmt.Sprintf("q%d", user), State: StateVerifying,
		RecvAt: recvAt, PresentBy: recvAt, Reason: reason}
}

func seedHistory(t *testing.T, db *store.Store, chat, user int64, result Result, reason Reason, recvAt, closedAt time.Time) {
	t.Helper()
	writeGuardOp(t, db, newSessionWrites(db).closeOp(historySession(chat, user, recvAt, reason), result, closedAt))
}

func historyUsers(t *testing.T, db *store.Store, chat int64) []int64 {
	t.Helper()
	rows, err := db.Read().QueryContext(t.Context(), `SELECT user_id FROM guard_history WHERE chat_id = ? ORDER BY user_id`, chat)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = rows.Close() }()
	var users []int64
	for rows.Next() {
		var user int64
		if err := rows.Scan(&user); err != nil {
			t.Fatal(err)
		}
		users = append(users, user)
	}
	if err := rows.Err(); err != nil {
		t.Fatal(err)
	}
	return users
}

func formatApplications(entries []contract.Application) []string {
	out := make([]string, 0, len(entries))
	for _, e := range entries {
		out = append(out, fmt.Sprintf("%d %s %s %d", e.UserID, e.Status, e.Reason, e.RequestedAt.UnixMilli()))
	}
	return out
}

func TestApplicationsPaging(t *testing.T) {
	r, db := newHistoryRuntime(t)
	const other = apiChat - 1
	now := r.clock.Now()
	at := func(d time.Duration) time.Time { return now.Add(-d) }
	ms := func(d time.Duration) int64 { return at(d).UnixMilli() }

	writeGuardOp(t, db, newSessionWrites(db).upsertOp(historySession(apiChat, 1, at(2*time.Minute), "")))
	writeGuardOp(t, db, newSessionWrites(db).upsertOp(historySession(apiChat, 2, at(time.Minute), ReasonDegraded)))
	writeGuardOp(t, db, newSessionWrites(db).upsertOp(historySession(other, 3, at(time.Minute), "")))
	seedHistory(t, db, apiChat, 10, ResultApproved, ReasonVerified, at(10*time.Minute), now)
	seedHistory(t, db, apiChat, 11, ResultDeclined, ReasonVerifyFailed, at(20*time.Minute), now)
	seedHistory(t, db, apiChat, 12, ResultChatClosed, ReasonTimeout, at(20*time.Minute), now)
	seedHistory(t, db, other, 15, ResultApproved, ReasonVerified, at(15*time.Minute), now)
	seedHistory(t, db, apiChat, 13, ResultBotLostRights, "", at(30*time.Minute), now)
	seedHistory(t, db, apiChat, 14, ResultMissed, "", at(40*time.Minute), now)

	page := func(before string, limit int) ([]string, string) {
		t.Helper()
		entries, next, err := r.g.Applications(t.Context(), apiChat, contract.ApplicationQuery{Before: before, Limit: limit})
		if err != nil {
			t.Fatalf("Applications(%q, %d) = %v", before, limit, err)
		}
		return formatApplications(entries), next
	}
	first, next := page("", 2)
	want := []string{
		fmt.Sprintf("2 verifying  %d", ms(time.Minute)),
		fmt.Sprintf("1 verifying  %d", ms(2*time.Minute)),
		fmt.Sprintf("10 approved verified %d", ms(10*time.Minute)),
		// Equal receive times fall back to the newer row first.
		fmt.Sprintf("12 failed chat_closed %d", ms(20*time.Minute)),
	}
	if !slices.Equal(first, want) {
		t.Fatalf("first page = %q, want %q", first, want)
	}
	second, last := page(next, 2)
	want = []string{
		fmt.Sprintf("11 declined verify_failed %d", ms(20*time.Minute)),
		fmt.Sprintf("13 failed bot_lost_rights %d", ms(30*time.Minute)),
	}
	if !slices.Equal(second, want) || last == "" {
		t.Fatalf("second page = %q, next %q, want %q", second, last, want)
	}
	third, end := page(last, 2)
	if want := []string{fmt.Sprintf("14 missed  %d", ms(40*time.Minute))}; !slices.Equal(third, want) || end != "" {
		t.Fatalf("third page = %q, next %q, want %q and no next", third, end, want)
	}
	// A page that ends exactly at the last row reports no next page.
	if exact, end := page(next, 3); len(exact) != 3 || end != "" {
		t.Fatalf("exact page = %q, next %q, want three rows and no next", exact, end)
	}
}

func TestApplicationsFilterByOutcome(t *testing.T) {
	r, db := newHistoryRuntime(t)
	now := r.clock.Now()
	at := func(minutes int) time.Time { return now.Add(-time.Duration(minutes) * time.Minute) }
	writeGuardOp(t, db, newSessionWrites(db).upsertOp(historySession(apiChat, 1, at(1), "")))
	for i, result := range []Result{ResultApproved, ResultDeclined, ResultQueued, ResultApproved, ResultDeclined, ResultChatClosed, ResultWithdrawn, ResultMissed} {
		seedHistory(t, db, apiChat, int64(10+i), result, "", at(10+i), now)
	}
	for _, tc := range []struct {
		filter contract.ApplicationFilter
		want   []int64
	}{
		{"", []int64{1, 10, 11, 12, 13, 14, 15, 16, 17}},
		{contract.ApprovedApplications, []int64{10, 13}},
		{contract.DeclinedApplications, []int64{11, 14}},
		{contract.MissedApplications, []int64{17}},
		{contract.OtherApplications, []int64{1, 12, 15, 16}},
	} {
		var got []int64
		for before := ""; ; {
			entries, next, err := r.g.Applications(t.Context(), apiChat, contract.ApplicationQuery{Filter: tc.filter, Before: before, Limit: 1})
			if err != nil {
				t.Fatal(err)
			}
			for _, entry := range entries {
				got = append(got, entry.UserID)
			}
			if before = next; next == "" {
				break
			}
		}
		if !slices.Equal(got, tc.want) {
			t.Errorf("filter %q lists %v, want %v", tc.filter, got, tc.want)
		}
	}
}

func TestApplicationsSearch(t *testing.T) {
	r, db := newHistoryRuntime(t)
	now := r.clock.Now()
	seed := func(user int64, name, username string, active bool) {
		s := historySession(apiChat, user, now.Add(-time.Duration(user%100)*time.Minute), "")
		s.Name, s.Username = name, username
		if active {
			writeGuardOp(t, db, newSessionWrites(db).upsertOp(s))
			return
		}
		writeGuardOp(t, db, newSessionWrites(db).closeOp(s, ResultDeclined, now))
	}
	seed(7001, "Mika Example", "", true)
	seed(7002, "小满", "mika_invented", false)
	seed(7003, "100%_sure", "", false)
	seed(7004, "", "", false) // Written before names were stored.
	seed(7005, "7004 fan", "", false)
	seed(7006, "at @mika", "", false)
	for _, tc := range []struct {
		search string
		filter contract.ApplicationFilter
		want   []int64
	}{
		{"mika", "", []int64{7001, 7002, 7006}},
		{" MIKA ", "", []int64{7001, 7002, 7006}},
		{"@mika", "", []int64{7002, 7006}},
		{"mika", contract.DeclinedApplications, []int64{7002, 7006}},
		{"mika", contract.OtherApplications, []int64{7001}},
		{"满", "", []int64{7002}},
		{"%", "", []int64{7003}},
		{"7004", "", []int64{7004, 7005}},
		{"+7004", "", nil},
		{"700", "", []int64{7005}},
		{"@", "", []int64{7006}},
		{"nobody", "", nil},
		{"  ", "", []int64{7001, 7002, 7003, 7004, 7005, 7006}},
	} {
		var got []int64
		for before := ""; ; {
			entries, next, err := r.g.Applications(t.Context(), apiChat, contract.ApplicationQuery{Filter: tc.filter, Search: tc.search, Before: before, Limit: 1})
			if err != nil {
				t.Fatal(err)
			}
			for _, entry := range entries {
				got = append(got, entry.UserID)
			}
			if before = next; next == "" {
				break
			}
		}
		if !slices.Equal(got, tc.want) {
			t.Errorf("search %q with filter %q lists %v, want %v", tc.search, tc.filter, got, tc.want)
		}
	}
}

func TestApplicationsTellWhetherATimedOutPageWasOpened(t *testing.T) {
	r, db := newHistoryRuntime(t)
	now := r.clock.Now()
	for i, tc := range []struct {
		result Result
		reason Reason
		opened bool
	}{
		{ResultDeclined, ReasonTimeout, false},
		{ResultDeclined, ReasonTimeout, true},
		{ResultQueued, ReasonTimeout, true},
		{ResultDeclined, ReasonCooldown, false},
		{ResultApproved, ReasonVerified, true},
	} {
		s := historySession(apiChat, int64(i+1), now.Add(-time.Duration(i)*time.Minute), tc.reason)
		s.Opened = tc.opened
		writeGuardOp(t, db, newSessionWrites(db).closeOp(s, tc.result, now))
	}
	entries, _, err := r.g.Applications(t.Context(), apiChat, contract.ApplicationQuery{Limit: 50})
	if err != nil {
		t.Fatal(err)
	}
	var got []string
	for _, entry := range entries {
		got = append(got, entry.Status+" "+entry.Reason)
	}
	want := []string{"declined timeout_unopened", "declined timeout_opened", "queued timeout_opened", "declined cooldown", "approved verified"}
	if !slices.Equal(got, want) {
		t.Errorf("applications = %q, want %q", got, want)
	}
}

func TestApplicationKeepsTheNameItWasMadeWith(t *testing.T) {
	var logs bytes.Buffer
	r, db := newPrivacyRuntime(t, func(d *Deps, _ *dispatch.Deps) { d.Log = slog.New(slog.NewTextHandler(&logs, nil)) })
	apply := func(update int64, first, last, username string) {
		receipt := r.router.Accept(&models.Update{ID: update, ChatJoinRequest: &models.ChatJoinRequest{
			Chat: models.Chat{ID: apiChat}, From: models.User{ID: apiUser, FirstName: first, LastName: last, Username: username},
			QueryID: fmt.Sprintf("name-%d", update), Date: int(r.clock.Now().Unix()),
		}}, r.clock.Now())
		assertApplicationsAck(t, receipt)
		r.send().Done(runtimeShutdownResult())
		r.flush(keyOf(apiChat, apiUser))
	}
	apply(1, "Dana", "Reyes", "invented_one")
	apply(2, "Renamed", "", "")
	entries, _, err := r.g.Applications(t.Context(), apiChat, contract.ApplicationQuery{Limit: 50})
	if err != nil || len(entries) != 2 {
		t.Fatalf("applications = %+v (%v), want the active and the superseded one", entries, err)
	}
	history, err := r.g.ApplicantHistory(t.Context(), apiChat, apiUser)
	if err != nil || !slices.Equal(history, entries) {
		t.Fatalf("applicant history = %+v (%v), want %+v", history, err, entries)
	}
	if entries[0].Name != "Renamed" || entries[0].Username != "" || entries[1].Name != "Dana Reyes" || entries[1].Username != "invented_one" {
		t.Fatalf("names = %+v, want each application's own", entries)
	}
	if got := readGuardSessions(t, db.Store); len(got) != 1 || got[0].Name != "Renamed" {
		t.Fatalf("sessions = %+v, want the new name", got)
	}
	r.onShard(keyOf(apiChat, apiUser), func(*dispatch.Shard) {
		r.g.observe(Session{Chat: apiChat, User: apiUser, Name: "Dana Reyes", Username: "invented_one"}, "test", slog.LevelInfo)
		for _, private := range []string{"Dana", "Reyes", "invented_one", "Renamed"} {
			if strings.Contains(logs.String(), private) {
				t.Errorf("log contains %q: %s", private, logs.String())
			}
		}
		if !strings.Contains(logs.String(), "guard event") {
			t.Error("nothing was logged")
		}
	})
}

func TestApplicationsCursorErrors(t *testing.T) {
	r, _ := newHistoryRuntime(t)
	for _, before := range []string{"x", "1", "1.", ".1", "1.0", "-1.5", "01.5", "+1.5", "1.05", "1.5.6", "1.5 ", "1_000.5", "9223372036854775808.1"} {
		if _, _, err := r.g.Applications(t.Context(), apiChat, contract.ApplicationQuery{Before: before, Limit: 50}); !errors.Is(err, contract.ErrInvalidCursor) {
			t.Errorf("cursor %q returned %v, want ErrInvalidCursor", before, err)
		}
	}
	if entries, next, err := r.g.Applications(t.Context(), apiChat, contract.ApplicationQuery{Before: "0.1", Limit: 50}); err != nil || len(entries) != 0 || next != "" {
		t.Errorf("smallest cursor returned %v, %q, %v", entries, next, err)
	}
}

func TestApplicationStatus(t *testing.T) {
	for _, tc := range []struct {
		result             Result
		reason             Reason
		status, wantReason string
	}{
		{ResultApproved, ReasonVerified, "approved", "verified"},
		{ResultDeclined, ReasonCooldown, "declined", "cooldown"},
		{ResultQueued, ReasonRaid, "queued", "raid"},
		{ResultMissed, "", "missed", ""},
		{ResultSuperseded, "", "superseded", ""},
		{ResultExpired, ReasonTimeout, "expired", "timeout"},
		{ResultWithdrawn, "", "withdrawn", ""},
		{ResultChatClosed, ReasonTimeout, "failed", "chat_closed"},
		{ResultBotLostRights, "", "failed", "bot_lost_rights"},
		{ResultError, ReasonVerifierError, "failed", "error"},
		{"unknown", ReasonVerified, "failed", "error"},
	} {
		if status, reason := applicationStatus(tc.result, tc.reason); status != tc.status || reason != tc.wantReason {
			t.Errorf("applicationStatus(%q, %q) = %q, %q, want %q, %q", tc.result, tc.reason, status, reason, tc.status, tc.wantReason)
		}
	}
}

func TestHistoryQueriesUseChatIndex(t *testing.T) {
	_, db := newHistoryRuntime(t)
	for _, tc := range []struct {
		query string
		args  []any
	}{
		{closedApplicationsSQL("", ""), []any{apiChat, 1, 1, 51}},
		{closedApplicationsSQL(contract.ApprovedApplications, ""), []any{apiChat, 1, 1, 51}},
		{closedApplicationsSQL(contract.DeclinedApplications, ""), []any{apiChat, 1, 1, 51}},
		{closedApplicationsSQL(contract.MissedApplications, ""), []any{apiChat, 1, 1, 51}},
		{closedApplicationsSQL(contract.OtherApplications, ""), []any{apiChat, 1, 1, 51}},
		{nextHistoryChatSQL, []any{apiChat}},
		{expireHistorySQL, []any{apiChat, 1, 1, 100}},
		{purgeChatHistorySQL, []any{apiChat, 500}},
	} {
		rows, err := db.Read().QueryContext(t.Context(), "EXPLAIN QUERY PLAN "+tc.query, tc.args...)
		if err != nil {
			t.Fatal(err)
		}
		var plan []string
		for rows.Next() {
			var id, parent, unused int
			var detail string
			if err := rows.Scan(&id, &parent, &unused, &detail); err != nil {
				t.Fatal(err)
			}
			plan = append(plan, detail)
		}
		if err := errors.Join(rows.Err(), rows.Close()); err != nil {
			t.Fatal(err)
		}
		joined := strings.Join(plan, "; ")
		if !strings.Contains(joined, "guard_history_chat_recv") || strings.Contains(joined, "TEMP B-TREE") {
			t.Errorf("plan for %q = %s, want the chat index without sorting", tc.query, joined)
		}
	}
	var dropped int
	if err := db.Read().QueryRowContext(t.Context(),
		`SELECT COUNT(*) FROM sqlite_master WHERE type = 'index' AND name = 'guard_history_chat_id'`).Scan(&dropped); err != nil || dropped != 0 {
		t.Errorf("old chat index count = %d (%v), want 0", dropped, err)
	}
}

func patchHistoryDays(t *testing.T, r *runtimeHarness, chat int64, days string) {
	t.Helper()
	registry := r.g.deps.Settings
	etag := registry.Render(chat, i18n.En).Specs[0].ETag
	ctx, cancel := context.WithTimeout(t.Context(), guardTestWait)
	defer cancel()
	if _, err := registry.Patch(ctx, "guard", chat, settings.Actor{}, map[string]json.RawMessage{
		"history_days": json.RawMessage(`"` + days + `"`),
	}, etag, func() bool { return true }); err != nil {
		t.Fatal(err)
	}
}

func sweepHistory(t *testing.T, sweep func(context.Context) (int, error)) int {
	t.Helper()
	ctx, cancel := context.WithTimeout(t.Context(), guardTestWait)
	defer cancel()
	total := 0
	for {
		n, err := sweep(ctx)
		total += n
		if !errors.Is(err, janitor.ErrBacklog) {
			if err != nil {
				t.Fatal(err)
			}
			return total
		}
	}
}

type historyJanitor map[string]struct {
	every time.Duration
	run   func(context.Context) (int, error)
}

func (j historyJanitor) Register(name string, every time.Duration, run func(context.Context) (int, error)) {
	j[name] = struct {
		every time.Duration
		run   func(context.Context) (int, error)
	}{every, run}
}

func TestHistorySweepPerChat(t *testing.T) {
	jobs := make(historyJanitor)
	r, privacyDB := newPrivacyRuntime(t, func(d *Deps, _ *dispatch.Deps) {
		d.Janitor = jobs
	})
	db := privacyDB.Store
	task, ok := jobs["guard_history"]
	if !ok || task.every != time.Hour {
		t.Fatalf("guard_history task = %v (registered %t), want an hourly task", task.every, ok)
	}
	const chatA, chatB, chatC = -301, -302, -303
	patchHistoryDays(t, r, chatA, "1")
	patchHistoryDays(t, r, chatC, "7")
	now := r.clock.Now()
	seed := func(chat, user int64, recvAge, closedAge time.Duration) {
		seedHistory(t, db, chat, user, ResultApproved, ReasonVerified, now.Add(-recvAge), now.Add(-closedAge))
	}
	seed(chatA, 1, 2*day, 2*day)
	seed(chatA, 2, 12*time.Hour, 12*time.Hour)
	seed(chatB, 3, 31*day, 31*day)
	seed(chatB, 4, 29*day, 29*day)
	seed(chatC, 5, 8*day, 8*day)
	seed(chatC, 6, 6*day, 6*day)
	// Received before the cutoff but closed after it.
	seed(chatC, 7, 7*day+time.Second, 7*day-time.Second)
	for user := int64(100); user < 350; user++ {
		seed(chatA, user, 3*day, 3*day)
	}

	sweep := task.run
	if got := sweepHistory(t, sweep); got != 253 {
		t.Fatalf("sweep deleted %d rows, want 253", got)
	}
	for chat, want := range map[int64][]int64{chatA: {2}, chatB: {4}, chatC: {6, 7}} {
		if got := historyUsers(t, db, chat); !slices.Equal(got, want) {
			t.Errorf("chat %d keeps users %v, want %v", chat, got, want)
		}
	}
	if got := r.g.RetentionDays(chatB); got != 30 {
		t.Errorf("default retention = %d days, want 30", got)
	}

	patchHistoryDays(t, r, chatB, "3")
	if got := sweepHistory(t, sweep); got != 1 {
		t.Fatalf("sweep after shortening deleted %d rows, want 1", got)
	}
	if got := historyUsers(t, db, chatB); len(got) != 0 {
		t.Errorf("chat %d keeps users %v after shortening retention", chatB, got)
	}
}

func newSweepRuntime(t *testing.T, now func(func() time.Time) func() time.Time) (*runtimeHarness, *store.Store, func(context.Context) (int, error)) {
	t.Helper()
	jobs := make(historyJanitor)
	r, db := newPrivacyRuntime(t, func(d *Deps, _ *dispatch.Deps) {
		d.Janitor = jobs
		if now != nil {
			d.Now = now(d.Now)
		}
	})
	return r, db.Store, jobs["guard_history"].run
}

func TestHistorySweepResumesAcrossRuns(t *testing.T) {
	var calls atomic.Int64
	// Every clock reading advances 2ms, so one run looks at two chats before the budget runs out.
	r, db, sweep := newSweepRuntime(t, func(now func() time.Time) func() time.Time {
		return func() time.Time { return now().Add(time.Duration(calls.Add(1)) * 2 * time.Millisecond) }
	})
	now := r.clock.Now()
	const first, chats = -1000, 10
	for i := range int64(chats - 1) {
		seedHistory(t, db, first+i, 1, ResultApproved, "", now.Add(-day), now.Add(-day))
	}
	last := int64(first + chats - 1)
	seedHistory(t, db, last, 2, ResultApproved, "", now.Add(-31*day), now.Add(-31*day))

	runs := 0
	for ; runs < 50; runs++ {
		n, err := sweep(t.Context())
		if err == nil {
			break
		}
		if !errors.Is(err, janitor.ErrBacklog) {
			t.Fatal(err)
		}
		if runs == 0 && n != 0 {
			t.Fatalf("first run deleted %d rows, want 0", n)
		}
	}
	if runs < 2 || runs == 50 {
		t.Fatalf("sweep finished after %d backlogged runs, want a few", runs)
	}
	if got := historyUsers(t, db, last); len(got) != 0 {
		t.Errorf("last chat keeps users %v, want none", got)
	}
}

func TestHistorySweepRowLimit(t *testing.T) {
	r, db, sweep := newSweepRuntime(t, nil)
	now := r.clock.Now()
	for _, chat := range []int64{-501, -502} {
		for user := range int64(150) {
			seedHistory(t, db, chat, user+1, ResultApproved, "", now.Add(-31*day), now.Add(-31*day))
		}
	}
	ctx, cancel := context.WithTimeout(t.Context(), guardTestWait)
	defer cancel()
	if n, err := sweep(ctx); n != janitor.SweepRows || !errors.Is(err, janitor.ErrBacklog) {
		t.Fatalf("first run = %d, %v, want %d rows and ErrBacklog", n, err, janitor.SweepRows)
	}
	if got := sweepHistory(t, sweep); got != 100 {
		t.Fatalf("later runs deleted %d rows, want 100", got)
	}
}

func TestHistorySweepCutoffBoundary(t *testing.T) {
	r, db, sweep := newSweepRuntime(t, nil)
	now := r.clock.Now()
	cutoff := now.Add(-30 * day)
	seedHistory(t, db, apiChat, 1, ResultApproved, "", cutoff, cutoff)
	seedHistory(t, db, apiChat, 2, ResultApproved, "", cutoff.Add(-time.Millisecond), cutoff.Add(-time.Millisecond))
	seedHistory(t, db, apiChat, 4, ResultApproved, "", cutoff.Add(-time.Millisecond), cutoff)
	writeGuardOp(t, db, newSessionWrites(db).upsertOp(historySession(apiChat, 3, now.Add(-40*day), "")))
	if got := sweepHistory(t, sweep); got != 1 {
		t.Fatalf("sweep deleted %d rows, want 1", got)
	}
	if got := historyUsers(t, db, apiChat); !slices.Equal(got, []int64{1, 4}) {
		t.Errorf("kept users %v, want the rows received or closed at the cutoff", got)
	}
	var sessions int
	if err := db.Read().QueryRowContext(t.Context(), `SELECT COUNT(*) FROM guard_sessions WHERE chat_id = ?`, apiChat).Scan(&sessions); err != nil || sessions != 1 {
		t.Errorf("active sessions = %d (%v), want 1", sessions, err)
	}
}

func TestApplicantsMatchesActiveAndClosedApplicationsOfTheChat(t *testing.T) {
	r, db := newHistoryRuntime(t)
	const other = apiChat - 1
	now := r.clock.Now()
	writeGuardOp(t, db, newSessionWrites(db).upsertOp(historySession(apiChat, 1, now, "")))
	writeGuardOp(t, db, newSessionWrites(db).upsertOp(historySession(other, 2, now, "")))
	seedHistory(t, db, apiChat, 3, ResultApproved, ReasonVerified, now, now)
	seedHistory(t, db, apiChat, 3, ResultDeclined, ReasonVerifyFailed, now, now)
	seedHistory(t, db, other, 4, ResultApproved, ReasonVerified, now, now)
	writeGuardOp(t, db, newSessionWrites(db).upsertOp(historySession(apiChat, 5, now, "")))
	seedHistory(t, db, apiChat, 5, ResultExpired, ReasonTimeout, now, now)

	got, err := r.g.Applicants(t.Context(), apiChat, []int64{1, 2, 3, 4, 5, 6})
	if err != nil {
		t.Fatal(err)
	}
	slices.Sort(got)
	if want := []int64{1, 3, 5}; !slices.Equal(got, want) {
		t.Errorf("Applicants = %v, want %v", got, want)
	}
	if got, err := r.g.Applicants(t.Context(), apiChat, nil); err != nil || len(got) != 0 {
		t.Errorf("Applicants without IDs = %v, %v", got, err)
	}
}

func TestApplicantsQueryUsesUserAndSessionKeys(t *testing.T) {
	_, db := newHistoryRuntime(t)
	args := []any{apiChat}
	for id := range 20 {
		args = append(args, id+1)
	}
	args = append(append(args, args[1:]...), apiChat)
	rows, err := db.Read().QueryContext(t.Context(), "EXPLAIN QUERY PLAN "+applicantsSQL(20), args...)
	if err != nil {
		t.Fatal(err)
	}
	var plan []string
	for rows.Next() {
		var id, parent, unused int
		var detail string
		if err := rows.Scan(&id, &parent, &unused, &detail); err != nil {
			t.Fatal(err)
		}
		plan = append(plan, detail)
	}
	if err := errors.Join(rows.Err(), rows.Close()); err != nil {
		t.Fatal(err)
	}
	joined := strings.Join(plan, "; ")
	if !strings.Contains(joined, "guard_history USING INDEX guard_history_user_id") ||
		!strings.Contains(joined, "guard_sessions USING COVERING INDEX sqlite_autoindex_guard_sessions_1") || strings.Contains(joined, "SCAN") {
		t.Errorf("plan = %s, want the session key and the history user index without scans", joined)
	}
}

func assertClientError(t *testing.T, r *runtimeHarness, chat int64, status, want string) {
	t.Helper()
	entries, _, err := r.g.Applications(t.Context(), chat, contract.ApplicationQuery{Limit: 50})
	if err != nil {
		t.Fatal(err)
	}
	var closed []contract.Application
	for _, entry := range entries {
		if entry.Status != statusVerifying {
			closed = append(closed, entry)
		}
	}
	if len(closed) != 1 || closed[0].Status != status || closed[0].ClientError != want {
		t.Fatalf("closed applications = %+v, want one %s with client error %q", closed, status, want)
	}
}

func TestApplicationsReportTheClientErrorThatDecided(t *testing.T) {
	const wrongAttempt = `{"attempt":2,"code":"600010","phase":"challenge"}`
	for _, tc := range []struct {
		name, endpoint, body, onClientFail, late string
		supersede                                bool
		status, want                             string
	}{
		{"turnstile code", "report", apiReportBody, "decline", `{"attempt":1,"code":"load_error","phase":"load"}`, false, "declined", "600010"},
		{"unknown code", "report", `{"attempt":1,"code":"raw-client-text","phase":"load"}`, "queue", "", false, "queued", "other"},
		{"superseded after a report", "report", apiReportBody, "decline", "", true, "superseded", "600010"},
		{"superseded before any report", "", "", "decline", "", true, "superseded", ""},
		{"late report after a failed check", "submit", apiSubmitBody, "decline", apiReportBody, false, "declined", ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			p := newPrivateRuntime(t, func(d *Deps) {
				d.Verifiers = guardVerifierRegistry(t, apiVerifier{check: func(context.Context, verifier.CheckInput) (verifier.Outcome, error) {
					return verifier.Fail, nil
				}})
			})
			patchRuntimeSettings(t, p.runtimeHarness, apiChat, "on_client_fail", `"`+tc.onClientFail+`"`)
			receipt := p.accept(apiChat, apiUser, 1, apiQuery)
			p.db.awaitCommit(t)
			assertApplicationsAck(t, receipt)
			p.send().Done(flowResult(telegram.OK, telegram.ReasonNone))
			p.db.awaitCommit(t)
			assertGuardError(t, p.guardRoundTrip("report", apiQuery, p.clock.Now(), wrongAttempt), 409, "conflict")

			if tc.endpoint != "" {
				response := p.startGuardRequest(tc.endpoint, apiQuery, tc.body)
				p.db.awaitCommit(t)
				if got := takeRuntime(t, response); got.Code != 200 {
					t.Fatalf("%s = %d %s", tc.endpoint, got.Code, got.Body)
				}
				if got := readGuardSessions(t, p.db.Store); len(got) != 1 || got[0].State != StateDeciding || got[0].ClientError != tc.want {
					t.Fatalf("stored decision = %+v, want client error %q", got, tc.want)
				}
			}
			if tc.late != "" {
				if got := p.guardRoundTrip("report", apiQuery, p.clock.Now(), tc.late); got.Code != 200 {
					t.Fatalf("late report = %d %s", got.Code, got.Body)
				}
			}
			if tc.supersede {
				next := p.accept(apiChat, apiUser, 2, "next-query")
				p.db.awaitCommit(t)
				assertApplicationsAck(t, next)
				p.send().Done(runtimeShutdownResult())
				if got := readGuardSessions(t, p.db.Store); len(got) != 1 || got[0].ClientError != "" {
					t.Fatalf("new session = %+v, want no client error", got)
				}
			} else {
				passDisplayDelay(t, p.runtimeHarness)
				p.send().Done(flowResult(telegram.OK, telegram.ReasonNone))
				p.db.awaitCommit(t)
			}
			assertClientError(t, p.runtimeHarness, apiChat, tc.status, tc.want)
		})
	}
}

func TestPrivateQueueKeepsTheClientError(t *testing.T) {
	p := newPrivateRuntime(t, nil)
	patchRuntimeSettings(t, p.runtimeHarness, apiChat, "on_client_fail", `"queue"`)
	ticket := p.presentPrivate(t)
	report := p.startRequest("report", apiUser, `{"attempt":1,"code":"widget_timeout","phase":"load","ticket":"`+ticket+`"}`)
	p.db.awaitCommit(t)
	assertGuardJSON(t, takeRuntime(t, report), 200, `{"result":"queued"}`)
	assertClientError(t, p.runtimeHarness, apiChat, "queued", "widget_timeout")
}

func TestApplicantHistoryListsOneApplicantInTheChat(t *testing.T) {
	r, db := newHistoryRuntime(t)
	const other = apiChat - 1
	now := r.clock.Now()
	seedHistory(t, db, apiChat, 5, ResultDeclined, ReasonTimeout, now.Add(-2*time.Hour), now.Add(-2*time.Hour))
	seedHistory(t, db, apiChat, 5, ResultApproved, ReasonVerified, now.Add(-time.Hour), now.Add(-time.Hour))
	seedHistory(t, db, apiChat, 6, ResultApproved, ReasonVerified, now, now)
	seedHistory(t, db, other, 5, ResultApproved, ReasonVerified, now, now)
	writeGuardOp(t, db, newSessionWrites(db).upsertOp(historySession(apiChat, 5, now, "")))
	writeGuardOp(t, db, newSessionWrites(db).upsertOp(historySession(other, 8, now, "")))

	got, err := r.g.ApplicantHistory(t.Context(), apiChat, 5)
	if err != nil {
		t.Fatal(err)
	}
	want := []contract.Application{
		{UserID: 5, Status: statusVerifying, RequestedAt: now.UTC(), Mode: "query"},
		{UserID: 5, Status: "approved", Reason: "verified", RequestedAt: now.Add(-time.Hour).UTC(), Mode: "query"},
		{UserID: 5, Status: "declined", Reason: contract.TimeoutUnopened, RequestedAt: now.Add(-2 * time.Hour).UTC(), Mode: "query"},
	}
	if !slices.EqualFunc(got, want, func(a, b contract.Application) bool { return a == b }) {
		t.Errorf("ApplicantHistory = %+v, want the active application, then closed ones newest first, of this chat only: %+v", got, want)
	}
	// 4 sorts before an applicant with an active application and 8 applied only to the other chat.
	for _, user := range []int64{4, 7, 8} {
		if got, err := r.g.ApplicantHistory(t.Context(), apiChat, user); err != nil || len(got) != 0 {
			t.Errorf("ApplicantHistory(%d) without applications in the chat = %v, %v", user, got, err)
		}
	}
}

func TestApplicantHistoryQueriesUseUserAndSessionKeys(t *testing.T) {
	_, db := newHistoryRuntime(t)
	var plan []string
	for _, q := range []struct {
		sql  string
		args []any
	}{
		{applicantSessionSQL, []any{apiChat, 5}},
		{applicantHistorySQL, []any{5, apiChat, applicantHistoryLimit}},
	} {
		rows, err := db.Read().QueryContext(t.Context(), "EXPLAIN QUERY PLAN "+q.sql, q.args...)
		if err != nil {
			t.Fatal(err)
		}
		for rows.Next() {
			var id, parent, unused int
			var detail string
			if err := rows.Scan(&id, &parent, &unused, &detail); err != nil {
				t.Fatal(err)
			}
			plan = append(plan, detail)
		}
		if err := errors.Join(rows.Err(), rows.Close()); err != nil {
			t.Fatal(err)
		}
	}
	joined := strings.Join(plan, "; ")
	if !strings.Contains(joined, "guard_history USING INDEX guard_history_user_id") ||
		!strings.Contains(joined, "guard_sessions USING INDEX sqlite_autoindex_guard_sessions_1") || strings.Contains(joined, "SCAN") {
		t.Errorf("plan = %s, want the session key and the history user index without scans", joined)
	}
}

func TestApplicantHistoryKeepsTheNewestWithinTheLimit(t *testing.T) {
	r, db := newHistoryRuntime(t)
	now := r.clock.Now()
	oldest := now.Add(-time.Duration(applicantHistoryLimit+1) * time.Minute)
	for i := range applicantHistoryLimit + 1 {
		at := oldest.Add(time.Duration(i) * time.Minute)
		seedHistory(t, db, apiChat, 5, ResultDeclined, ReasonTimeout, at, at)
	}
	got, err := r.g.ApplicantHistory(t.Context(), apiChat, 5)
	if err != nil {
		t.Fatal(err)
	}
	if len(got) != applicantHistoryLimit || !got[len(got)-1].RequestedAt.Equal(oldest.Add(time.Minute)) {
		t.Fatalf("without an active application: %d records ending at %v, want the newest %d", len(got), got[len(got)-1].RequestedAt, applicantHistoryLimit)
	}
	writeGuardOp(t, db, newSessionWrites(db).upsertOp(historySession(apiChat, 5, now, "")))
	got, err = r.g.ApplicantHistory(t.Context(), apiChat, 5)
	if err != nil {
		t.Fatal(err)
	}
	if len(got) != applicantHistoryLimit || got[0].Status != statusVerifying || !got[len(got)-1].RequestedAt.Equal(oldest.Add(2*time.Minute)) {
		t.Errorf("with an active application: %d records, first %q, last %v; want %d including the active one first",
			len(got), got[0].Status, got[len(got)-1].RequestedAt, applicantHistoryLimit)
	}
}
