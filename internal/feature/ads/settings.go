package ads

import (
	"embed"
	"encoding/json"

	"github.com/INKCR0W/yabot/internal/tenant/settings"
)

//go:embed en.toml zh-Hans.toml
var translations embed.FS

const (
	allowAdult  = "allow"
	recordAdult = "record"
)

type adSettings struct {
	Enabled  bool   `json:"enabled"`
	Messages int    `json:"messages"`
	OnAdult  string `json:"on_adult"`
	Review   bool   `json:"review"`
}

func registerSettings(r *settings.Registry) *settings.Handle[adSettings] {
	const prefix = feature + ".settings."
	return settings.Register[adSettings](r, settings.Spec{
		Feature: feature, Version: 1, PermGroup: feature, Title: prefix + "title",
		Groups: []settings.GroupMeta{{ID: "scope", Title: prefix + "scope"}, {ID: "handling", Title: prefix + "handling"}},
		Fields: []settings.Field{{
			Key: "enabled", Type: settings.FieldBool, Group: "scope", Label: prefix + "enabled", Default: json.RawMessage(`false`),
		}, {
			Key: "messages", Type: settings.FieldInt, Group: "scope", Label: prefix + "messages", Help: prefix + "messages_help",
			Default: json.RawMessage(`3`), Min: new(int64(1)), Max: new(int64(20)),
		}, {
			Key: "on_adult", Type: settings.FieldEnum, Group: "handling", Label: prefix + "on_adult", Default: json.RawMessage(`"allow"`),
			Options: []settings.Option{{Value: allowAdult, Label: prefix + "allow"}, {Value: recordAdult, Label: prefix + "record"}},
		}, {
			Key: "review", Type: settings.FieldBool, Group: "handling", Label: prefix + "review", Help: prefix + "review_help",
			Default: json.RawMessage(`true`),
		}},
	})
}
