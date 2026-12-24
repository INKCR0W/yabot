package guard

import (
	"context"
	"encoding/json"
	"errors"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/INKCR0W/yabot/internal/platform/i18n"
	"github.com/INKCR0W/yabot/internal/platform/janitor"
	"github.com/INKCR0W/yabot/internal/platform/store"
	"github.com/INKCR0W/yabot/internal/tenant/erasure"
	"github.com/INKCR0W/yabot/internal/tenant/settings"
)

func TestGuardSettingsRender(t *testing.T) {
	registry, _ := newGuardSettingsRegistry(t)
	handle, err := registerSettings(registry, []string{"test", "turnstile"}, true)
	if err != nil {
		t.Fatal(err)
	}
	registry.Freeze()

	want := Settings{
		Enabled: true, Verifier: "turnstile", Timeout: 300, MaxAttempts: 3,
		OnFail: "decline", OnTimeout: "decline", OnClientFail: "decline", OnAdProfile: "approve",
		RetryCooldown: 600, RaidRate: 5, RaidPolicy: "challenge", HistoryDays: "30",
	}
	if got := handle.Get(-42); got != want {
		t.Errorf("settings defaults = %+v, want %+v", got, want)
	}

	fields := []struct {
		key      string
		typ      settings.FieldType
		value    string
		options  []string
		min, max int64
		step     int64
	}{
		{key: "enabled", typ: settings.FieldBool, value: `true`},
		{key: "verifier", typ: settings.FieldEnum, value: `"turnstile"`, options: []string{"test", "turnstile"}},
		{key: "timeout", typ: settings.FieldDuration, value: `300`, min: 60, max: 1800},
		{key: "max_attempts", typ: settings.FieldInt, value: `3`, min: 1, max: 5},
		{key: "on_fail", typ: settings.FieldEnum, value: `"decline"`, options: []string{"decline", "queue"}},
		{key: "on_timeout", typ: settings.FieldEnum, value: `"decline"`, options: []string{"decline", "queue"}},
		{key: "on_client_fail", typ: settings.FieldEnum, value: `"decline"`, options: []string{"decline", "queue"}},
		{key: "on_ad_profile", typ: settings.FieldEnum, value: `"approve"`, options: []string{"approve", "queue", "decline"}},
		{key: "retry_cooldown", typ: settings.FieldDuration, value: `600`, min: 0, max: 3600, step: 300},
		{key: "raid_rate", typ: settings.FieldInt, value: `5`, min: 1, max: 50},
		{key: "raid_policy", typ: settings.FieldEnum, value: `"challenge"`, options: []string{"challenge", "queue", "decline", "ignore"}},
		{key: "history_days", typ: settings.FieldEnum, value: `"30"`, options: []string{"1", "3", "7", "14", "30"}},
	}
	for _, locale := range []struct{ lang, title, customVerifier string }{
		{i18n.En, "Join request verification", "Custom verifier"},
		{i18n.ZhHans, "入群验证", "自定义验证器"},
	} {
		t.Run(locale.lang, func(t *testing.T) {
			rendered := registry.Render(-42, locale.lang)
			if len(rendered.Specs) != 1 {
				t.Fatalf("expected a single settings spec, got %+v", rendered)
			}
			spec := rendered.Specs[0]
			if spec.Feature != "guard" || spec.Title != locale.title {
				t.Errorf("rendered feature and title = %q, %q", spec.Feature, spec.Title)
			}
			groups := make(map[string]bool)
			for _, group := range spec.Groups {
				checkGuardTranslation(t, group.ID, group.Title)
				groups[group.ID] = true
			}
			if len(spec.Fields) != len(fields) || len(spec.Values) != len(fields) {
				t.Fatalf("rendered %d fields and %d values, want %d each", len(spec.Fields), len(spec.Values), len(fields))
			}
			for index, field := range fields {
				got := spec.Fields[index]
				if got.Key != field.key {
					t.Errorf("field at index %d is %q, want %q", index, got.Key, field.key)
					continue
				}
				if got.Type != field.typ || string(got.Default) != field.value || string(spec.Values[field.key]) != field.value {
					t.Errorf("field %q has wrong type or default: %+v, value %s", field.key, got, spec.Values[field.key])
				}
				if !groups[got.Group] {
					t.Errorf("field %q uses an unknown group %q", field.key, got.Group)
				}
				checkGuardTranslation(t, field.key, got.Label)
				checkGuardTranslation(t, field.key, got.Help)
				if field.typ == settings.FieldDuration || field.typ == settings.FieldInt {
					if got.Min == nil || got.Max == nil || *got.Min != field.min || *got.Max != field.max || got.Step != field.step {
						t.Errorf("field %q has wrong bounds or step: %+v", field.key, got)
					}
				}
				var options []string
				for _, option := range got.Options {
					checkGuardTranslation(t, field.key, option.Label)
					options = append(options, option.Value)
					if option.Value == "test" && option.Label != locale.customVerifier {
						t.Errorf("custom verifier label = %q, want %q", option.Label, locale.customVerifier)
					}
				}
				if !slices.Equal(options, field.options) {
					t.Errorf("field %q options = %v, want %v", field.key, options, field.options)
				}
			}
		})
	}
}

