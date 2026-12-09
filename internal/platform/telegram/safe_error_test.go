package telegram

import (
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strings"
	"testing"
	"time"

	"github.com/go-telegram/bot"
)

func TestSafeErrorKeepsKnownAPIDescriptions(t *testing.T) {
	const token = "123:fake+credential@!"
	queryToken := url.QueryEscape(token)
	for _, tc := range []struct {
		name        string
		status      int
		description string
		parameters  map[string]int64
		want        string
		outcome     Outcome
	}{
		{"user missing", 400, fmt.Sprintf("Bad Request: USER_ID_INVALID (%s, %s, %s, %s)",
			token, url.PathEscape(token), queryToken, strings.ReplaceAll(queryToken, "%3A", "%3a")),
			nil, "Bad Request: USER_ID_INVALID (***, ***, ***, ***)", Outcome{Class: Done, Reason: UserMissing}},
		{"forbidden", 403, "Forbidden: bot cannot access this chat", nil,
			"Forbidden: bot cannot access this chat", Outcome{Class: Forbidden}},
		{"not found", 404, "Not Found: method unavailable", nil,
			"Not Found: method unavailable", Outcome{Class: Fatal}},
		{"rate limited", 429, "API rate limit", map[string]int64{"retry_after": 2},
			"API rate limit", Outcome{Class: Retry, RateLimited: true, RetryAfter: 2 * time.Second}},
		{"rate limited without delay", 429, "API rate limit", map[string]int64{"retry_after": 0},
			"API rate limit", Outcome{Class: Retry, RateLimited: true}},
		{"migrated", 400, "API chat migration", map[string]int64{"migrate_to_chat_id": -123},
			"API chat migration", Outcome{Class: Migrated, MigrateTo: -123}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			err := botResponseError(t, tc.status, tc.description, tc.parameters)
			assertSafeError(t, SafeError(err, token), tc.want, tc.outcome)
		})
	}
}

func TestSafeErrorKeepsWrappedRateLimitFromHTTPClient(t *testing.T) {
	transport := testResponseTransport(t, func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Retry-After", "2")
		w.WriteHeader(http.StatusTooManyRequests)
		writeTestResponse(t, w, `{"ok":false,"error_code":429,"description":"Rate limit for `+testToken+`"}`)
	})
	client := newMemoryTestClient(t, transport)
	_, err := client.Bot.GetChatMember(t.Context(), &bot.GetChatMemberParams{ChatID: -123, UserID: 456})
	assertSafeError(t, SafeError(err, testToken), "Rate limit for ***", Outcome{Class: Retry, RateLimited: true, RetryAfter: 2 * time.Second})
}

func TestSafeErrorKeepsRateLimitWithoutKnownDescription(t *testing.T) {
	err := &bot.TooManyRequestsError{Message: "private response fragment"}
	assertSafeError(t, SafeError(err, testToken),
		"telegram request failed (retry, *bot.TooManyRequestsError)", Outcome{Class: Retry, RateLimited: true})
}

func TestSafeErrorOmitsUnknownErrorText(t *testing.T) {
	const private = "private response fragment"
	for _, tc := range []struct {
		name    string
		body    string
		err     error
		want    string
		outcome Outcome
	}{
		{"other API code", `{"ok":false,"error_code":418,"description":"` + private + `"}`, nil,
			"telegram request failed (fatal, *errors.errorString)", Outcome{Class: Fatal}},
		{"untyped server error", `{"ok":false,"error_code":500,"description":"` + private + `"}`, nil,
			"telegram request failed (retry, *errors.errorString)", Outcome{Class: Retry}},
		{"missing API code", `{"description":"` + private + `"}`, nil,
			"telegram request failed (fatal, *errors.errorString)", Outcome{Class: Fatal}},
		{"zero API code", `{"error_code":0,"description":"` + private + `"}`, nil,
			"telegram request failed (fatal, *errors.errorString)", Outcome{Class: Fatal}},
		{"truncated envelope", `{"ok":false,"description":"` + private, nil,
			"telegram request failed (fatal, *json.SyntaxError)", Outcome{Class: Fatal}},
		{"invalid result", `{"ok":true,"result":{"status":"creator","is_anonymous":"` + private + `"}}`, nil,
			"telegram request failed (fatal, *json.UnmarshalTypeError)", Outcome{Class: Fatal}},
		{"network error with API-like text", "", errors.New("error response from telegram for method getChatMember, 418 " + private),
			"telegram request failed (fatal, *errors.errorString)", Outcome{Class: Fatal}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			upstream := newUpstreamTestBot(t, testRoundTripper(func(*http.Request) (*http.Response, error) {
				if tc.err != nil {
					return nil, tc.err
				}
				return &http.Response{StatusCode: http.StatusOK, Body: io.NopCloser(strings.NewReader(tc.body))}, nil
			}))
			_, err := upstream.GetChatMember(t.Context(), &bot.GetChatMemberParams{ChatID: -123, UserID: 456})
			assertSafeError(t, SafeError(err, testToken), tc.want, tc.outcome)
		})
	}
}

func TestSafeErrorNil(t *testing.T) {
	if err := SafeError(nil, testToken); err != nil {
		t.Errorf("SafeError(nil) = %v, want nil", err)
	}
}

func assertSafeError(t *testing.T, err error, text string, outcome Outcome) {
	t.Helper()
	if err == nil || err.Error() != text {
		t.Fatalf("SafeError = %v, want %q", err, text)
	}
	if got := Classify(err); got != outcome {
		t.Errorf("SafeError classified as %+v, want %+v", got, outcome)
	}
}
