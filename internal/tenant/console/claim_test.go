package console

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"path"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/go-telegram/bot/models"

	"github.com/INKCR0W/yabot/internal/tenant/chats"
)

const (
	claimURL        = detailPath + "/claim"
	otherClaimURL   = "/api/v1/chats/-8/claim"
	missingClaimURL = "/api/v1/chats/-999/claim"
)

func TestClaimRequiresAuthenticationBeforeSpendingUserQuota(t *testing.T) {
	f, view := newClaimFixture(t, nil)
	valid := signedAuthorization(otherUserID, "en", f.now)
	invalid := strings.Replace(valid, "start_param=c-1001234567890", "start_param=c-7", 1)
	if valid == invalid {
		t.Fatal("authorization was not tampered with")
	}
	assertResponse(t, f.write(t, http.MethodPost, claimURL, `{}`, "", invalid), http.StatusUnauthorized,
		errorJSON("unauthorized", "Authentication failed."))
	if view.stateReads != 0 || view.tokenCalls != 0 || view.ownerWrites != 0 || f.enqueues.Load() != 0 {
		t.Fatal("unauthenticated claim reached a tenant dependency")
	}
	if w := f.write(t, http.MethodPost, claimURL, `{}`, "", valid); w.Code != http.StatusOK || f.telegramCalls.Load() != 1 {
		t.Fatalf("authenticated claim response = %d %s, Telegram calls = %d", w.Code, w.Body, f.telegramCalls.Load())
	}
}

func TestClaimRejectsMalformedRequest(t *testing.T) {
	for _, tc := range []struct{ name, url, body string }{
		{"invalid chat ID", "/api/v1/chats/bad/claim", `{}`},
		{"overflowing chat ID", "/api/v1/chats/9223372036854775808/claim", `{}`},
		{"missing body", claimURL, ""},
		{"null", claimURL, `null`},
		{"array", claimURL, `[]`},
		{"scalar", claimURL, `42`},
		{"unknown field", claimURL, `{"unknown":true}`},
		{"malformed JSON", claimURL, `{`},
		{"trailing value", claimURL, `{} {}`},
		{"body too large", claimURL, `{}` + strings.Repeat(" ", 64<<10)},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f, view := newClaimFixture(t, nil)
			w := f.write(t, http.MethodPost, tc.url, tc.body, "", signedAuthorization(ownerID, "zh-Hans", f.now))
			assertResponse(t, w, http.StatusBadRequest, errorJSON("bad_request", "请求格式无效。"))
			if view.stateReads != 0 || view.tokenCalls != 0 || view.ownerWrites != 0 || f.enqueues.Load() != 0 {
				t.Fatal("malformed claim reached a tenant dependency")
			}
			f.assertClaimOutcome(t, "bad_request", 1)
		})
	}
}

func TestClaimHidesUnavailableChats(t *testing.T) {
	for _, tc := range []struct {
		name, url string
		kind      models.ChatType
		state     chats.ChatState
	}{
		{"missing", missingClaimURL, models.ChatTypeSupergroup, chats.Active},
		{"removed", otherClaimURL, models.ChatTypeSupergroup, chats.Removed},
		{"channel", otherClaimURL, models.ChatTypeChannel, chats.Active},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f, view := newClaimFixture(t, nil)
			view.fixtureChats[1].Type, view.fixtureChats[1].State = tc.kind, tc.state
			for userID := int64(1); userID <= 11; userID++ {
				assertResponse(t, f.claim(t, userID, tc.url), http.StatusForbidden, errorJSON("forbidden", "Access denied."))
			}
			if view.stateReads != 11 || view.tokenCalls != 0 || view.ownerWrites != 0 || f.enqueues.Load() != 0 {
				t.Fatal("unavailable chat reached beyond the snapshot check")
			}
			f.assertClaimOutcome(t, "chat_forbidden", 11)
		})
	}
}

