package main

import (
	"context"
	"errors"
	"log/slog"
	"time"

	"github.com/go-telegram/bot"

	"github.com/INKCR0W/yabot/internal/platform/telegram"
)

const (
	getMeTimeout     = 10 * time.Second
	getMeMaxBackoff  = time.Minute
	firstRetryDelay  = time.Second
	retryDelayFactor = 2
)

// startupStatus tells run whether to continue, exit cleanly after a signal, or fail.
type startupStatus uint8

const (
	startupOK startupStatus = iota
	startupInterrupted
	startupFailed
)

// checkTelegram retries transient getMe failures until Telegram answers, because nothing can be
// assembled without the bot's ID. A rejected token or API server ends startup.
func checkTelegram(ctx context.Context, client *telegram.Client, skew *telegram.TimeSkew, logger *slog.Logger) (telegram.Me, startupStatus) {
	delay := firstRetryDelay
	for {
		me, err := getMe(ctx, client)
		if err == nil {
			logger.InfoContext(ctx, "Telegram getMe succeeded", "bot_id", me.ID, "username", me.Username,
				"supports_join_request_queries", me.SupportsJoinRequestQueries, "skew_seconds", skew.Skew().Seconds())
			if !me.SupportsJoinRequestQueries {
				logger.WarnContext(ctx, "Guard requires Telegram Bot API 10.1 join request queries. Enable Guard Mode in BotFather.")
			}
			return me, startupOK
		}
		if ctx.Err() != nil {
			logger.Info("YaBot interrupted during startup")
			return me, startupInterrupted
		}
		outcome := telegram.Classify(err)
		safe := telegram.SafeError(err, client.Bot.Token())
		if outcome.Class != telegram.Retry {
			message := "Telegram getMe failed"
			switch {
			case errors.Is(err, bot.ErrorUnauthorized):
				message = "Telegram getMe failed: invalid bot token (401 Unauthorized)"
			case errors.Is(err, bot.ErrorNotFound):
				message = "Telegram getMe failed: malformed bot token or incorrect telegram.api_server (404 Not Found)"
			}
			logger.Error(message, "class", outcome.Class.String(), "error", safe)
			return me, startupFailed
		}
		wait := retryDelay(delay, err)
		logger.Warn("Telegram getMe failed; retrying", "error", safe, "retry_in_seconds", wait.Seconds())
		if !sleep(ctx, wait) {
			logger.Info("YaBot interrupted during startup")
			return me, startupInterrupted
		}
		delay = min(delay*retryDelayFactor, getMeMaxBackoff)
	}
}

func getMe(parent context.Context, client *telegram.Client) (telegram.Me, error) {
	ctx, cancel := context.WithTimeout(parent, getMeTimeout)
	defer cancel()
	return client.GetMe(ctx)
}

// retryDelay honors a Telegram retry_after longer than the local backoff. For joined errors it
// uses the first one that carries a classified outcome.
func retryDelay(backoff time.Duration, err error) time.Duration {
	return max(backoff, telegram.Classify(err).RetryAfter)
}

// sleep waits for d and reports false if ctx ends first.
func sleep(ctx context.Context, d time.Duration) bool {
	timer := time.NewTimer(d)
	defer timer.Stop()
	select {
	case <-timer.C:
		return true
	case <-ctx.Done():
		return false
	}
}
