package config

import (
	"encoding/base64"
	"errors"
	"fmt"
	"net/url"
	"strings"
	"time"
)

// Internal tuning fixed in code.
const (
	TelegramSettleTimeout   = 5 * time.Second
	TelegramTransientBudget = 2 * time.Minute
	TelegramPoisonThreshold = 3

	StoreCacheKiB           = 8000
	StoreCheckpointInterval = 500 * time.Millisecond
	// StoreWriteQueue holds DispatchShards × DispatchTicketsPerShard writes.
	StoreWriteQueue = 4096

	DispatchShards           = 4
	DispatchInbox            = 512
	DispatchTicketsPerShard  = 1024
	DispatchMailboxPerEntity = 16

	SenderWorkers           = 128
	SenderReservedDeadline  = 32
	SenderReservedDecision  = 16
	SenderCapInteractive    = 32
	SenderCapBackground     = 32
	SenderMessageWorkers    = 32
	SenderWeightDeadline    = 8
	SenderWeightDecision    = 4
	SenderWeightInteractive = 2
	SenderWeightBackground  = 1
	SenderChatQueue         = 256
	SenderRaidWeight        = 0.25
	SenderMaxRetries        = 4

	GuardPresentBudget    = 8 * time.Second
	GuardBacklogCutoff    = 9 * time.Second
	GuardMaxActivePerChat = 2000
	GuardMaxActiveTotal   = 100000

	TurnstileTimeout     = 5 * time.Second
	TurnstileConcurrency = 64

	// MemoryLimitBytes applies unless GOMEMLIMIT is set.
	MemoryLimitBytes = 300 << 20
)

type Config struct {
	Telegram   TelegramConfig   `toml:"telegram"`
	HTTP       HTTPConfig       `toml:"http"`
	Admin      AdminConfig      `toml:"admin"`
	Log        LogConfig        `toml:"log"`
	Store      StoreConfig      `toml:"store"`
	Sender     SenderConfig     `toml:"sender"`
	Turnstile  TurnstileConfig  `toml:"turnstile"`
	Security   SecurityConfig   `toml:"security"`
	Tenant     TenantConfig     `toml:"tenant"`
	Maintainer MaintainerConfig `toml:"maintainer"`
	Update     UpdateConfig     `toml:"update"`
	Ads        AdsConfig        `toml:"ads"`
	Stats      StatsConfig      `toml:"stats"`
	Retention  RetentionConfig  `toml:"retention"`
}

type TelegramConfig struct {
	Token       Secret   `toml:"token"`
	APIServer   string   `toml:"api_server"`
	PollTimeout Duration `toml:"poll_timeout"`
	Commands    bool     `toml:"commands"`
}

type HTTPConfig struct {
	Listen             string  `toml:"listen"`
	PublicBaseURL      string  `toml:"public_base_url"`
	TrustedProxyHeader string  `toml:"trusted_proxy_header"`
	MaxInflight        int     `toml:"max_inflight"`
	IPRPS              float64 `toml:"ip_rps"`
	IPBurst            int     `toml:"ip_burst"`
	UserRPS            float64 `toml:"user_rps"`
	UserBurst          int     `toml:"user_burst"`
}

// PublicHost is the lowercased host of a validated PublicBaseURL.
func (c HTTPConfig) PublicHost() string {
	u, err := url.Parse(c.PublicBaseURL)
	if err != nil {
		return ""
	}
	return strings.ToLower(u.Hostname())
}

type AdminConfig struct {
	Listen string `toml:"listen"`
}

type LogConfig struct {
	Level  string `toml:"level"`
	Format string `toml:"format"`
}

type StoreConfig struct {
	Dir        string `toml:"dir"`
	BackupKeep int    `toml:"backup_keep"`
}

type SenderConfig struct {
	MessageRPS   float64 `toml:"message_rps"`
	MessageBurst int     `toml:"message_burst"`
}

