package maintainer

import (
	"context"
	"log/slog"
	"strings"
	"time"

	"github.com/go-telegram/bot"
	"github.com/go-telegram/bot/models"

	"github.com/INKCR0W/yabot/internal/platform/dispatch"
	"github.com/INKCR0W/yabot/internal/platform/i18n"
	"github.com/INKCR0W/yabot/internal/platform/sender"
	"github.com/INKCR0W/yabot/internal/platform/telegram"
)

const (
	SpaceMaintainer dispatch.Space = 4

	updateAction        = "update"
	updateConfirmAction = "update_confirm"
	clickAnswerTimeout  = 5 * time.Second
	// Each progress or switch message waits up to this long.
	updateEditTimeout = 30 * time.Second
)

// Updates replaces the running program, automatically or when a maintainer asks in private chat.
type Updates struct {
	Router     interface{ Register(dispatch.Route) }
	Dispatcher interface {
		RegisterSpace(string, dispatch.Space)
	}
	Updater interface {
		// Newer fails if version is not a valid release version.
		Newer(version string) (bool, error)
		// Install may install a newer version instead, and returns the one that it installed.
		Install(ctx context.Context, version string) (installed string, migrates bool, err error)
	}
	// Ready reports whether the running program has proven to work.
	Ready func() bool
	// CheckNow starts an update check soon and returns immediately.
	CheckNow func()
	// Switch begins shutdown and returns immediately. started is when the update began. On error it has changed nothing.
	Switch      func(version string, started time.Time) error
	ReleasesURL string // Releases page without a trailing slash.
}

func (u *Updates) isComplete() bool {
	return u.Router != nil && u.Dispatcher != nil && u.Updater != nil && u.Ready != nil &&
		u.CheckNow != nil && u.Switch != nil && u.ReleasesURL != ""
}

type updateClick struct {
	callbackID  string
	userID      int64 // Also the private chat.
	language    string
	messageID   int // Shows the progress. Zero until a new message is sent, if the clicked one is too old to edit.
	version     string
	isConfirmed bool
}

func (m *Maintainer) registerUpdates() {
	u := m.deps.Updates
	u.Dispatcher.RegisterSpace("maintainer", SpaceMaintainer)
	u.Router.Register(dispatch.Route{
		Name: "maintainer_update", Kinds: dispatch.KindCallbackQuery.Mask(),
		Match: func(u *models.Update) bool {
			_, ok := m.parseUpdateClick(u.CallbackQuery)
			return ok
		},
		Key: func(u *models.Update) dispatch.Key {
			return dispatch.Key{Space: SpaceMaintainer, A: u.CallbackQuery.From.ID}
		},
		Handle: func(_ context.Context, _ *dispatch.Shard, u *models.Update, _ time.Time, _ dispatch.Ack) {
			c, _ := m.parseUpdateClick(u.CallbackQuery)
			m.answerClick(c, m.startUpdate(c))
		},
	})
}

// parseUpdateClick accepts only a maintainer's click in their own private chat.
func (m *Maintainer) parseUpdateClick(q *models.CallbackQuery) (updateClick, bool) {
	if q == nil {
		return updateClick{}, false
	}
	var chat models.Chat
	var messageID int
	switch {
	case q.Message.Message != nil:
		chat, messageID = q.Message.Message.Chat, q.Message.Message.ID
	case q.Message.InaccessibleMessage != nil:
		chat = q.Message.InaccessibleMessage.Chat
	}
	if chat.Type != models.ChatTypePrivate || chat.ID != q.From.ID || !m.IsMaintainer(q.From.ID) {
		return updateClick{}, false
	}
	action, version, _ := strings.Cut(q.Data, ":")
	if action != updateAction && action != updateConfirmAction {
		return updateClick{}, false
	}
	if _, err := m.deps.Updates.Updater.Newer(version); err != nil {
		return updateClick{}, false
	}
	return updateClick{
		callbackID: q.ID, userID: q.From.ID, messageID: messageID, version: version,
		language:    i18n.Resolve(m.deps.UserLanguage(q.From.ID), q.From.LanguageCode),
		isConfirmed: action == updateConfirmAction,
	}, true
}

