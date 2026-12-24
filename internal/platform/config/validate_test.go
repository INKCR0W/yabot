package config

import (
	"bytes"
	"encoding/base64"
	"math"
	"slices"
	"strings"
	"testing"
	"time"
)

func validConfigForValidation() Config {
	c := Default()
	c.Telegram.Token = newSecret("test-token")
	c.Turnstile.SiteKey = "test-site-key"
	c.Turnstile.Secret = newSecret("test-turnstile-secret")
	c.Security.HMACKey = newSecret(base64.StdEncoding.EncodeToString(make([]byte, 32)))
	return c
}

func TestValidateRejectsInvalidFields(t *testing.T) {
	cases := []struct {
		field  string
		change func(*Config)
	}{
		{"telegram.token", func(c *Config) { c.Telegram.Token = Secret{} }},
		{"telegram.api_server", func(c *Config) { c.Telegram.APIServer = "ftp://example.com" }},
		{"telegram.poll_timeout", func(c *Config) { c.Telegram.PollTimeout = 0 }},
		{"http.listen", func(c *Config) { c.HTTP.Listen = "127.0.0.1" }},
		{"http.public_base_url", func(c *Config) { c.HTTP.PublicBaseURL = "http://yabot.example.com" }},
		{"http.trusted_proxy_header", func(c *Config) { c.HTTP.TrustedProxyHeader = " " }},
		{"http.max_inflight", func(c *Config) { c.HTTP.MaxInflight = -1 }},
		{"http.ip_rps", func(c *Config) { c.HTTP.IPRPS = math.Inf(1) }},
		{"http.ip_burst", func(c *Config) { c.HTTP.IPBurst = 0 }},
		{"http.user_rps", func(c *Config) { c.HTTP.UserRPS = math.NaN() }},
		{"http.user_burst", func(c *Config) { c.HTTP.UserBurst = -1 }},
		{"admin.listen", func(c *Config) { c.Admin.Listen = "0.0.0.0:9090" }},
		{"log.level", func(c *Config) { c.Log.Level = "trace" }},
		{"log.format", func(c *Config) { c.Log.Format = "xml" }},
		{"store.dir", func(c *Config) { c.Store.Dir = "" }},
		{"store.backup_keep", func(c *Config) { c.Store.BackupKeep = 0 }},
		{"sender.message_rps", func(c *Config) { c.Sender.MessageRPS = 0 }},
		{"sender.message_burst", func(c *Config) { c.Sender.MessageBurst = 0 }},
		{"turnstile.site_key", func(c *Config) { c.Turnstile.SiteKey = "" }},
		{"turnstile.secret", func(c *Config) { c.Turnstile.Secret = Secret{} }},
		{"security.hmac_key", func(c *Config) { c.Security.HMACKey = Secret{} }},
		{"security.initdata_max_age", func(c *Config) { c.Security.InitDataMaxAge = 0 }},
		{"tenant.idle_leave_after", func(c *Config) { c.Tenant.IdleLeaveAfter = -1 }},
		{"retention.settings_audit", func(c *Config) { c.Retention.SettingsAudit = -1 }},
		{"retention.dead_letter", func(c *Config) { c.Retention.DeadLetter = 0 }},
		{"retention.removed_chat", func(c *Config) { c.Retention.RemovedChat = -1 }},
	}
	for _, tc := range cases {
		t.Run(tc.field, func(t *testing.T) {
			c := validConfigForValidation()
			tc.change(&c)
			requireValidation(t, c, tc.field+": ")
		})
	}
}

