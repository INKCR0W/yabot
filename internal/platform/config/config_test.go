package config

import (
	"reflect"
	"testing"
	"time"
)

func TestDefault(t *testing.T) {
	cfg := Default()
	tests := []struct {
		field string
		got   any
		want  any
	}{
		{"telegram.token", cfg.Telegram.Token.Reveal(), ""},
		{"telegram.api_server", cfg.Telegram.APIServer, "https://api.telegram.org"},
		{"telegram.poll_timeout", cfg.Telegram.PollTimeout.Std(), 25 * time.Second},
		{"telegram.commands", cfg.Telegram.Commands, true},
		{"http.listen", cfg.HTTP.Listen, "127.0.0.1:8080"},
		{"http.public_base_url", cfg.HTTP.PublicBaseURL, "https://yabot.example.com"},
		{"http.trusted_proxy_header", cfg.HTTP.TrustedProxyHeader, "X-Forwarded-For"},
		{"http.max_inflight", cfg.HTTP.MaxInflight, 2048},
		{"http.ip_rps", cfg.HTTP.IPRPS, 20.0},
		{"http.ip_burst", cfg.HTTP.IPBurst, 40},
		{"http.user_rps", cfg.HTTP.UserRPS, 5.0},
		{"http.user_burst", cfg.HTTP.UserBurst, 10},
		{"admin.listen", cfg.Admin.Listen, "127.0.0.1:9090"},
		{"log.level", cfg.Log.Level, "info"},
		{"log.format", cfg.Log.Format, "json"},
		{"store.dir", cfg.Store.Dir, "/var/lib/yabot"},
		{"store.backup_keep", cfg.Store.BackupKeep, 7},
		{"sender.message_rps", cfg.Sender.MessageRPS, 30.0},
		{"sender.message_burst", cfg.Sender.MessageBurst, 10},
		{"turnstile.site_key", cfg.Turnstile.SiteKey, ""},
		{"turnstile.secret", cfg.Turnstile.Secret.Reveal(), ""},
		{"security.hmac_key", cfg.Security.HMACKey.Reveal(), ""},
		{"security.initdata_max_age", cfg.Security.InitDataMaxAge.Std(), 24 * time.Hour},
		{"tenant.accept_new_chats", cfg.Tenant.AcceptNewChats, true},
		{"tenant.idle_leave_after", cfg.Tenant.IdleLeaveAfter.Std(), 168 * time.Hour},
		{"maintainer.user_ids", cfg.Maintainer.UserIDs, []int64{}},
		{"update.check", cfg.Update.Check, true},
		{"stats.timezone", cfg.Stats.Timezone, "UTC"},
		{"retention.settings_audit", cfg.Retention.SettingsAudit.Std(), 2160 * time.Hour},
		{"retention.dead_letter", cfg.Retention.DeadLetter.Std(), 720 * time.Hour},
		{"retention.removed_chat", cfg.Retention.RemovedChat.Std(), 720 * time.Hour},
	}
	for _, tc := range tests {
		t.Run(tc.field, func(t *testing.T) {
			if !reflect.DeepEqual(tc.got, tc.want) {
				t.Errorf("got %v, want %v", tc.got, tc.want)
			}
		})
	}
}

func TestPublicHost(t *testing.T) {
	c := HTTPConfig{PublicBaseURL: "https://YaBot.Example.COM:8443/"}
	if got := c.PublicHost(); got != "yabot.example.com" {
		t.Errorf("PublicHost() = %q, want yabot.example.com", got)
	}
}
