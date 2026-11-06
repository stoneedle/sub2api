package newapi

import (
	"encoding/json"
	"sort"
	"strings"
	"testing"

	"github.com/Wei-Shaw/sub2api/internal/service"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func smtpBundleFixture(t *testing.T, patch map[string]string) (Bundle, SMTPMapping) {
	t.Helper()
	b, _ := userBundleFixture(t)
	options := map[string]string{
		"SystemName": "Fixture mail / 邮件", "SMTPServer": "mail.example.test", "SMTPAccount": "fixture@example.test",
		"SMTPToken": "fixture-password-no-external-account", "SMTPPort": "587", "SMTPStartTLSEnabled": "true",
	}
	for k, v := range patch {
		options[k] = v
	}
	keys := make([]string, 0, len(options))
	for key := range options {
		keys = append(keys, key)
	}
	sort.Strings(keys)
	rows := make([]any, 0, len(keys))
	for _, key := range keys {
		rows = append(rows, map[string]any{"key": key, "value": options[key]})
	}
	obligationRows(t, &b, "options", rows...)
	hash, err := b.Fingerprint()
	require.NoError(t, err)
	return b, SMTPMapping{BundleSHA256: hash, ExpectedCurrentSMTPSHA256: strings.Repeat("a", 64), AuthenticationPolicy: "native-plain"}
}

func TestSMTPPlanPreservesEffectiveSenderTLSAndCredentialsWithoutPublishingThem(t *testing.T) {
	b, m := smtpBundleFixture(t, nil)
	p, err := PlanSMTP(b, m)
	require.NoError(t, err)
	require.True(t, p.Ready)
	assert.Equal(t, service.SMTPConfig{Host: "mail.example.test", Port: 587, Username: "fixture@example.test", Password: "fixture-password-no-external-account", From: "fixture@example.test", FromName: "Fixture mail / 邮件", UseTLS: true}, p.Native)
	assert.Equal(t, "mandatory-starttls", p.SourceTransport)
	assert.True(t, p.NativeTLSRequired)
	assert.Contains(t, strings.Join(p.Differences, " "), "NOT provider authentication/delivery evidence")
	raw, err := json.Marshal(p)
	require.NoError(t, err)
	for _, value := range []string{p.Native.Host, p.Native.Username, p.Native.Password, p.Native.FromName} {
		assert.NotContains(t, string(raw), value)
	}
	m.AuthenticationPolicy = ""
	p, err = PlanSMTP(b, m)
	require.NoError(t, err)
	assert.False(t, p.Ready)
	assert.Equal(t, "SMTP_AUTH_POLICY_REQUIRED", p.Findings[0].Code)
}

func TestSMTPPlanKeepsNativeTransportDifferencesExplicit(t *testing.T) {
	for _, tc := range []struct {
		name, port, ssl, starttls, transport string
		tlsRequired                          bool
	}{
		{"mandatory STARTTLS", "587", "false", "true", "mandatory-starttls", true},
		{"port 465 default", "465", "false", "false", "implicit-tls", true},
		{"explicit SSL", "2525", "true", "false", "implicit-tls", true},
		{"plain source is native opportunistic", "25", "false", "false", "no-starttls-upgrade", false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			b, m := smtpBundleFixture(t, map[string]string{"SMTPPort": tc.port, "SMTPSSLEnabled": tc.ssl, "SMTPStartTLSEnabled": tc.starttls, "SMTPFrom": "sender@example.test", "SystemName": ""})
			p, err := PlanSMTP(b, m)
			require.NoError(t, err)
			require.True(t, p.Ready)
			assert.Equal(t, tc.transport, p.SourceTransport)
			assert.Equal(t, tc.tlsRequired, p.Native.UseTLS)
			assert.Equal(t, "sender@example.test", p.Native.From)
			assert.Empty(t, p.Native.FromName, "backend SMTP display name has no browser New API fallback")
		})
	}
}