func TestValidateFieldBoundaries(t *testing.T) {
	cases := []struct {
		name   string
		change func(*Config)
		want   string
	}{
		{"empty statistics zone", func(c *Config) { c.Stats.Timezone = "" }, "stats.timezone:"},
		{"host statistics zone", func(c *Config) { c.Stats.Timezone = "Local" }, "stats.timezone:"},
		{"unknown statistics zone", func(c *Config) { c.Stats.Timezone = "Invalid/Zone" }, "stats.timezone:"},
		{"named statistics zone", func(c *Config) { c.Stats.Timezone = "Asia/Singapore" }, ""},
		{"poll exactly 50 seconds", func(c *Config) { c.Telegram.PollTimeout = Duration(50 * time.Second) }, ""},
		{"poll above 50 seconds", func(c *Config) { c.Telegram.PollTimeout = Duration(51 * time.Second) }, "telegram.poll_timeout: must be <= 50s"},
		{"poll fractional seconds", func(c *Config) { c.Telegram.PollTimeout = Duration(1500 * time.Millisecond) }, "telegram.poll_timeout: must be a whole number of seconds"},
		{"Telegram must be absolute", func(c *Config) { c.Telegram.APIServer = "//example.com" }, "telegram.api_server: "},
		{"public URL must be absolute", func(c *Config) { c.HTTP.PublicBaseURL = "/app" }, "http.public_base_url: "},
		{"public URL must have a hostname", func(c *Config) { c.HTTP.PublicBaseURL = "https://:443/" }, "http.public_base_url: "},
		{"admin custom port", func(c *Config) { c.Admin.Listen = "127.0.0.1:9191" }, ""},
		{"admin missing port", func(c *Config) { c.Admin.Listen = "127.0.0.1" }, "admin.listen: "},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			c := validConfigForValidation()
			tc.change(&c)
			requireValidation(t, c, tc.want)
		})
	}
}

func TestValidateMaintainerUserIDs(t *testing.T) {
	cases := []struct {
		name string
		ids  []int64
		want string
	}{
		{"empty list", []int64{}, ""},
		{"positive distinct IDs", []int64{1, math.MaxInt64}, ""},
		{"zero ID", []int64{1, 0}, "maintainer.user_ids: ID at index 1 must be > 0"},
		{"negative ID", []int64{-1, 1}, "maintainer.user_ids: ID at index 0 must be > 0"},
		{"duplicate ID", []int64{1, 2, 1}, "maintainer.user_ids: ID at index 2 duplicates an earlier ID"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			c := validConfigForValidation()
			c.Maintainer.UserIDs = tc.ids
			requireValidation(t, c, tc.want)
		})
	}
}

func TestValidateListeners(t *testing.T) {
	listeners := []struct {
		field string
		set   func(*Config, string)
	}{
		{"http.listen", func(c *Config, value string) { c.HTTP.Listen = value }},
		{"admin.listen", func(c *Config, value string) {
			c.HTTP.Listen = "127.0.0.1:8081"
			c.Admin.Listen = value
		}},
	}
	cases := []struct {
		addr string
		want string
	}{
		{"0.0.0.0:8080", "host must be the IPv4 literal 127.0.0.1"},
		{":8080", "host must be the IPv4 literal 127.0.0.1"},
		{"[::]:8080", "host must be the IPv4 literal 127.0.0.1"},
		{"192.0.2.1:8080", "host must be the IPv4 literal 127.0.0.1"},
		{"localhost:8080", "host must be the IPv4 literal 127.0.0.1"},
		{"127.0.0.1:8080", ""},
		{"127.1.2.3:8080", "host must be the IPv4 literal 127.0.0.1"},
		{"[::1]:8080", "host must be the IPv4 literal 127.0.0.1"},
		{"[::ffff:127.0.0.1]:8080", "host must be the IPv4 literal 127.0.0.1"},
		{"[127.0.0.1]:8080", "host must be the IPv4 literal 127.0.0.1"},
		{"127.0.0.1:1", ""},
		{"127.0.0.1:65535", ""},
		{"127.0.0.1:65536", "port must be a decimal number"},
		{"127.0.0.1:0", "port must be a decimal number"},
		{"127.0.0.1:http", "port must be a decimal number"},
		{"127.0.0.1:", "port must be a decimal number"},
		{"127.0.0.1:+8080", "port must be a decimal number"},
		{"127.0.0.1:-1", "port must be a decimal number"},
		{"127.0.0.1:8_080", "port must be a decimal number"},
	}
	for _, listener := range listeners {
		for _, tc := range cases {
			t.Run(listener.field+"/"+tc.addr, func(t *testing.T) {
				c := validConfigForValidation()
				listener.set(&c, tc.addr)
				want := tc.want
				if want != "" {
					want = listener.field + ": " + want
				}
				requireValidation(t, c, want)
			})
		}
	}
}

