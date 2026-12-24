package ads

import (
	"embed"
	"encoding/json"

	"github.com/INKCR0W/yabot/internal/tenant/settings"
)

//go:embed en.toml zh-Hans.toml
var translations embed.FS

// What the owner can choose for messages of one kind.
const (
	allow         = "allow"
	recordOnly    = "record"
	deleteMessage = "delete"
	banSender     = "ban" // Also deletes the message.
)

type adSettings struct {
	Enabled  bool   `json:"enabled"`
	Messages int    `json:"messages"`
	OnAd     string `json:"on_ad"`
	OnAdult  string `json:"on_adult"`
	Review   bool   `json:"review"`
}

func (s adSettings) actionFor(k kind) string {
	switch k {
	case ad:
		return s.OnAd
	case adult:
		return s.OnAdult
	default:
		return recordOnly
	}
}

func (s adSettings) deletes() bool {
	return s.OnAd == deleteMessage || s.OnAd == banSender || s.OnAdult == deleteMessage
}

func registerSettings(r *settings.Registry) *settings.Handle[adSettings] {
	const prefix = feature + ".settings."
	return settings.Register[adSettings](r, settings.Spec{
		Feature: feature, Version: 1, PermGroup: feature, Title: prefix + "title",
		Groups: []settings.GroupMeta{{ID: "scope", Title: prefix + "scope"}, {ID: "handling", Title: prefix + "handling"}},
		Fields: []settings.Field{{
			Key: "enabled", Type: settings.FieldBool, Group: "scope", Label: prefix + "enabled", Help: prefix + "enabled_help",
			Default: json.RawMessage(`false`),
		}, {
			Key: "messages", Type: settings.FieldInt, Group: "scope", Label: prefix + "messages", Help: prefix + "messages_help",
			Default: json.RawMessage(`3`), Min: new(int64(1)), Max: new(int64(20)),
		}, {
			Key: "on_ad", Type: settings.FieldEnum, Group: "handling", Label: prefix + "on_ad", Help: prefix + "on_ad_help",
			Default: json.RawMessage(`"record"`), Options: options(recordOnly, deleteMessage, banSender),
		}, {
			Key: "on_adult", Type: settings.FieldEnum, Group: "handling", Label: prefix + "on_adult", Default: json.RawMessage(`"allow"`),
			Options: options(allow, recordOnly, deleteMessage),
		}, {
			Key: "review", Type: settings.FieldBool, Group: "handling", Label: prefix + "review", Help: prefix + "review_help",
			Default: json.RawMessage(`true`),
		}},
	})
}

func options(actions ...string) []settings.Option {
	result := make([]settings.Option, len(actions))
	for i, a := range actions {
		result[i] = settings.Option{Value: a, Label: feature + ".settings." + a}
	}
	return result
}