func TestClaimUserLimitRunsBeforeValidationAndChatLookup(t *testing.T) {
	f, view := newClaimFixture(t, nil)
	assertResponse(t, f.claim(t, ownerID, missingClaimURL), http.StatusForbidden, errorJSON("forbidden", "Access denied."))
	assertResponse(t, f.claim(t, ownerID, "/api/v1/chats/bad/claim"), http.StatusTooManyRequests,
		errorJSON("rate_limited", "Too many requests."))
	f.now = f.now.Add(time.Minute - time.Second)
	assertResponse(t, f.claim(t, ownerID, claimURL), http.StatusTooManyRequests,
		errorJSON("rate_limited", "Too many requests."))
	if view.stateReads != 1 || view.tokenCalls != 0 || view.ownerWrites != 0 || f.enqueues.Load() != 0 {
		t.Fatal("user quota rejection reached a tenant dependency")
	}
	f.assertClaimOutcome(t, "user_rate_limited", 2)
	logs := f.assertBusinessLogs(t, "console request failed", "console request failed", "console request failed")
	for _, entry := range logs[1:] {
		if string(entry["level"]) != `"INFO"` || string(entry["code"]) != `"rate_limited"` ||
			string(entry["user_id"]) != strconv.FormatInt(ownerID, 10) {
			t.Errorf("user quota rejection log = %v", entry)
		}
	}
	f.now = f.now.Add(time.Second)
	if w := f.claim(t, ownerID, claimURL); w.Code != http.StatusOK || f.telegramCalls.Load() != 1 {
		t.Fatalf("claim at one minute = %d %s, Telegram calls = %d", w.Code, w.Body, f.telegramCalls.Load())
	}
}

func TestClaimQuotasRefillAcrossMinuteBoundary(t *testing.T) {
	for _, tc := range []struct {
		name       string
		secondUser int64
		secondURL  string
	}{
		{name: "same user and different chat", secondUser: otherUserID, secondURL: otherClaimURL},
		{name: "different user and same chat", secondUser: ownerID, secondURL: claimURL},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f, view := newClaimFixture(t, func(r *http.Request) (*http.Response, error) {
				return claimMemberResponse(r, "creator")
			})
			f.now = f.now.Add(59 * time.Second)
			if w := f.claim(t, otherUserID, claimURL); w.Code != http.StatusOK {
				t.Fatalf("claim at 59 seconds = %d %s, want 200", w.Code, w.Body)
			}
			f.now = f.now.Add(2 * time.Second)
			if w := f.claim(t, tc.secondUser, tc.secondURL); w.Code != http.StatusOK {
				t.Fatalf("claim at 61 seconds = %d %s, want 200", w.Code, w.Body)
			}
			if calls := f.telegramCalls.Load(); calls != 2 || view.ownerWrites != 2 {
				t.Fatalf("Telegram calls = %d, owner writes = %d, want two each", calls, view.ownerWrites)
			}
		})
	}
}

func TestClaimUnconfirmedChatLimitCapsTelegramChecks(t *testing.T) {
	f, view := newClaimFixture(t, func(r *http.Request) (*http.Response, error) {
		return claimMemberResponse(r, "member")
	})
	for userID := int64(1); userID <= 10; userID++ {
		assertResponse(t, f.claim(t, userID, claimURL), http.StatusForbidden, errorJSON("forbidden", "Access denied."))
	}
	assertResponse(t, f.claim(t, 11, claimURL), http.StatusTooManyRequests, errorJSON("rate_limited", "Too many requests."))
	f.now = f.now.Add(time.Minute - time.Second)
	assertResponse(t, f.claim(t, 12, claimURL), http.StatusTooManyRequests, errorJSON("rate_limited", "Too many requests."))
	if view.tokenCalls != 10 || view.ownerWrites != 0 || f.enqueues.Load() != 10 || f.telegramCalls.Load() != 10 {
		t.Fatal("chat request quota did not cap token requests and Telegram checks at ten")
	}
	f.assertClaimOutcome(t, "chat_request_rate_limited", 2)
	assertResponse(t, f.claim(t, 13, otherClaimURL), http.StatusForbidden, errorJSON("forbidden", "Access denied."))
	f.now = f.now.Add(time.Second)
	assertResponse(t, f.claim(t, 14, claimURL), http.StatusForbidden, errorJSON("forbidden", "Access denied."))
	if f.telegramCalls.Load() != 12 {
		t.Fatalf("Telegram calls after different chat and next minute = %d, want 12", f.telegramCalls.Load())
	}
}