// startUpdate returns the key of the refusal, or "" after starting the update or if the service is stopping.
func (m *Maintainer) startUpdate(c updateClick) (refusal string) {
	// The version has been valid since Match.
	if newer, _ := m.deps.Updates.Updater.Newer(c.version); !newer {
		return "current"
	}
	if !m.deps.Updates.Ready() {
		return "not_ready"
	}
	_, refusal = m.reserveUpdate(func(ctx context.Context) {
		m.runUpdate(ctx, c.version, c.isConfirmed, func(text, action, version string) {
			c.version = version
			m.showProgress(ctx, &c, text, action)
		})
	})
	return refusal
}

// startAutomaticUpdate reports whether it started. Once started, it asks the maintainers itself if it cannot finish,
// unless the service is stopping.
func (m *Maintainer) startAutomaticUpdate(version string) bool {
	isStarted, _ := m.reserveUpdate(func(ctx context.Context) {
		m.runUpdate(ctx, version, false, func(text, action, version string) {
			switch text {
			case "switching":
				m.announceAutomaticUpdate(ctx, version)
			case "migrates":
				m.notify(notice{
					text: text, version: version, label: "confirm", action: action, args: i18n.Args{"version": version},
				})
			case "failed", "postponed":
				m.notifyAvailable(version)
			}
		})
	})
	return isStarted
}

// announceAutomaticUpdate waits for each message, within a limit, because the switch would drop it.
func (m *Maintainer) announceAutomaticUpdate(ctx context.Context, version string) {
	for _, id := range m.deps.Maintainers {
		if ctx.Err() != nil {
			return
		}
		c := updateClick{userID: id, language: i18n.Resolve(m.deps.UserLanguage(id)), version: version}
		m.showProgress(ctx, &c, "started", "")
	}
}

// reserveUpdate takes the update slot and runs update in the background. Without a refusal it may still not start,
// if the service is stopping.
func (m *Maintainer) reserveUpdate(update func(context.Context)) (isStarted bool, refusal string) {
	m.mu.Lock()
	defer m.mu.Unlock()
	switch {
	case m.isAnnouncing():
		return false, "announcing"
	case m.isUpdating:
		return false, "in_progress"
	case !m.running || m.service.Err() != nil:
		return false, ""
	}
	m.isUpdating = true
	ctx := m.service
	m.updates.Go(func() { update(ctx) })
	return true, ""
}

// runUpdate calls show at each step with the version concerned. The action is the way to go on from there, if any.
// It keeps the update slot after a successful switch, because the process is about to be replaced.
func (m *Maintainer) runUpdate(ctx context.Context, version string, isConfirmed bool, show func(text, action, version string)) {
	started := m.deps.Now()
	show("downloading", "", version)
	installed, migrates, err := m.deps.Updates.Updater.Install(ctx, version)
	if err == nil {
		version = installed
		// Shutdown may have begun after the check passed.
		err = ctx.Err()
	}
	if err != nil {
		m.failUpdate(ctx, version, err, show)
		return
	}
	if migrates && !isConfirmed {
		m.releaseUpdate()
		show("migrates", updateConfirmAction, version)
		return
	}
	m.mu.Lock()
	isAnnouncing := m.isAnnouncing()
	m.mu.Unlock()
	if isAnnouncing {
		m.releaseUpdate()
		show("postponed", updateAction, version)
		return
	}
	show("switching", "", version)
	err = ctx.Err()
	if err == nil {
		err = m.deps.Updates.Switch(version, started)
	}
	if err != nil {
		m.failUpdate(ctx, version, err, show)
	}
}

