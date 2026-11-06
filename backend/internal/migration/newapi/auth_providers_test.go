package newapi

import (
	"encoding/json"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestLocalAuthPlanDoesNotHideEnabledExternalProvidersOrConfiguredDrafts(t *testing.T) {
	for _, tc := range []struct {
		key, value, provider string
		enabled              bool
	}{
		{"GitHubOAuthEnabled", "true", "github", true},
		{"LinuxDOOAuthEnabled", "true", "linuxdo", true},
		{"TelegramOAuthEnabled", "true", "telegram", true},
		{"WeChatAuthEnabled", "true", "wechat", true},
		{"GitHubOAuthEnabled", "TRUE", "github", false},
		{"discord.enabled", "TRUE", "discord", true},
		{"oidc.enabled", "1", "oidc", true},
		{"oidc.enabled", "0", "oidc", false},
	} {
		t.Run(tc.key+tc.value, func(t *testing.T) {
			b, m := authBundleFixture(t, map[string]string{tc.key: tc.value})
			p, err := PlanAuth(b, m)
			require.NoError(t, err)
			assert.Equal(t, !tc.enabled, p.Ready)
			if tc.enabled {
				assert.Equal(t, []string{tc.provider}, p.SourceOAuthProviders)
				require.Len(t, p.Findings, 1)
				assert.Equal(t, "SOURCE_OAUTH_PROVIDER_MAPPING_REQUIRED", p.Findings[0].Code)
			} else {
				assert.Empty(t, p.SourceOAuthProviders)
			}
		})
	}
	b, m := authBundleFixture(t, nil)
	obligationRows(t, &b, "custom_oauth_providers", map[string]any{"id": 1, "enabled": false, "client_secret": "private-provider-canary"})
	var err error
	m.BundleSHA256, err = b.Fingerprint()
	require.NoError(t, err)
	p, err := PlanAuth(b, m)
	require.NoError(t, err)
	assert.False(t, p.Ready)
	assert.EqualValues(t, 1, p.SourceCustomOAuthProviders)
	raw, err := json.Marshal(p)
	require.NoError(t, err)
	assert.NotContains(t, string(raw), "private-provider-canary")
}

func TestExternalAuthPlanRefusesAmbiguousRegisteredBooleanAndDuplicateOptions(t *testing.T) {
	b, m := authBundleFixture(t, map[string]string{"oidc.enabled": "not-a-boolean"})
	_, err := PlanAuth(b, m)
	require.ErrorContains(t, err, "prior runtime state cannot be inferred")
	b, m = authBundleFixture(t, nil)
	obligationRows(t, &b, "options", map[string]string{"key": "GitHubOAuthEnabled", "value": "false"}, map[string]string{"key": "GitHubOAuthEnabled", "value": "true"})
	m.BundleSHA256, err = b.Fingerprint()
	require.NoError(t, err)
	_, err = PlanAuth(b, m)
	require.ErrorContains(t, err, "duplicate source external auth")
	b, m = authBundleFixture(t, map[string]string{"GitHubClientSecret": "unused-private-canary", "TurnstileSecretKey": "unused-captcha-canary"})
	p, err := PlanAuth(b, m)
	require.NoError(t, err)
	assert.True(t, p.Ready, "inactive secrets are not enablement")
	assert.Empty(t, p.SourceOAuthProviders)
	assert.False(t, p.SourceCaptchaEnabled)
	raw, err := json.Marshal(p)
	require.NoError(t, err)
	assert.False(t, strings.Contains(string(raw), "private-canary"))
}
