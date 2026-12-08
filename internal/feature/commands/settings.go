package commands

import (
	"embed"
	"encoding/json"

	"github.com/INKCR0W/yabot/internal/tenant/settings"
)

//go:embed en.toml zh-Hans.toml
var translations embed.FS

const (
	accessAdmins = "admins"
	accessOwner  = "owner"
)

type commandSettings struct {
	Enabled bool   `json:"enabled"`
	Access  string `json:"access"`
}

func registerSettings(r *settings.Registry) *settings.Handle[commandSettings] {
	const prefix = "commands.settings."
	return settings.Register[commandSettings](r, settings.Spec{
		Feature: feature, Version: 1, PermGroup: feature, Title: prefix + "title",
		Groups: []settings.GroupMeta{{ID: "permissions", Title: prefix + "permissions"}},
		Fields: []settings.Field{{
			Key: "enabled", Type: settings.FieldBool, Group: "permissions",
			Label: prefix + "enabled", Help: prefix + "enabled_help",
			Default: json.RawMessage(`true`),
		}, {
			Key: "access", Type: settings.FieldEnum, Group: "permissions",
			Label: prefix + "access", Help: prefix + "access_help",
			Default: json.RawMessage(`"admins"`),
			Options: []settings.Option{
				{Value: accessAdmins, Label: prefix + "admins"},
				{Value: accessOwner, Label: prefix + "owner"},
			},
		}},
	})
}