func TestValidateTrustedProxyHeader(t *testing.T) {
	cases := []struct {
		header string
		want   string
	}{
		{"X-Forwarded-For", ""},
		{"Aa09!#$%&'*+-.^_`|~", ""},
		{"", "http.trusted_proxy_header: "},
		{"X Forwarded For", "http.trusted_proxy_header: "},
		{"X-Forwarded-For:", "http.trusted_proxy_header: "},
		{"X-Forwarded\r\nFor", "http.trusted_proxy_header: "},
		{"X-Request\u2013ID", "http.trusted_proxy_header: "},
	}
	for _, tc := range cases {
		t.Run(tc.header, func(t *testing.T) {
			c := validConfigForValidation()
			c.HTTP.TrustedProxyHeader = tc.header
			requireValidation(t, c, tc.want)
		})
	}
}

func TestValidateEndpointURLs(t *testing.T) {
	endpoints := []struct {
		field string
		set   func(*Config, string)
	}{
		{"telegram.api_server", func(c *Config, value string) { c.Telegram.APIServer = value }},
		{"http.public_base_url", func(c *Config, value string) { c.HTTP.PublicBaseURL = value }},
	}
	suffixes := []string{":", ":0", ":65536", ":https", "?", "?a=b", "#", "#section", "@yabot.example.com"}
	for _, endpoint := range endpoints {
		for _, suffix := range suffixes {
			t.Run(endpoint.field+"/"+suffix, func(t *testing.T) {
				c := validConfigForValidation()
				endpoint.set(&c, "https://yabot.example.com"+suffix)
				requireValidation(t, c, endpoint.field+": ")
			})
		}
	}
	cases := []struct {
		name   string
		change func(*Config)
		want   string
	}{
		{"Telegram IPv6 with proxy prefix", func(c *Config) { c.Telegram.APIServer = "http://[::1]:8081/telegram" }, ""},
		{"Telegram rejects invalid IP literal", func(c *Config) { c.Telegram.APIServer = "http://[example.com]:8081" }, "telegram.api_server: "},
		{"Telegram rejects invalid DNS labels", func(c *Config) { c.Telegram.APIServer = "https://api..example.com" }, "telegram.api_server: "},
		{"Telegram rejects whitespace", func(c *Config) { c.Telegram.APIServer = "https://example.com/api path" }, "telegram.api_server: "},
		{"public origin permits port and slash", func(c *Config) { c.HTTP.PublicBaseURL = "https://yabot.example.com:8443/" }, ""},
		{"public origin rejects path prefix", func(c *Config) { c.HTTP.PublicBaseURL = "https://yabot.example.com/miniapp" }, "http.public_base_url: "},
		{"public origin rejects encoded path", func(c *Config) { c.HTTP.PublicBaseURL = "https://yabot.example.com/%2F" }, "http.public_base_url: "},
		{"public origin rejects IPv6 host", func(c *Config) { c.HTTP.PublicBaseURL = "https://[2001:db8::1]/" }, "http.public_base_url: "},
		{"public origin rejects trailing dot", func(c *Config) { c.HTTP.PublicBaseURL = "https://yabot.example.com./" }, "http.public_base_url: "},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			c := validConfigForValidation()
			tc.change(&c)
			requireValidation(t, c, tc.want)
		})
	}
}