func TestAdProfileSettingNeedsAClassifier(t *testing.T) {
	registry, _ := newGuardSettingsRegistry(t)
	handle, err := registerSettings(registry, []string{"turnstile"}, false)
	if err != nil {
		t.Fatal(err)
	}
	registry.Freeze()
	spec := registry.Render(-42, i18n.En).Specs[0]
	isOffered := slices.ContainsFunc(spec.Fields, func(f settings.RenderedField) bool { return f.Key == "on_ad_profile" })
	if _, hasValue := spec.Values["on_ad_profile"]; isOffered || hasValue || len(spec.Fields) != len(spec.Values) {
		t.Errorf("offered = %t, value = %t, with %d fields and %d values", isOffered, hasValue, len(spec.Fields), len(spec.Values))
	}
	if got := handle.Get(-42).OnAdProfile; got != "approve" {
		t.Errorf("default = %q, want approve", got)
	}
}

func TestGuardSettingsWithoutTurnstile(t *testing.T) {
	registry, _ := newGuardSettingsRegistry(t)
	handle, err := registerSettings(registry, []string{"first", "second"}, true)
	if err != nil {
		t.Fatal(err)
	}
	registry.Freeze()
	if got := handle.Get(-42).Verifier; got != "first" {
		t.Errorf("default verifier = %q, want first registered kind", got)
	}
}

