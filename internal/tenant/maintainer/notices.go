package maintainer

import (
	"context"
	"log/slog"

	"github.com/go-telegram/bot"
	"github.com/go-telegram/bot/models"

	"github.com/INKCR0W/yabot/internal/platform/i18n"
	"github.com/INKCR0W/yabot/internal/platform/release"
	"github.com/INKCR0W/yabot/internal/platform/sender"
	"github.com/INKCR0W/yabot/internal/platform/telegram"
)

const noticeQueueSize = 8

// notice goes to every maintainer, whether or not they receive alerts.
type notice struct {
	text    string
	args    i18n.Args
	version string // Version that the update button installs. Empty means no button.
}

// NotifyUpdated queues the news that the running release has been confirmed. It returns immediately.
func (m *Maintainer) NotifyUpdated() {
	m.notify(notice{text: "updated", args: i18n.Args{"version": m.deps.Version}})
}

// NotifyRolledBack queues the news that this program replaced the failed release. It returns immediately.
func (m *Maintainer) NotifyRolledBack(failed string) {
	m.notify(notice{text: "rolled_back", args: i18n.Args{"failed": failed, "current": m.deps.Version}})
}

// NotifyAvailable queues an offer to install version. It returns immediately and needs Deps.Updates.
func (m *Maintainer) NotifyAvailable(version string) {
	tag := version
	if release.ChannelOf(version) == release.Edge {
		tag = "edge"
	}
	m.notify(notice{text: "available", version: version, args: i18n.Args{
		"version": version, "current": m.deps.Version, "url": m.deps.Updates.ReleasesURL + "/tag/" + tag,
	}})
}

func (m *Maintainer) notify(n notice) {
	select {
	case m.notices <- n:
	default:
		m.deps.Log.Log(context.Background(), slog.LevelInfo, "maintainer notice dropped", "notice", n.text)
	}
}

func (m *Maintainer) runNotices() {
	for {
		select {
		case <-m.stop:
			return
		case n := <-m.notices:
			for _, id := range m.deps.Maintainers {
				if m.stopping() {
					return
				}
				if result := m.sendNotice(id, n); !delivered(result) {
					m.deps.Log.Log(context.Background(), slog.LevelInfo, "maintainer notice not delivered",
						"notice", n.text, "user_id", id, "outcome", failureOutcome(result))
				}
			}
		}
	}
}

func (m *Maintainer) sendNotice(userID int64, n notice) sender.Result {
	lang := i18n.Resolve(m.deps.UserLanguage(userID))
	isPreviewDisabled := true
	params := bot.SendMessageParams{
		ChatID: userID, Text: m.deps.Catalog.HTML(lang, "maintainer.update."+n.text, n.args), ParseMode: models.ParseModeHTML,
		LinkPreviewOptions: &models.LinkPreviewOptions{IsDisabled: &isPreviewDisabled},
	}
	if n.version != "" {
		params.ReplyMarkup = m.updateButton(lang, "update", updateAction, n.version)
	}
	return sender.Call(m.deps.Sender, sender.Request{
		Class: sender.Background, ChatID: userID, Method: "sendMessage",
		Do: func(ctx context.Context, b *bot.Bot) error {
			_, err := b.SendMessage(ctx, &params)
			return telegram.SafeError(err, b.Token())
		},
	})
}