func TestValidateTelegramAPIServerTransport(t *testing.T) {
	const remoteHTTP = "telegram.api_server: HTTP is only allowed for localhost or a loopback IP"
	cases := []struct {
		url  string
		want string
	}{
		{"https://api.telegram.org", ""},
		{"https://example.com:8443/bot-api", ""},
		{"http://api.telegram.org", remoteHTTP},
		{"http://localhost.example.com:8081", remoteHTTP},
		{"http://LOCALHOST:8081", remoteHTTP},
		{"http://192.0.2.1:8081", remoteHTTP},
		{"http://[2001:db8::1]:8081", remoteHTTP},
		{"http://127.0.0.1:8081", ""},
		{"http://127.1.2.3:8081", ""},
		{"http://localhost:8081", ""},
		{"http://[::1]:8081", ""},
	}
	for _, tc := range cases {
		t.Run(tc.url, func(t *testing.T) {
			c := validConfigForValidation()
			c.Telegram.APIServer = tc.url
			requireValidation(t, c, tc.want)
		})
	}
}

func TestValidateAdsServiceURL(t *testing.T) {
	const rejected = "ads.service_url: must be empty or an HTTP URL without a path on localhost or a loopback IP"
	for value, want := range map[string]string{
		"":                             "",
		"http://127.0.0.1:8090":        "",
		"http://localhost:8090/":       "",
		"http://[::1]:8090":            "",
		"https://127.0.0.1:8090":       rejected,
		"http://192.0.2.1:8090":        rejected,
		"http://ads.example.com":       rejected,
		"http://127.0.0.1:8090/v1":     rejected,
		"http://127.0.0.1:8090?key=1":  rejected,
		"http://user@127.0.0.1:8090":   rejected,
		"127.0.0.1:8090":               rejected,
		"http://127.0.0.1:8090/#check": rejected,
	} {
		t.Run(value, func(t *testing.T) {
			c := validConfigForValidation()
			c.Ads.ServiceURL = value
			requireValidation(t, c, want)
		})
	}
}

func TestValidateLocalValues(t *testing.T) {
	cases := []struct {
		name   string
		change func(*Config)
		want   string
	}{
		{"data directory allows spaces", func(c *Config) { c.Store.Dir = "/var/lib/yabot data" }, ""},
		{"data directory rejects NUL", func(c *Config) { c.Store.Dir = "/var/lib/yabot\x00" }, "store.dir: "},
		{"Telegram token rejects whitespace", func(c *Config) { c.Telegram.Token = newSecret("test\n-token") }, "telegram.token: "},
		{"Telegram token rejects URL delimiters", func(c *Config) { c.Telegram.Token = newSecret("test/token") }, "telegram.token: "},
		{"Turnstile site key rejects whitespace", func(c *Config) { c.Turnstile.SiteKey = "test key" }, "turnstile.site_key: "},
		{"Turnstile secret rejects controls", func(c *Config) { c.Turnstile.Secret = newSecret("test\x00secret") }, "turnstile.secret: "},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			c := validConfigForValidation()
			tc.change(&c)
			requireValidation(t, c, tc.want)
		})
	}
}