func TestClaimCommitLimitStartsAfterCreatorCheckAndSurvivesFailedWrite(t *testing.T) {
	status := "member"
	f, view := newClaimFixture(t, func(r *http.Request) (*http.Response, error) {
		return claimMemberResponse(r, status)
	})
	assertResponse(t, f.claim(t, ownerID, claimURL), http.StatusForbidden, errorJSON("forbidden", "Access denied."))
	status = "creator"
	view.setOwnerError = chats.ErrBusy
	assertResponse(t, f.claim(t, otherUserID, claimURL), http.StatusServiceUnavailable, errorJSON("busy", "The server is busy. Try again later."))
	view.setOwnerError = nil
	assertResponse(t, f.claim(t, 85, claimURL), http.StatusTooManyRequests, errorJSON("rate_limited", "Too many requests."))
	status = "member"
	assertResponse(t, f.claim(t, 86, claimURL), http.StatusForbidden, errorJSON("forbidden", "Access denied."))
	status = "creator"
	f.now = f.now.Add(time.Minute - time.Second)
	assertResponse(t, f.claim(t, 87, claimURL), http.StatusTooManyRequests, errorJSON("rate_limited", "Too many requests."))
	if view.fixtureChats[0].OwnerID != ownerID || view.ownerWrites != 1 || f.telegramCalls.Load() != 5 {
		t.Fatalf("limited claims wrote ownership or skipped live checks: owner = %d, writes = %d, Telegram calls = %d",
			view.fixtureChats[0].OwnerID, view.ownerWrites, f.telegramCalls.Load())
	}
	f.assertClaimOutcome(t, "chat_submission_rate_limited", 2)
	if w := f.claim(t, 88, otherClaimURL); w.Code != http.StatusOK {
		t.Fatalf("different chat claim = %d %s", w.Code, w.Body)
	}
	f.now = f.now.Add(time.Second)
	if w := f.claim(t, 89, claimURL); w.Code != http.StatusOK || view.fixtureChats[0].OwnerID != 89 || f.telegramCalls.Load() != 7 {
		t.Fatalf("claim at one minute = %d %s, owner = %d, Telegram calls = %d",
			w.Code, w.Body, view.fixtureChats[0].OwnerID, f.telegramCalls.Load())
	}
}

func TestClaimFailureLeavesOwnerUnchanged(t *testing.T) {
	for _, tc := range []struct {
		name, memberStatus, outcome string
		transportError              error
		tokenError                  error
		writeError                  error
		wantStatus                  int
		wantResponse                string
		wantQueries, writes         int
	}{
		{name: "recorded owner is not creator", memberStatus: "member", outcome: "not_creator", wantStatus: http.StatusForbidden,
			wantResponse: errorJSON("forbidden", "Access denied."), wantQueries: 1},
		{name: "Telegram unavailable", transportError: errors.New("Telegram unreachable"), outcome: "confirmation_failed", wantStatus: http.StatusServiceUnavailable,
			wantResponse: errorJSON("busy", "The server is busy. Try again later."), wantQueries: 1},
		{name: "token unavailable", tokenError: chats.ErrBusy, outcome: "token_failed", wantStatus: http.StatusServiceUnavailable,
			wantResponse: errorJSON("busy", "The server is busy. Try again later.")},
		{name: "owner write forbidden", memberStatus: "creator", writeError: chats.ErrForbidden, outcome: "set_owner_failed", wantStatus: http.StatusForbidden,
			wantResponse: errorJSON("forbidden", "Access denied."), wantQueries: 1, writes: 1},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f, view := newClaimFixture(t, func(r *http.Request) (*http.Response, error) {
				if tc.transportError != nil {
					return nil, tc.transportError
				}
				return claimMemberResponse(r, tc.memberStatus)
			})
			view.tokenError, view.setOwnerError = tc.tokenError, tc.writeError
			assertResponse(t, f.claim(t, ownerID, claimURL), tc.wantStatus, tc.wantResponse)
			if view.fixtureChats[0].OwnerID != ownerID || view.ownerWrites != tc.writes || view.tokenCalls != 1 ||
				f.enqueues.Load() != int64(tc.wantQueries) || f.telegramCalls.Load() != int64(tc.wantQueries) {
				t.Fatalf("owner = %d, writes = %d, token calls = %d, enqueue calls = %d, Telegram calls = %d",
					view.fixtureChats[0].OwnerID, view.ownerWrites, view.tokenCalls, f.enqueues.Load(), f.telegramCalls.Load())
			}
			f.assertClaimOutcome(t, tc.outcome, 1)
		})
	}
}