func TestSMTPPlanRefusesSilentCredentialChangesAndUnsupportedSourceContracts(t *testing.T) {
	for _, tc := range []struct {
		name, code string
		patch      map[string]string
	}{
		{"password edge spaces", "SMTP_NATIVE_READER_WOULD_CHANGE_VALUE", map[string]string{"SMTPToken": " fixture-secret "}},
		{"username edge spaces", "SMTP_NATIVE_READER_WOULD_CHANGE_VALUE", map[string]string{"SMTPAccount": " fixture@example.test"}},
		{"anonymous", "SMTP_ANONYMOUS_AUTH_UNSUPPORTED", map[string]string{"SMTPAccount": "", "SMTPToken": "", "SMTPFrom": "sender@example.test"}},
		{"partial credentials", "SMTP_ANONYMOUS_AUTH_UNSUPPORTED", map[string]string{"SMTPToken": ""}},
		{"insecure TLS", "SMTP_INSECURE_TLS_UNSUPPORTED", map[string]string{"SMTPInsecureSkipVerify": "true"}},
		{"force LOGIN", "SOURCE_SMTP_LOGIN_PREFERENCE_UNSUPPORTED", map[string]string{"SMTPForceAuthLogin": "true"}},
		{"source known LOGIN host", "SOURCE_SMTP_LOGIN_PREFERENCE_UNSUPPORTED", map[string]string{"SMTPServer": "smtp.azurecomm.net"}},
		{"source known LOGIN mailbox", "SOURCE_SMTP_LOGIN_PREFERENCE_UNSUPPORTED", map[string]string{"SMTPAccount": "fixture@outlook.example.test"}},
		{"bad sender", "SOURCE_SMTP_FROM_REQUIRED", map[string]string{"SMTPFrom": "invalid-sender"}},
		{"empty host", "SOURCE_SMTP_HOST_INVALID", map[string]string{"SMTPServer": ""}},
		{"URL instead of host", "SOURCE_SMTP_HOST_INVALID", map[string]string{"SMTPServer": "https://mail.example.test"}},
		{"invalid port", "SOURCE_SMTP_PORT_INVALID", map[string]string{"SMTPPort": "not-a-port"}},
		{"oversized port", "SOURCE_SMTP_PORT_INVALID", map[string]string{"SMTPPort": "65536"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			b, m := smtpBundleFixture(t, tc.patch)
			p, err := PlanSMTP(b, m)
			require.NoError(t, err)
			assert.False(t, p.Ready)
			codes := make([]string, 0, len(p.Findings))
			for _, finding := range p.Findings {
				codes = append(codes, finding.Code)
				assert.NotContains(t, finding.Detail, "fixture-secret")
			}
			assert.Contains(t, codes, tc.code)
		})
	}
}

func TestSMTPPlanUnconfiguredSourceDoesNotInventOrEraseMailService(t *testing.T) {
	b, m := smtpBundleFixture(t, map[string]string{"SMTPServer": "", "SMTPAccount": "", "SMTPToken": "archived-inactive-secret"})
	m.AuthenticationPolicy = ""
	p, err := PlanSMTP(b, m)
	require.NoError(t, err)
	require.True(t, p.Ready)
	assert.False(t, p.Configured)
	assert.Equal(t, service.SMTPConfig{}, p.Native)
	assert.Equal(t, "source-unconfigured-preserve-inactive-native-settings", p.Disposition)
	m.ExpectedCurrentSMTPSHA256 = ""
	p, err = PlanSMTP(b, m)
	require.NoError(t, err)
	assert.False(t, p.Ready)
	assert.Equal(t, "NATIVE_SMTP_BASELINE_REQUIRED", p.Findings[0].Code)
	m.BundleSHA256 = "different"
	_, err = PlanSMTP(b, m)
	require.ErrorContains(t, err, "exact source bundle")
}