func TestHMACKeyBytes(t *testing.T) {
	keyBytes := bytes.Repeat([]byte{0xff, 0xef}, 16)
	cases := []struct {
		name string
		key  string
		want string
	}{
		{"standard", base64.StdEncoding.EncodeToString(keyBytes), ""},
		{"raw standard", base64.RawStdEncoding.EncodeToString(keyBytes), ""},
		{"URL-safe", base64.URLEncoding.EncodeToString(keyBytes), ""},
		{"raw URL-safe", base64.RawURLEncoding.EncodeToString(keyBytes), ""},
		{"unset", "", "security.hmac_key: is required"},
		{"blank", " \t ", "security.hmac_key: is required"},
		{"invalid alphabet", "bad-test-key#", "security.hmac_key: must be base64 encoded"},
		{"short", base64.StdEncoding.EncodeToString(keyBytes[:31]), "security.hmac_key: must decode to exactly 32 bytes"},
		{"long", base64.StdEncoding.EncodeToString(append(bytes.Clone(keyBytes), 0)), "security.hmac_key: must decode to exactly 32 bytes"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			c := validConfigForValidation()
			c.Security.HMACKey = newSecret(tc.key)
			validationErr := requireValidation(t, c, tc.want)
			decoded, err := c.Security.HMACKeyBytes()
			if tc.want != "" {
				if tc.key != "" && strings.Contains(validationErr.Error(), tc.key) {
					t.Error("Validate error exposed the HMAC key")
				}
				if err == nil || !strings.Contains(err.Error(), tc.want) {
					t.Fatalf("HMACKeyBytes did not return an error containing %q", tc.want)
				}
				if tc.key != "" && strings.Contains(err.Error(), tc.key) {
					t.Error("HMACKeyBytes error exposed the HMAC key")
				}
				if decoded != nil {
					t.Error("HMACKeyBytes returned key data on error")
				}
				return
			}
			if err != nil || !bytes.Equal(decoded, keyBytes) {
				t.Fatal("HMACKeyBytes did not return the expected key")
			}
			second, err := c.Security.HMACKeyBytes()
			if err != nil {
				t.Fatal("second HMACKeyBytes call failed")
			}
			decoded[0] ^= 0xff
			if !bytes.Equal(second, keyBytes) {
				t.Error("HMACKeyBytes did not return independent key bytes")
			}
		})
	}
}

func TestValidateCrossChecks(t *testing.T) {
	cases := []struct {
		name   string
		change func(*Config)
		want   string
	}{
		{"message rate at the worker limit", func(c *Config) { c.Sender.MessageRPS = 71 }, ""},
		{"message rate above the worker limit", func(c *Config) { c.Sender.MessageRPS = 72 }, "sender.message_rps: must be <= 32 message workers"},
		{"listeners cannot share the same socket", func(c *Config) { c.Admin.Listen = "127.0.0.1:08080" }, "admin.listen: must not use the same address and port as http.listen"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			c := validConfigForValidation()
			tc.change(&c)
			requireValidation(t, c, tc.want)
		})
	}
}

func TestValidateReportsIndependentConflicts(t *testing.T) {
	cases := []struct {
		name   string
		change func(*Config)
		want   []string
	}{
		{"forbidden listen spelling and duplicate socket", func(c *Config) {
			c.Admin.Listen = "[127.0.0.1]:08080"
		}, []string{"admin.listen: host must be the IPv4 literal 127.0.0.1 for the local listener", "admin.listen: must not use the same address and port as http.listen"}},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			c := validConfigForValidation()
			tc.change(&c)
			err := c.Validate()
			if err == nil {
				t.Fatalf("Validate succeeded, want errors %q", tc.want)
			}
			messages := strings.Split(err.Error(), "\n")
			for _, want := range tc.want {
				if !slices.Contains(messages, want) {
					t.Errorf("Validate returned %v, missing error %q", err, want)
				}
			}
		})
	}
}

func TestValidateJoinsErrors(t *testing.T) {
	c := Default()
	c.HTTP.Listen = "invalid"
	c.Sender.MessageRPS = 100
	err := c.Validate()
	if err == nil {
		t.Fatal("Validate accepted a configuration with multiple errors")
	}
	for _, field := range []string{
		"telegram.token", "http.listen", "turnstile.site_key", "turnstile.secret", "security.hmac_key",
		"sender.message_rps",
	} {
		if !strings.Contains(err.Error(), field+": ") {
			t.Errorf("missing %s error in %v", field, err)
		}
	}
}

func requireValidation(t *testing.T, c Config, want string) error {
	t.Helper()
	err := c.Validate()
	if want == "" {
		if err != nil {
			t.Fatalf("Validate returned %v, want success", err)
		}
	} else if err == nil || !strings.Contains(err.Error(), want) {
		t.Fatalf("Validate returned %v, want an error containing %q", err, want)
	}
	return err
}
