package maintainer

import (
	"context"
	"log/slog"
	"strconv"
	"time"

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
	version string // Version that the button asks for. Empty means no button.
	label   string // Text and action of the button.
	action  string
}

// NotifyUpdated queues the news that the running release has been confirmed. took is the length of the update and
// includes offline; zero means unknown. It returns immediately.
func (m *Maintainer) NotifyUpdated(took, offline time.Duration) {
	n := notice{text: "updated", args: i18n.Args{"version": m.deps.Version}}
	if took > 0 {
		n.text = "updated_in"
		n.args["took"], n.args["offline"] = formatSeconds(took), formatSeconds(offline)
	}
	m.notify(n)
}

// formatSeconds keeps a decimal only below 10 seconds.
func formatSeconds(d time.Duration) string {
	decimals := 0
	if d.Round(100*time.Millisecond) < 10*time.Second {
		decimals = 1
	}
	return strconv.FormatFloat(d.Seconds(), 'f', decimals, 64)
}

// NotifyRolledBack queues the news that this program replaced the failed release, which it will then not install
// automatically. It returns immediately. Call it before OfferUpdate.
func (m *Maintainer) NotifyRolledBack(failed string) {
	m.failedRelease = failed
	m.notify(notice{text: "rolled_back", args: i18n.Args{"failed": failed, "current": m.deps.Version}})
}

// OfferUpdate starts an automatic update if it can, and otherwise asks the maintainers. It ignores a version outside
// the current channel. It returns immediately and needs Deps.Updates.
func (m *Maintainer) OfferUpdate(version string) {
	settings := m.updateSettings.Load()
	if release.ChannelOf(version) != settings.channel {
		// The channel changed during the check, which also requests a new check.
		return
	}
	if settings.isAutomatic && version != m.failedRelease && m.startAutomaticUpdate(version) {
		return
	}
	m.notifyAvailable(version)
}

func (m *Maintainer) notifyAvailable(version string) {
	tag := version
	if release.ChannelOf(version) == release.Edge {
		tag = "edge"
	}
	m.notify(notice{text: "available", version: version, label: "update", action: updateAction, args: i18n.Args{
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
		params.ReplyMarkup = m.updateButton(lang, n.label, n.action, n.version)
	}
	return sender.Call(m.deps.Sender, sender.Request{
		Class: sender.Background, ChatID: userID, Method: "sendMessage",
		Do: func(ctx context.Context, b *bot.Bot) error {
			_, err := b.SendMessage(ctx, &params)
			return telegram.SafeError(err, b.Token())
		},
	})
}
