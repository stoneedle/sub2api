package newapi

import (
	"sort"
	"strings"
	"testing"

	"github.com/Wei-Shaw/sub2api/internal/service"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func authBundleFixture(t *testing.T, options map[string]string) (Bundle, AuthMapping) {
	t.Helper()
	b, _ := userBundleFixture(t)
	keys := make([]string, 0, len(options))
	for k := range options {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	rows := make([]any, 0, len(keys))
	for _, key := range keys {
		rows = append(rows, map[string]any{"key": key, "value": options[key]})
	}
	obligationRows(t, &b, "options", rows...)
	hash, err := b.Fingerprint()
	require.NoError(t, err)
	return b, AuthMapping{BundleSHA256: hash, ExpectedCurrentAuthSHA256: strings.Repeat("a", 64), AccountPolicy: nativeEmailLifecyclePolicy, NativeConcurrency: 3, ExpectedSMTPSHA256: strings.Repeat("b", 64)}
}

func TestAuthPlanUsesEffectiveSourceDefaultsAndNativeAccountLifecycle(t *testing.T) {
	b, m := authBundleFixture(t, map[string]string{"EmailDomainWhitelist": "not-an-enabled-whitelist"})
	p, err := PlanAuth(b, m)
	require.NoError(t, err)
	require.True(t, p.Ready)
	assert.True(t, p.Registration, "missing source Register/PasswordRegister means true, not disabled")
	assert.False(t, p.EmailVerification)
	assert.False(t, p.PasswordReset)
	assert.Empty(t, p.EmailDomains, "a populated inactive source whitelist must not restrict native signup")
	assert.Equal(t, "true", authValues(p)[service.SettingKeyPasswordResetEnabled])
	assert.Contains(t, strings.Join(p.Differences, " "), "source reset is a separate email endpoint")
	for _, tc := range []struct{ name, register, password string }{
		{"global registration off", "false", "true"}, {"both registration gates off", "false", "false"}, {"source exact boolean semantics", "TRUE", "true"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			b, m := authBundleFixture(t, map[string]string{"RegisterEnabled": tc.register, "PasswordRegisterEnabled": tc.password, "EmailVerificationEnabled": "true"})
			p, err := PlanAuth(b, m)
			require.NoError(t, err)
			require.True(t, p.Ready)
			assert.False(t, p.Registration)
			assert.True(t, p.EmailVerification)
			assert.True(t, p.PasswordReset, "existing users retain native password reset even when registration is closed")
		})
	}
}

func TestAuthPlanMapsSourceDomainsWithoutWildcardOrEmptyWhitelistExpansion(t *testing.T) {
	b, m := authBundleFixture(t, map[string]string{"EmailVerificationEnabled": "true", "EmailDomainRestrictionEnabled": "true", "EmailDomainWhitelist": "example.test,mail.example.test,example.test"})
	p, err := PlanAuth(b, m)
	require.NoError(t, err)
	require.True(t, p.Ready)
	assert.Equal(t, []string{"@example.test", "@mail.example.test"}, p.EmailDomains)
	assert.True(t, service.IsRegistrationEmailSuffixAllowed("user@example.test", p.EmailDomains))
	assert.False(t, service.IsRegistrationEmailSuffixAllowed("user@sub.example.test", p.EmailDomains))
	assert.False(t, service.IsRegistrationEmailSuffixAllowed("user@other.test", p.EmailDomains))
	assert.Equal(t, "false", authValues(p)[service.SettingKeyRegistrationEmailDomainQuotaEnabled])
	for _, domain := range []string{"", "Example.test", " example.test", "*.example.test", "@example.test", "example.test,"} {
		t.Run(domain, func(t *testing.T) {
			b, m := authBundleFixture(t, map[string]string{"EmailVerificationEnabled": "true", "EmailDomainRestrictionEnabled": "true", "EmailDomainWhitelist": domain})
			p, err := PlanAuth(b, m)
			require.NoError(t, err)
			assert.False(t, p.Ready)
			assert.Contains(t, p.Findings, Finding{Code: "SOURCE_EMAIL_WHITELIST_MAPPING_REQUIRED", Detail: "source exact-domain whitelist cannot be normalized without changing admission; an empty source whitelist denies all, unlike native allow-all"})
		})
	}
	b, m = authBundleFixture(t, map[string]string{"EmailVerificationEnabled": "true", "EmailDomainRestrictionEnabled": "true"})
	p, err = PlanAuth(b, m)
	require.NoError(t, err)
	require.True(t, p.Ready)
	assert.Contains(t, p.EmailDomains, "@gmail.com", "missing source option uses common.EmailDomainWhitelist defaults")
}

func TestAuthPlanBlocksUnsupportedSecurityAndUnapprovedSignupMoney(t *testing.T) {
	for _, tc := range []struct{ key, value, code string }{
		{"PasswordLoginEnabled", "false", "SOURCE_PASSWORD_LOGIN_DISABLE_UNSUPPORTED"},
		{"PasswordRegisterEnabled", "false", "SOURCE_PASSWORD_SIGNUP_DISABLE_SCOPE_UNSUPPORTED"},
		{"EmailAliasRestrictionEnabled", "true", "SOURCE_EMAIL_ALIAS_BAN_UNSUPPORTED"},
		{"TurnstileCheckEnabled", "true", "SOURCE_CAPTCHA_MAPPING_REQUIRED"},
		{"QuotaForNewUser", "500000", "SOURCE_SIGNUP_CREDIT_MAPPING_REQUIRED"},
		{"QuotaForNewUser", "-1", "SOURCE_SIGNUP_CREDIT_MAPPING_REQUIRED"},
		{"QuotaForNewUser", "invalid", "SOURCE_SIGNUP_CREDIT_MAPPING_REQUIRED"},
		{"QuotaForInvitee", "500000", "SOURCE_SIGNUP_CREDIT_MAPPING_REQUIRED"},
	} {
		t.Run(tc.key+tc.value, func(t *testing.T) {
			b, m := authBundleFixture(t, map[string]string{tc.key: tc.value})
			p, err := PlanAuth(b, m)
			require.NoError(t, err)
			assert.False(t, p.Ready)
			require.Len(t, p.Findings, 1)
			assert.Equal(t, tc.code, p.Findings[0].Code)
		})
	}
	b, m := authBundleFixture(t, map[string]string{"EmailDomainRestrictionEnabled": "true"})
	p, err := PlanAuth(b, m)
	require.NoError(t, err)
	assert.False(t, p.Ready)
	assert.Equal(t, "SOURCE_EMAIL_DOMAIN_SCOPE_DIFFERS", p.Findings[0].Code)
}

func TestAuthPlanRequiresSourceBaselineAndExplicitNativePolicy(t *testing.T) {
	b, m := authBundleFixture(t, map[string]string{"EmailVerificationEnabled": "true"})
	m.AccountPolicy, m.ExpectedCurrentAuthSHA256, m.ExpectedSMTPSHA256, m.NativeConcurrency = "", "", "", 0
	p, err := PlanAuth(b, m)
	require.NoError(t, err)
	assert.False(t, p.Ready)
	require.Len(t, p.Findings, 4)
	m.BundleSHA256 = strings.Repeat("f", 64)
	_, err = PlanAuth(b, m)
	require.ErrorContains(t, err, "exact source bundle")
	b, m = authBundleFixture(t, nil)
	duplicate := map[string]string{"key": "RegisterEnabled", "value": "false"}
	obligationRows(t, &b, "options", duplicate, duplicate)
	m.BundleSHA256, err = b.Fingerprint()
	require.NoError(t, err)
	_, err = PlanAuth(b, m)
	require.ErrorContains(t, err, "duplicate source local auth option")
}