func TestGuardSettingsPatchValidation(t *testing.T) {
	registry, _ := newGuardSettingsRegistry(t)
	handle, err := registerSettings(registry, []string{"turnstile", "test"}, true)
	if err != nil {
		t.Fatal(err)
	}
	registry.Freeze()

	for _, tc := range []struct {
		key   string
		value string
		valid bool
	}{
		{key: "timeout", value: "59"},
		{key: "timeout", value: "60", valid: true},
		{key: "timeout", value: "61", valid: true},
		{key: "timeout", value: "1800", valid: true},
		{key: "timeout", value: "1801"},
		{key: "max_attempts", value: "0"},
		{key: "max_attempts", value: "1", valid: true},
		{key: "max_attempts", value: "5", valid: true},
		{key: "max_attempts", value: "6"},
		{key: "verifier", value: `"test"`, valid: true},
		{key: "verifier", value: `"unregistered"`},
		{key: "on_fail", value: `"approve"`},
		{key: "on_timeout", value: `"approve"`},
		{key: "on_client_fail", value: `"approve"`},
		{key: "retry_cooldown", value: "-1"},
		{key: "retry_cooldown", value: "0", valid: true},
		{key: "retry_cooldown", value: "1"},
		{key: "retry_cooldown", value: "3600", valid: true},
		{key: "retry_cooldown", value: "3601"},
		{key: "raid_rate", value: "0"},
		{key: "raid_rate", value: "1", valid: true},
		{key: "raid_rate", value: "50", valid: true},
		{key: "raid_rate", value: "51"},
		{key: "raid_policy", value: `"queue"`, valid: true},
		{key: "raid_policy", value: `"decline"`, valid: true},
		{key: "raid_policy", value: `"approve"`},
	} {
		t.Run(tc.key+"="+tc.value, func(t *testing.T) {
			const chatID = -42
			before := handle.Get(chatID)
			spec := registry.Render(chatID, i18n.En).Specs[0]
			patch := map[string]json.RawMessage{tc.key: json.RawMessage(tc.value)}
			ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
			defer cancel()
			result, err := handle.Patch(ctx, chatID, settings.Actor{}, patch, spec.ETag, func() bool { return true })
			if tc.valid {
				if err != nil || result.Fields[tc.key].Code != settings.CodeOK || string(result.Values[tc.key]) != tc.value {
					t.Fatalf("patch returned %+v, %v, want accepted %s", result, err, tc.value)
				}
				return
			}
			if !errors.Is(err, settings.ErrInvalid) || result.Fields[tc.key].Code != settings.CodeInvalidValue {
				t.Errorf("patch returned %+v, %v, want invalid value", result, err)
			}
			if got := handle.Get(chatID); got != before {
				t.Errorf("settings after invalid patch = %+v, want %+v", got, before)
			}
		})
	}
}

func TestGuardSettingsKeepsFailurePoliciesIndependent(t *testing.T) {
	registry, _ := newGuardSettingsRegistry(t)
	handle, err := registerSettings(registry, []string{"turnstile"}, true)
	if err != nil {
		t.Fatal(err)
	}
	registry.Freeze()

	type failurePolicies struct{ fail, timeout, clientFail string }
	const chatID = -42
	for _, tc := range []struct {
		name string
		want failurePolicies
	}{
		{"queue_failure_and_client_failure", failurePolicies{"queue", "decline", "queue"}},
		{"queue_timeout_and_client_failure", failurePolicies{"decline", "queue", "queue"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			patch := map[string]json.RawMessage{
				"on_fail":        json.RawMessage(`"` + tc.want.fail + `"`),
				"on_timeout":     json.RawMessage(`"` + tc.want.timeout + `"`),
				"on_client_fail": json.RawMessage(`"` + tc.want.clientFail + `"`),
			}
			etag := registry.Render(chatID, i18n.En).Specs[0].ETag
			ctx, cancel := context.WithTimeout(t.Context(), guardTestWait)
			defer cancel()
			if _, err := registry.Patch(ctx, "guard", chatID, settings.Actor{}, patch, etag, func() bool { return true }); err != nil {
				t.Fatal(err)
			}
			saved := handle.Get(chatID)
			got := failurePolicies{saved.OnFail, saved.OnTimeout, saved.OnClientFail}
			if got != tc.want {
				t.Errorf("saved failure policies = %+v, want %+v", got, tc.want)
			}
		})
	}
}

func newGuardSettingsRegistry(t *testing.T) (*settings.Registry, *store.Store) {
	t.Helper()
	catalog := i18n.New(i18n.Deps{})
	if err := catalog.Register("guard", guardTranslations); err != nil {
		t.Fatal(err)
	}
	db := newGuardTestStore(t, settings.Migrations())
	registry, err := settings.New(settings.Deps{
		Store: db, Catalog: catalog,
		Janitor: janitor.New(janitor.Deps{}), Erasure: erasure.New(), AuditRetention: 90 * 24 * time.Hour,
	})
	if err != nil {
		t.Fatal(err)
	}
	return registry, db
}

func checkGuardTranslation(t *testing.T, key, label string) {
	t.Helper()
	if label == "" || strings.HasPrefix(label, "guard.") {
		t.Errorf("missing translation for %q, got %q", key, label)
	}
}