func TestClaimPublishesOwnerBeforeReturningChatView(t *testing.T) {
	for _, state := range []chats.ChatState{chats.Active, chats.Degraded, chats.Onboarding} {
		t.Run(string(state), func(t *testing.T) {
			var view *claimFixtureChats
			f, view := newClaimFixture(t, func(r *http.Request) (*http.Response, error) {
				if err := r.ParseMultipartForm(1024); err != nil {
					return nil, err
				}
				if r.FormValue("chat_id") != strconv.FormatInt(fixtureChatID, 10) || r.FormValue("user_id") != strconv.FormatInt(otherUserID, 10) {
					t.Error("Telegram did not receive the requested chat and authenticated user")
				}
				if view.tokenCalls != 1 || view.ownerWrites != 0 || view.fixtureChats[0].OwnerID != ownerID {
					t.Error("live check must precede the owner write and follow token acquisition")
				}
				return claimMemberResponse(r, "creator")
			})
			view.fixtureChats[0].State = state
			newOwner := signedAuthorization(otherUserID, "en", f.now)
			assertResponse(t, f.get(t, detailPath, newOwner, "en"), http.StatusForbidden, errorJSON("forbidden", "Access denied."))
			f.assertBusinessLogs(t, "authorization denied")
			f.logs.Reset()
			w := f.claim(t, otherUserID, claimURL)
			if view.fixtureChats[0].OwnerID != otherUserID || view.ownerWrites != 1 {
				t.Fatalf("owner = %d, writes = %d, expected new owner after claim", view.fixtureChats[0].OwnerID, view.ownerWrites)
			}
			if state == chats.Onboarding {
				want := errorJSON("bot_not_admin", "The bot must be a chat administrator.")
				assertResponse(t, w, http.StatusForbidden, want)
				record := f.assertBusinessLogs(t, "authorization denied")[0]
				if got := string(record["outcome"]); got != `"bot_not_admin"` {
					t.Errorf("claim authorization log outcome = %s, want bot_not_admin", got)
				}
				assertResponse(t, f.get(t, detailPath, newOwner, "en"), http.StatusForbidden, want)
				f.assertClaimOutcome(t, "bot_not_admin", 1)
			} else {
				got := f.get(t, detailPath, newOwner, "en")
				assertResponse(t, w, http.StatusOK, got.Body.String())
				if got.Code != http.StatusOK {
					t.Fatalf("GET after claim = %d %s", got.Code, got.Body)
				}
				f.assertClaimOutcome(t, "ok", 1)
			}
			if f.enqueues.Load() != 1 || f.telegramCalls.Load() != 1 {
				t.Fatalf("enqueue calls = %d, Telegram calls = %d, want one check total", f.enqueues.Load(), f.telegramCalls.Load())
			}
		})
	}
}

type claimFixtureChats struct {
	fixtureChats
	stateReads, tokenCalls, ownerWrites int
	tokenError, setOwnerError           error
}

func (view *claimFixtureChats) State(chatID int64) (chats.ChatSnapshot, bool) {
	view.stateReads++
	return view.fixtureChats.State(chatID)
}

func (view *claimFixtureChats) ClaimToken(int64, int64) (chats.ClaimToken, error) {
	view.tokenCalls++
	return chats.ClaimToken{}, view.tokenError
}

func (view *claimFixtureChats) SetOwner(_ context.Context, chatID, userID int64, _ chats.ClaimToken) error {
	view.ownerWrites++
	if view.setOwnerError != nil {
		return view.setOwnerError
	}
	for i := range view.fixtureChats {
		if view.fixtureChats[i].ChatID == chatID {
			view.fixtureChats[i].OwnerID = userID
			return nil
		}
	}
	return chats.ErrForbidden
}

func newClaimFixture(t *testing.T, transport transportFunc) (*consoleFixture, *claimFixtureChats) {
	t.Helper()
	view := &claimFixtureChats{}
	f := newConsoleFixture(t, fixtureOptions{transport: transport}, func(d *Deps) {
		view.fixtureChats = d.Chats.(fixtureChats)
		d.Chats = view
	})
	return f, view
}

func (f *consoleFixture) claim(t *testing.T, userID int64, url string) *httptest.ResponseRecorder {
	t.Helper()
	return f.write(t, http.MethodPost, url, `{}`, "", signedAuthorization(userID, "en", f.now))
}

func (f *consoleFixture) assertClaimOutcome(t *testing.T, outcome string, want uint64) {
	t.Helper()
	metric := fmt.Sprintf(`yabot_console_claim_total{outcome=%q}`, outcome)
	if got := f.metrics.GetOrCreateCounter(metric).Get(); got != want {
		t.Errorf("%s = %d, want %d", metric, got, want)
	}
}

func claimMemberResponse(r *http.Request, status string) (*http.Response, error) {
	if path.Base(r.URL.Path) != "getChatMember" {
		return nil, fmt.Errorf("unexpected Telegram method %q", path.Base(r.URL.Path))
	}
	if err := r.ParseMultipartForm(1024); err != nil {
		return nil, err
	}
	userID, err := strconv.ParseInt(r.FormValue("user_id"), 10, 64)
	if err != nil {
		return nil, err
	}
	body := fmt.Sprintf(`{"ok":true,"result":{"status":%q,"user":{"id":%d},"is_anonymous":true}}`, status, userID)
	return &http.Response{StatusCode: http.StatusOK, Body: io.NopCloser(strings.NewReader(body))}, nil
}