func (m *Maintainer) failUpdate(ctx context.Context, version string, err error, show func(text, action, version string)) {
	if ctx.Err() != nil {
		m.deps.Log.Log(ctx, slog.LevelInfo, "update canceled by shutdown", "release", version, "error", err)
		return
	}
	m.deps.Log.Log(ctx, slog.LevelError, "update failed", "release", version, "error", err)
	m.releaseUpdate()
	show("failed", updateAction, version)
}

// releaseUpdate must precede the edit that offers a button, or a quick click would be refused.
func (m *Maintainer) releaseUpdate() {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.isUpdating = false
}

func (m *Maintainer) answerClick(c updateClick, refusal string) {
	params := bot.AnswerCallbackQueryParams{CallbackQueryID: c.callbackID}
	if refusal != "" {
		params.Text = m.deps.Catalog.T(c.language, "maintainer.update_alert."+refusal, i18n.Args{"current": m.deps.Version})
		params.ShowAlert = true
	}
	logFailure := func(result sender.Result) {
		if !delivered(result) {
			m.deps.Log.Log(context.Background(), slog.LevelInfo, "update click not answered", "outcome", failureOutcome(result))
		}
	}
	err := m.deps.Sender.Enqueue(sender.Request{
		Class: sender.Interactive, ChatID: c.userID, Method: "answerCallbackQuery", NoRetry: true,
		Deadline: m.deps.Now().Add(clickAnswerTimeout),
		Do: func(ctx context.Context, b *bot.Bot) error {
			_, err := b.AnswerCallbackQuery(ctx, &params)
			return telegram.SafeError(err, b.Token())
		},
		Done: logFailure,
	})
	if err != nil {
		logFailure(sender.RejectedResult(err))
	}
}

// showProgress waits for the result, within a limit, to keep the messages of one attempt in order. An empty action removes the button.
func (m *Maintainer) showProgress(ctx context.Context, c *updateClick, text, action string) {
	content := m.deps.Catalog.HTML(c.language, "maintainer.update."+text, i18n.Args{"version": c.version})
	var markup models.ReplyMarkup
	switch action {
	case updateAction:
		markup = m.updateButton(c.language, "retry", action, c.version)
	case updateConfirmAction:
		markup = m.updateButton(c.language, "confirm", action, c.version)
	}
	method, messageID := "editMessageText", c.messageID
	if messageID == 0 {
		method = "sendMessage"
	}
	var shown *models.Message
	ctx, cancel := context.WithTimeout(ctx, updateEditTimeout)
	defer cancel()
	deadline, _ := ctx.Deadline()
	result := sender.CallContext(ctx, m.deps.Sender, sender.Request{
		Class: sender.Interactive, ChatID: c.userID, Method: method, Deadline: deadline,
		Do: func(ctx context.Context, b *bot.Bot) (err error) {
			if messageID == 0 {
				shown, err = b.SendMessage(ctx, &bot.SendMessageParams{
					ChatID: c.userID, Text: content, ParseMode: models.ParseModeHTML, ReplyMarkup: markup,
				})
			} else {
				_, err = b.EditMessageText(ctx, &bot.EditMessageTextParams{
					ChatID: c.userID, MessageID: messageID, Text: content, ParseMode: models.ParseModeHTML, ReplyMarkup: markup,
				})
			}
			return telegram.SafeError(err, b.Token())
		},
	})
	if !delivered(result) {
		m.deps.Log.Log(ctx, slog.LevelInfo, "update progress not confirmed", "text", text, "outcome", failureOutcome(result))
		return
	}
	if messageID == 0 {
		c.messageID = shown.ID
	}
}

func (m *Maintainer) updateButton(lang, label, action, version string) models.InlineKeyboardMarkup {
	return models.InlineKeyboardMarkup{InlineKeyboard: [][]models.InlineKeyboardButton{{{
		Text: m.deps.Catalog.T(lang, "maintainer.update_button."+label, nil), CallbackData: action + ":" + version,
	}}}}
}
