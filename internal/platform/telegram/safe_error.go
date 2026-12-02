package telegram

import (
	"errors"
	"fmt"
	"strings"

	"github.com/go-telegram/bot"
)

// SafeError preserves the outcome of Classify and returns only a redacted known API description or a type-based diagnostic.
func SafeError(err error, token string) error {
	if err == nil {
		return nil
	}
	outcome := Classify(err)
	if description := knownAPIDescription(err); description != "" {
		if token != "" {
			description = tokenReplacer(token).Replace(description)
		}
		return &Error{Outcome: outcome, Err: errors.New(description)}
	}
	cause := err
	for inner := errors.Unwrap(cause); inner != nil; inner = errors.Unwrap(cause) {
		cause = inner
	}
	return &Error{Outcome: outcome, Err: fmt.Errorf("telegram request failed (%s, %T)", outcome.Class, cause)}
}

func knownAPIDescription(err error) string {
	for cause := err; cause != nil; cause = errors.Unwrap(cause) {
		switch failure := cause.(type) {
		case *bot.TooManyRequestsError:
			if description, ok := strings.CutPrefix(failure.Message, bot.ErrorTooManyRequests.Error()+", "); ok {
				return description
			}
		case *bot.MigrateError:
			if description, ok := strings.CutPrefix(failure.Message, bot.ErrorBadRequest.Error()+": "); ok {
				return description
			}
		default:
			if description, ok := sentinelDescription(cause); ok {
				return description
			}
		}
	}
	return ""
}
