package turnstile_test

import (
	"strings"
	"testing"
)

func TestPrivacyLocalizesDescription(t *testing.T) {
	v := newVerifier(t, testDeps(nil))
	english := []string{"IP address", "join request", "token", "identifier for this verification"}
	for _, tc := range []struct {
		lang string
		data []string
	}{
		{"en", english},
		{"zh-Hans", []string{"IP 地址", "入群申请", "令牌", "本次验证的标识"}},
		{"fr", english},
	} {
		t.Run(tc.lang, func(t *testing.T) {
			got := v.Privacy(tc.lang)
			if got.Name != "Cloudflare Turnstile" || got.PolicyURL != "https://www.cloudflare.com/turnstile-privacy-policy/" {
				t.Errorf("privacy name and policy = %q, %q", got.Name, got.PolicyURL)
			}
			for _, item := range tc.data {
				if !strings.Contains(got.Data, item) {
					t.Errorf("privacy data = %q, want it to mention %q", got.Data, item)
				}
			}
		})
	}
}
