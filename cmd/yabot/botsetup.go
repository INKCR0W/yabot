package main

import (
	"context"
	"errors"
	"log/slog"
	"strings"
	"time"

	"github.com/go-telegram/bot"
	"github.com/go-telegram/bot/models"

	"github.com/INKCR0W/yabot/internal/feature/commands"
	"github.com/INKCR0W/yabot/internal/platform/i18n"
	"github.com/INKCR0W/yabot/internal/platform/telegram"
)

const (
	// setupStepTimeout bounds one setting request; the shared client has no overall timeout.
	setupStepTimeout   = 10 * time.Second
	setupMaxRetryDelay = 5 * time.Minute
	// menuButtonText labels the private chat menu button that opens the settings page.
	menuButtonText = "Settings"
)

type setupStep struct {
	name string
	// run returns an error that is safe to log.
	run func(context.Context) error
}

// botSetup applies the bot settings that Telegram keeps between runs: the command menu, the menu
// button and the default administrator rights. It runs in the background and retries failed steps
// until all succeed, so the bot serves requests while Telegram is unreachable.
type botSetup struct {
	steps  []setupStep
	log    *slog.Logger
	cancel context.CancelFunc
	done   chan struct{}
}

func newBotSetup(b *bot.Bot, catalog *i18n.Catalog, commandsEnabled, asksToDelete bool, publicBaseURL string, log *slog.Logger) *botSetup {
	return &botSetup{log: log, steps: []setupStep{
		{"sync command menu", func(ctx context.Context) error {
			return commands.SyncMenu(ctx, b, catalog, commandsEnabled)
		}},
		{"set chat menu button", func(ctx context.Context) error {
			ok, err := b.SetChatMenuButton(ctx, &bot.SetChatMenuButtonParams{
				MenuButton: models.MenuButtonWebApp{
					Type: models.MenuButtonTypeWebApp, Text: menuButtonText,
					WebApp: models.WebAppInfo{URL: strings.TrimSuffix(publicBaseURL, "/") + "/s/"},
				},
			})
			return confirmed(b.Token(), ok, err)
		}},
		{"set default administrator rights", func(ctx context.Context) error {
			ok, err := b.SetMyDefaultAdministratorRights(ctx, &bot.SetMyDefaultAdministratorRightsParams{
				Rights: &models.ChatAdministratorRights{CanInviteUsers: true, CanRestrictMembers: true, CanDeleteMessages: asksToDelete},
			})
			return confirmed(b.Token(), ok, err)
		}},
	}}
}

func (*botSetup) Name() string { return "bot_setup" }

func (s *botSetup) Start(context.Context) error {
	ctx, cancel := context.WithCancel(context.Background())
	s.cancel, s.done = cancel, make(chan struct{})
	go s.run(ctx)
	return nil
}

func (s *botSetup) Stop(ctx context.Context) error {
	s.cancel()
	select {
	case <-s.done:
		return nil
	case <-ctx.Done():
		return ctx.Err()
	}
}

func (s *botSetup) run(ctx context.Context) {
	defer close(s.done)
	pending := s.steps
	delay := firstRetryDelay
	for {
		var failed []setupStep
		wait := delay
		for _, step := range pending {
			err := s.runStep(ctx, step)
			if ctx.Err() != nil {
				return
			}
			if err != nil {
				s.log.Warn("Telegram bot setting failed; will retry", "step", step.name, "error", err)
				failed = append(failed, step)
				wait = max(wait, retryDelay(delay, err))
			}
		}
		if len(failed) == 0 {
			s.log.Info("Telegram bot settings applied")
			return
		}
		if !sleep(ctx, wait) {
			return
		}
		pending = failed
		delay = min(delay*retryDelayFactor, setupMaxRetryDelay)
	}
}

func (s *botSetup) runStep(parent context.Context, step setupStep) error {
	ctx, cancel := context.WithTimeout(parent, setupStepTimeout)
	defer cancel()
	return step.run(ctx)
}

func confirmed(token string, ok bool, err error) error {
	if err != nil {
		return telegram.SafeError(err, token)
	}
	if !ok {
		return errors.New("telegram did not confirm the change")
	}
	return nil
}
