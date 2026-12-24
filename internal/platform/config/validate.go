package config

import (
	"errors"
	"fmt"
	"math"
	"net"
	"net/netip"
	"net/url"
	"strconv"
	"strings"
	"time"
	"unicode"
)

// Validate joins field and cross-field validation errors.
func (c *Config) Validate() error {
	var errs validationErrors
	errs.validateTelegram(c.Telegram)
	errs.validateHTTP(c.HTTP)
	errs.validateListeners(c.HTTP.Listen, c.Admin.Listen)
	errs.validateLog(c.Log)
	errs.validateStore(c.Store)
	errs.validateSender(c.Sender)
	errs.validateTurnstile(c.Turnstile)
	errs.validateSecurity(c.Security)
	errs.positiveDuration("tenant.idle_leave_after", c.Tenant.IdleLeaveAfter)
	errs.validateMaintainer(c.Maintainer)
	errs.validateAds(c.Ads)
	if _, err := c.Stats.Location(); err != nil {
		errs = append(errs, err)
	}
	errs.positiveDuration("retention.settings_audit", c.Retention.SettingsAudit)
	errs.positiveDuration("retention.dead_letter", c.Retention.DeadLetter)
	errs.positiveDuration("retention.removed_chat", c.Retention.RemovedChat)
	return errors.Join(errs...)
}

type validationErrors []error

func (e *validationErrors) add(path, message string) {
	*e = append(*e, fmt.Errorf("%s: %s", path, message))
}

func (e *validationErrors) require(ok bool, path, message string) {
	if !ok {
		e.add(path, message)
	}
}

func (e *validationErrors) validateCredential(path, value string) {
	e.require(strings.TrimSpace(value) != "", path, "is required")
	e.require(!strings.ContainsFunc(value, isSpaceOrControl), path, "must not contain whitespace or control characters")
}

func (e *validationErrors) positiveInt(path string, value int) {
	e.require(value > 0, path, "must be > 0")
}

func (e *validationErrors) positiveDuration(path string, value Duration) {
	e.require(value > 0, path, "must be > 0")
}

func (e *validationErrors) positiveRate(path string, value float64) {
	e.require(isPositiveFinite(value), path, "must be finite and > 0")
}

func isPositiveFinite(value float64) bool {
	return value > 0 && !math.IsInf(value, 1)
}

func (e *validationErrors) validateTelegram(c TelegramConfig) {
	const maxPollTimeout = 50 * time.Second
	const pollTimeoutPath = "telegram.poll_timeout"
	const apiServerPath = "telegram.api_server"
	token := c.Token.Reveal()
	e.validateCredential("telegram.token", token)
	e.require(!strings.ContainsAny(token, `/\?#%`), "telegram.token", "must be safe to use in the Bot API URL path")
	apiServer, validEndpoint := parseEndpointURL(c.APIServer)
	e.require(validEndpoint && (apiServer.Scheme == "http" || apiServer.Scheme == "https"),
		apiServerPath, "must be an absolute HTTP or HTTPS URL with a valid host and optional port, without credentials, query, or fragment")
	if apiServer != nil && apiServer.Scheme == "http" {
		// Go's default HTTP proxy bypass recognizes the exact spelling localhost.
		e.require(isLoopbackHost(apiServer.Hostname()), apiServerPath,
			"HTTP is only allowed for localhost or a loopback IP because the Bot API URL contains the token")
	}
	e.positiveDuration(pollTimeoutPath, c.PollTimeout)
	e.require(c.PollTimeout.Std() <= maxPollTimeout, pollTimeoutPath, "must be <= 50s")
	e.require(c.PollTimeout.Std()%time.Second == 0, pollTimeoutPath, "must be a whole number of seconds")
}

func isLoopbackHost(host string) bool {
	ip, err := netip.ParseAddr(host)
	return host == "localhost" || (err == nil && ip.IsLoopback())
}

func (e *validationErrors) validateHTTP(c HTTPConfig) {
	e.require(isHTTPFieldName(c.TrustedProxyHeader), "http.trusted_proxy_header", "must be a valid HTTP field name")
	e.positiveInt("http.max_inflight", c.MaxInflight)
	e.positiveRate("http.ip_rps", c.IPRPS)
	e.positiveInt("http.ip_burst", c.IPBurst)
	e.positiveRate("http.user_rps", c.UserRPS)
	e.positiveInt("http.user_burst", c.UserBurst)

	publicURL, validEndpoint := parseEndpointURL(c.PublicBaseURL)
	// Turnstile reports a bare hostname, so the public host must be one too.
	e.require(validEndpoint && publicURL.Scheme == "https" && isBareHostname(publicURL.Hostname()) &&
		(publicURL.EscapedPath() == "" || publicURL.EscapedPath() == "/"),
		"http.public_base_url", "must be an HTTPS origin with an optional trailing slash")
}

// A parsed host can be checked independently of other endpoint URL requirements.
func parseEndpointURL(value string) (*url.URL, bool) {
	parsed, err := url.Parse(value)
	if err != nil {
		return nil, false
	}
	host := parsed.Hostname()
	if strings.HasPrefix(parsed.Host, "[") {
		ip, err := netip.ParseAddr(host)
		if err != nil || !ip.Is6() {
			return nil, false
		}
		host = "[" + host + "]"
	} else if !isBareHostname(strings.TrimSuffix(host, ".")) {
		return nil, false
	}
	valid := parsed.IsAbs() && parsed.User == nil && !parsed.ForceQuery && parsed.RawQuery == "" &&
		!strings.Contains(value, "#") && !strings.ContainsFunc(value, isSpaceOrControl) &&
		(parsed.Host == host || parsePort(parsed.Port()) != 0)
	return parsed, valid
}