type TurnstileConfig struct {
	SiteKey string `toml:"site_key"`
	Secret  Secret `toml:"secret"`
}

type SecurityConfig struct {
	HMACKey        Secret   `toml:"hmac_key"`
	InitDataMaxAge Duration `toml:"initdata_max_age"`
}

// HMACKeyBytes returns a fresh 32-byte slice on success. Errors omit the key value.
func (c SecurityConfig) HMACKeyBytes() ([]byte, error) {
	const keySize = 32
	key := c.HMACKey.Reveal()
	if strings.TrimSpace(key) == "" {
		return nil, errors.New("security.hmac_key: is required")
	}
	for _, encoding := range [...]*base64.Encoding{base64.StdEncoding, base64.RawStdEncoding, base64.URLEncoding, base64.RawURLEncoding} {
		decoded, err := encoding.DecodeString(key)
		if err != nil {
			continue
		}
		if len(decoded) != keySize {
			return nil, errors.New("security.hmac_key: must decode to exactly 32 bytes")
		}
		return decoded, nil
	}
	return nil, errors.New("security.hmac_key: must be base64 encoded")
}

type TenantConfig struct {
	AcceptNewChats bool     `toml:"accept_new_chats"`
	IdleLeaveAfter Duration `toml:"idle_leave_after"`
}

type MaintainerConfig struct {
	UserIDs []int64 `toml:"user_ids"`
}

type UpdateConfig struct {
	Check bool `toml:"check"`
}

type AdsConfig struct {
	// ServiceURL is the message classifier service. Empty turns ad blocking off.
	ServiceURL string `toml:"service_url"`
}

type StatsConfig struct {
	Timezone string `toml:"timezone"`
}

func (c StatsConfig) Location() (*time.Location, error) {
	if c.Timezone == "" || c.Timezone == "Local" {
		return nil, errors.New("stats.timezone: must be an IANA time zone")
	}
	loc, err := time.LoadLocation(c.Timezone)
	if err != nil {
		return nil, fmt.Errorf("stats.timezone: %w", err)
	}
	return loc, nil
}

type RetentionConfig struct {
	SettingsAudit Duration `toml:"settings_audit"`
	DeadLetter    Duration `toml:"dead_letter"`
	RemovedChat   Duration `toml:"removed_chat"`
}

// Default leaves credentials and the Turnstile site key unset for deployment.
func Default() Config {
	return Config{
		Telegram: TelegramConfig{
			APIServer:   "https://api.telegram.org",
			PollTimeout: Duration(25 * time.Second),
			Commands:    true,
		},
		HTTP: HTTPConfig{
			Listen:             "127.0.0.1:8080",
			PublicBaseURL:      "https://yabot.example.com",
			TrustedProxyHeader: "X-Forwarded-For",
			MaxInflight:        2048,
			IPRPS:              20,
			IPBurst:            40,
			UserRPS:            5,
			UserBurst:          10,
		},
		Admin:      AdminConfig{Listen: "127.0.0.1:9090"},
		Log:        LogConfig{Level: "info", Format: "json"},
		Store:      StoreConfig{Dir: "/var/lib/yabot", BackupKeep: 7},
		Sender:     SenderConfig{MessageRPS: 30, MessageBurst: 10},
		Security:   SecurityConfig{InitDataMaxAge: Duration(24 * time.Hour)},
		Tenant:     TenantConfig{AcceptNewChats: true, IdleLeaveAfter: Duration(168 * time.Hour)},
		Maintainer: MaintainerConfig{UserIDs: []int64{}},
		Update:     UpdateConfig{Check: true},
		Stats:      StatsConfig{Timezone: "UTC"},
		Retention: RetentionConfig{
			SettingsAudit: Duration(2160 * time.Hour),
			DeadLetter:    Duration(720 * time.Hour),
			RemovedChat:   Duration(720 * time.Hour),
		},
	}
}
