package guard

import (
	"embed"
	"encoding/json"

	"github.com/INKCR0W/yabot/internal/tenant/settings"
)

//go:embed en.toml zh-Hans.toml
var guardTranslations embed.FS

type Settings struct {
	Enabled       bool             `json:"enabled"`
	Verifier      string           `json:"verifier"`
	Timeout       settings.Seconds `json:"timeout"`
	MaxAttempts   int              `json:"max_attempts"`
	OnFail        string           `json:"on_fail"`
	OnTimeout     string           `json:"on_timeout"`
	OnClientFail  string           `json:"on_client_fail"`
	OnAdProfile   string           `json:"on_ad_profile"`
	RetryCooldown settings.Seconds `json:"retry_cooldown"`
	RaidRate      int              `json:"raid_rate"`
	RaidPolicy    string           `json:"raid_policy"`
	HistoryDays   string           `json:"history_days"`
}

// registerSettings requires at least one verifier kind and runs before the registry is frozen.
func registerSettings(r *settings.Registry, kinds []string, hasClassifier bool) (*settings.Handle[Settings], error) {
	const (
		prefix       = "guard.settings."
		verification = "verification"
		handling     = "handling"
		history      = "history"
		turnstile    = "turnstile"
	)
	defaultKind := kinds[0]
	verifiers := make([]settings.Option, 0, len(kinds))
	for _, kind := range kinds {
		label := prefix + "options.custom_verifier"
		if kind == turnstile {
			defaultKind = kind
			label = prefix + "options.turnstile"
		}
		verifiers = append(verifiers, settings.Option{Value: kind, Label: label})
	}
	defaultVerifier, err := json.Marshal(defaultKind)
	if err != nil {
		return nil, err
	}

	decline := settings.Option{Value: string(DecisionDecline), Label: prefix + "options.decline"}
	queue := settings.Option{Value: string(DecisionQueue), Label: prefix + "options.queue"}
	var historyDays []settings.Option
	for _, days := range []string{"1", "3", "7", "14", "30"} {
		historyDays = append(historyDays, settings.Option{Value: days, Label: prefix + "options.days_" + days})
	}
	return settings.Register[Settings](r, settings.Spec{
		Feature: "guard", Version: 1, PermGroup: "guard", Title: prefix + "title",
		Groups: []settings.GroupMeta{
			{ID: verification, Title: prefix + "groups.verification"},
			{ID: handling, Title: prefix + "groups.handling"},
			{ID: history, Title: prefix + "groups.history"},
		},
		Fields: []settings.Field{
			{
				Key: "enabled", Type: settings.FieldBool, Group: verification, Label: prefix + "enabled", Help: prefix + "enabled_help",
				Default: json.RawMessage(`true`),
			},
			{
				Key: "verifier", Type: settings.FieldEnum, Group: verification, Label: prefix + "verifier", Help: prefix + "verifier_help",
				Default: defaultVerifier, Options: verifiers,
			},
			{
				Key: "timeout", Type: settings.FieldDuration, Group: verification, Label: prefix + "timeout", Help: prefix + "timeout_help",
				Default: json.RawMessage(`300`), Min: new(int64(60)), Max: new(int64(1800)),
			},
			{
				Key: "max_attempts", Type: settings.FieldInt, Group: verification, Label: prefix + "max_attempts", Help: prefix + "max_attempts_help",
				Default: json.RawMessage(`3`), Min: new(int64(1)), Max: new(int64(5)),
			},
			{
				Key: "on_fail", Type: settings.FieldEnum, Group: handling, Label: prefix + "on_fail", Help: prefix + "on_fail_help",
				Default: json.RawMessage(`"decline"`), Options: []settings.Option{decline, queue},
			},
			{
				Key: "on_timeout", Type: settings.FieldEnum, Group: handling, Label: prefix + "on_timeout", Help: prefix + "on_timeout_help",
				Default: json.RawMessage(`"decline"`), Options: []settings.Option{decline, queue},
			},
			{
				Key: "on_client_fail", Type: settings.FieldEnum, Group: handling, Label: prefix + "on_client_fail", Help: prefix + "on_client_fail_help",
				Default: json.RawMessage(`"decline"`), Options: []settings.Option{decline, queue},
			},
			{
				Key: "on_ad_profile", Type: settings.FieldEnum, Group: handling, Label: prefix + "on_ad_profile", Help: prefix + "on_ad_profile_help",
				Default: json.RawMessage(`"approve"`), Hidden: !hasClassifier,
				Options: []settings.Option{{Value: string(DecisionApprove), Label: prefix + "options.approve"}, queue, decline},
			},
			{
				Key: "retry_cooldown", Type: settings.FieldDuration, Group: handling, Label: prefix + "retry_cooldown", Help: prefix + "retry_cooldown_help",
				Default: json.RawMessage(`600`), Min: new(int64(0)), Max: new(int64(3600)), Step: 300,
			},
			{
				Key: "raid_rate", Type: settings.FieldInt, Group: handling, Label: prefix + "raid_rate", Help: prefix + "raid_rate_help",
				Default: json.RawMessage(`5`), Min: new(int64(1)), Max: new(int64(maxRaidRate)),
			},
			{
				Key: "raid_policy", Type: settings.FieldEnum, Group: handling, Label: prefix + "raid_policy", Help: prefix + "raid_policy_help",
				Default: json.RawMessage(`"challenge"`),
				Options: []settings.Option{
					{Value: "challenge", Label: prefix + "options.challenge"},
					queue,
					decline,
					{Value: "ignore", Label: prefix + "options.ignore"},
				},
			},
			{
				Key: "history_days", Type: settings.FieldEnum, Group: history, Label: prefix + "history_days", Help: prefix + "history_days_help",
				Default: json.RawMessage(`"30"`), Options: historyDays,
			},
		},
	}), nil
}