func (e *validationErrors) validateListeners(httpListen, adminListen string) {
	httpAddr := e.validateListenAddress("http.listen", httpListen)
	adminAddr := e.validateListenAddress("admin.listen", adminListen)
	if httpAddr.IsValid() && httpAddr == adminAddr {
		e.add("admin.listen", "must not use the same address and port as http.listen")
	}
}

func (e *validationErrors) validateListenAddress(path, value string) netip.AddrPort {
	host, port, err := net.SplitHostPort(value)
	if err != nil {
		e.add(path, "must be in 127.0.0.1:port form for the local IPv4 listener")
		return netip.AddrPort{}
	}
	portNumber := parsePort(port)
	e.require(strings.HasPrefix(value, "127.0.0.1:"), path, "host must be the IPv4 literal 127.0.0.1 for the local listener")
	e.require(portNumber != 0, path, "port must be a decimal number in 1–65535")
	ip, err := netip.ParseAddr(host)
	if err != nil || portNumber == 0 {
		return netip.AddrPort{}
	}
	return netip.AddrPortFrom(ip.Unmap(), uint16(portNumber))
}

func parsePort(value string) uint64 {
	port, err := strconv.ParseUint(value, 10, 16)
	if err != nil {
		return 0
	}
	return port
}

func isHTTPFieldName(value string) bool {
	const tokenPunctuation = "!#$%&'*+-.^_`|~"
	for i := range len(value) {
		b := value[i]
		if !isASCIIAlphanumeric(b) && !strings.ContainsRune(tokenPunctuation, rune(b)) {
			return false
		}
	}
	return value != ""
}

func isBareHostname(value string) bool {
	if len(value) > 253 {
		return false
	}
	for label := range strings.SplitSeq(value, ".") {
		if len(label) == 0 || len(label) > 63 || !isASCIIAlphanumeric(label[0]) || !isASCIIAlphanumeric(label[len(label)-1]) {
			return false
		}
		for i := 1; i < len(label)-1; i++ {
			if !isASCIIAlphanumeric(label[i]) && label[i] != '-' {
				return false
			}
		}
	}
	return true
}

func isASCIIAlphanumeric(b byte) bool {
	return 'a' <= b && b <= 'z' || 'A' <= b && b <= 'Z' || '0' <= b && b <= '9'
}

func isSpaceOrControl(r rune) bool {
	return unicode.IsSpace(r) || unicode.IsControl(r)
}

func (e *validationErrors) validateLog(c LogConfig) {
	switch c.Level {
	case "debug", "info", "warn", "error":
	default:
		e.add("log.level", "must be debug, info, warn, or error")
	}
	e.require(c.Format == "json" || c.Format == "text", "log.format", "must be json or text")
}

func (e *validationErrors) validateStore(store StoreConfig) {
	e.require(strings.TrimSpace(store.Dir) != "", "store.dir", "is required")
	e.require(!strings.ContainsRune(store.Dir, 0), "store.dir", "must not contain NUL characters")
	e.positiveInt("store.backup_keep", store.BackupKeep)
}

func (e *validationErrors) validateSender(c SenderConfig) {
	const (
		telegramP99RTTSeconds = 0.3
		workerSafetyFactor    = 1.5
	)
	e.positiveRate("sender.message_rps", c.MessageRPS)
	e.positiveInt("sender.message_burst", c.MessageBurst)
	// The fixed message workers must keep up with the rate at the p99 Telegram round trip.
	e.require(c.MessageRPS*telegramP99RTTSeconds*workerSafetyFactor <= SenderMessageWorkers,
		"sender.message_rps", "must be <= 32 message workers / (0.3 × 1.5), about 71")
}

func (e *validationErrors) validateTurnstile(c TurnstileConfig) {
	e.validateCredential("turnstile.site_key", c.SiteKey)
	e.validateCredential("turnstile.secret", c.Secret.Reveal())
}

func (e *validationErrors) validateSecurity(c SecurityConfig) {
	e.positiveDuration("security.initdata_max_age", c.InitDataMaxAge)
	if _, err := c.HMACKeyBytes(); err != nil {
		*e = append(*e, err)
	}
}

func (e *validationErrors) validateAds(c AdsConfig) {
	if c.ServiceURL == "" {
		return
	}
	service, validEndpoint := parseEndpointURL(c.ServiceURL)
	// Messages are sent without encryption or credentials, so the service must be on this host.
	e.require(validEndpoint && service.Scheme == "http" && isLoopbackHost(service.Hostname()) &&
		(service.EscapedPath() == "" || service.EscapedPath() == "/"),
		"ads.service_url", "must be empty or an HTTP URL without a path on localhost or a loopback IP")
}

func (e *validationErrors) validateMaintainer(c MaintainerConfig) {
	const path = "maintainer.user_ids"
	seen := make(map[int64]struct{}, len(c.UserIDs))
	for index, id := range c.UserIDs {
		if id <= 0 {
			e.add(path, fmt.Sprintf("ID at index %d must be > 0", index))
		}
		if _, duplicate := seen[id]; duplicate {
			e.add(path, fmt.Sprintf("ID at index %d duplicates an earlier ID", index))
		}
		seen[id] = struct{}{}
	}
}
