package newapi

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"strconv"
	"strings"

	"github.com/Wei-Shaw/sub2api/internal/service"
)

// Local password/email lifecycle with inactive external-provider guards.
// Active OAuth/captcha, financial grants and existing-user identity mapping
// retain their existing owners; these settings do not migrate their rights.
const nativeEmailLifecyclePolicy = "native-email-manual-key-no-signup-promotions"

type AuthMapping struct {
	BundleSHA256              string `json:"bundle_sha256"`
	ExpectedCurrentAuthSHA256 string `json:"expected_current_auth_sha256"`
	AccountPolicy             string `json:"account_policy"`
	NativeConcurrency         int    `json:"native_signup_concurrency"`
	ExpectedSMTPSHA256        string `json:"expected_native_smtp_sha256,omitempty"`
}

type AuthPlan struct {
	BundleSHA256               string    `json:"bundle_sha256"`
	SourceOAuthProviders       []string  `json:"source_enabled_oauth_providers"`
	SourceCustomOAuthProviders int64     `json:"source_custom_oauth_provider_records"`
	SourceCaptchaEnabled       bool      `json:"source_captcha_enabled"`
	Registration               bool      `json:"password_registration_enabled"`
	EmailVerification          bool      `json:"email_verification_enabled"`
	PasswordReset              bool      `json:"effective_password_reset_enabled"`
	EmailDomains               []string  `json:"native_exact_email_suffix_whitelist"`
	NativeConcurrency          int       `json:"native_signup_concurrency"`
	Differences                []string  `json:"native_differences"`
	Findings                   []Finding `json:"requires_resolution"`
	Ready                      bool      `json:"ready_for_native_local_auth_import"`
}

func PlanAuth(b Bundle, m AuthMapping) (*AuthPlan, error) {
	if err := b.Validate(); err != nil {
		return nil, err
	}
	hash, err := b.Fingerprint()
	if err != nil {
		return nil, err
	}
	if hash != m.BundleSHA256 {
		return nil, errors.New("auth mapping must name the exact source bundle fingerprint")
	}
	p := &AuthPlan{BundleSHA256: hash, NativeConcurrency: m.NativeConcurrency, EmailDomains: []string{}, Findings: []Finding{}, Differences: []string{
		"native accounts require email, use native alias uniqueness and do not retain username login aliases",
		"manual native Key creation replaces source automatic signup Key creation if that environment feature was enabled; the bundle does not prove its environment flag",
		"native signup promotions/invitation gating are disabled; zero signup balance and no subscription/platform grants are required, not a wallet assignment",
		"native password reset requires email verification; source reset is a separate email endpoint even when signup verification is disabled",
		"native domain policy normalizes email case and trailing domain dots; exact suffixes do not claim legacy wire-level validation equivalence",
		"SMTP configuration checks are not provider authentication, verification-mail or password-reset delivery evidence",
		"source-disabled external login and captcha remain disabled through native effective readers; no provider credentials are copied, no discovery/captcha/provider request is made and existing identity rights remain owned by the user importer",
	}}
	validHash := func(value string) bool {
		raw, err := hex.DecodeString(value)
		return err == nil && len(raw) == sha256.Size
	}
	if !validHash(m.ExpectedCurrentAuthSHA256) {
		p.Findings = append(p.Findings, Finding{Code: "NATIVE_AUTH_BASELINE_REQUIRED", Detail: "prepare the actual native local auth baseline before replacement"})
	}
	if m.AccountPolicy != nativeEmailLifecyclePolicy {
		p.Findings = append(p.Findings, Finding{Code: "NATIVE_EMAIL_ACCOUNT_POLICY_REQUIRED", Detail: "explicit native-email-manual-key-no-signup-promotions disposition is required; no fabricated addresses, username aliases or unreviewed signup credits"})
	}
	if m.NativeConcurrency <= 0 {
		p.Findings = append(p.Findings, Finding{Code: "NATIVE_SIGNUP_CONCURRENCY_REQUIRED", Detail: "review the effective native signup concurrency; source has no equivalent per-user signup field"})
	}
	rows, err := decodeRows[struct{ Key, Value string }](b, "options")
	if err != nil {
		return nil, err
	}
	if err := planSourceExternalAuth(b, p, rows); err != nil {
		return nil, err
	}
	defaults := map[string]string{
		"RegisterEnabled": "true", "PasswordRegisterEnabled": "true", "PasswordLoginEnabled": "true",
		"EmailVerificationEnabled": "false", "EmailDomainRestrictionEnabled": "false", "EmailAliasRestrictionEnabled": "false",
		"TurnstileCheckEnabled": "false", "QuotaForNewUser": "0", "QuotaForInvitee": "0",
		"EmailDomainWhitelist": "gmail.com,163.com,126.com,qq.com,outlook.com,hotmail.com,icloud.com,yahoo.com,foxmail.com",
	}
	seen := map[string]bool{}
	for _, row := range rows {
		if _, relevant := defaults[row.Key]; !relevant {
			continue
		}
		if seen[row.Key] {
			return nil, errors.New("duplicate source local auth option; refusing ambiguous effective configuration")
		}
		seen[row.Key] = true
		defaults[row.Key] = row.Value
	}
	// model.updateOptionMap uses exact equality, not ParseBool or truthiness.
	p.Registration = defaults["RegisterEnabled"] == "true" && defaults["PasswordRegisterEnabled"] == "true"
	p.EmailVerification = defaults["EmailVerificationEnabled"] == "true"
	p.PasswordReset = p.EmailVerification
	if defaults["RegisterEnabled"] == "true" && defaults["PasswordRegisterEnabled"] != "true" {
		p.Findings = append(p.Findings, Finding{Code: "SOURCE_PASSWORD_SIGNUP_DISABLE_SCOPE_UNSUPPORTED", Detail: "source disables password signup independently of global/OAuth signup; native registration_enabled is shared, so a local flag must not silently close other signup methods"})
	}
	if defaults["PasswordLoginEnabled"] != "true" {
		p.Findings = append(p.Findings, Finding{Code: "SOURCE_PASSWORD_LOGIN_DISABLE_UNSUPPORTED", Detail: "native AuthService has no global local-password login disable switch; do not silently reopen source-disabled login"})
	}
	if defaults["EmailAliasRestrictionEnabled"] == "true" {
		p.Findings = append(p.Findings, Finding{Code: "SOURCE_EMAIL_ALIAS_BAN_UNSUPPORTED", Detail: "source bans every local-part plus/dot at verification; native alias uniqueness is not that ban"})
	}
	p.SourceCaptchaEnabled = defaults["TurnstileCheckEnabled"] == "true"
	if p.SourceCaptchaEnabled {
		p.Findings = append(p.Findings, Finding{Code: "SOURCE_CAPTCHA_MAPPING_REQUIRED", Detail: "configure and verify the native captcha owner before migrating captcha-protected local auth"})
	}
	for _, key := range []string{"QuotaForNewUser", "QuotaForInvitee"} {
		quota, err := strconv.ParseInt(defaults[key], 10, 64)
		if err != nil || quota != 0 {
			p.Findings = append(p.Findings, Finding{Code: "SOURCE_SIGNUP_CREDIT_MAPPING_REQUIRED", Detail: key + " is nonzero/invalid and needs an explicit financial mapping; this local auth import never assigns balances or credits"})
		}
	}
	if defaults["EmailDomainRestrictionEnabled"] == "true" {
		if !p.EmailVerification {
			p.Findings = append(p.Findings, Finding{Code: "SOURCE_EMAIL_DOMAIN_SCOPE_DIFFERS", Detail: "source domain restriction guards verification mail, while native required-email registration enforces it directly; review this combination explicitly"})
		}
		domains := strings.Split(defaults["EmailDomainWhitelist"], ",")
		normalized, err := service.NormalizeRegistrationEmailSuffixWhitelist(domains)
		if err == nil {
			// Source compares exact domains, without trimming, wildcards or @.
			for _, domain := range domains {
				if domain == "" || strings.TrimSpace(domain) != domain || strings.ToLower(domain) != domain || strings.ContainsAny(domain, "@*") {
					err = errors.New("source domain would change")
					break
				}
			}
		}
		if err != nil || len(normalized) == 0 {
			p.Findings = append(p.Findings, Finding{Code: "SOURCE_EMAIL_WHITELIST_MAPPING_REQUIRED", Detail: "source exact-domain whitelist cannot be normalized without changing admission; an empty source whitelist denies all, unlike native allow-all"})
		} else {
			p.EmailDomains = normalized
		}
	}
	if p.EmailVerification && !validHash(m.ExpectedSMTPSHA256) {
		p.Findings = append(p.Findings, Finding{Code: "NATIVE_AUTH_SMTP_BASELINE_REQUIRED", Detail: "capture the native SMTP configuration dependency without publishing credentials; delivery remains untested"})
	}
	p.Ready = len(p.Findings) == 0
	return p, nil
}

func authValues(p *AuthPlan) map[string]string {
	domains, _ := json.Marshal(p.EmailDomains)
	return map[string]string{
		service.SettingKeyRegistrationEnabled:                 strconv.FormatBool(p.Registration),
		service.SettingKeyEmailVerifyEnabled:                  strconv.FormatBool(p.EmailVerification),
		service.SettingKeyPasswordResetEnabled:                "true", // native getter also requires verification
		service.SettingKeyRegistrationEmailSuffixWhitelist:    string(domains),
		service.SettingKeyRegistrationEmailDomainQuotaEnabled: "false", // exact whitelist, not single-account exceptions
		service.SettingKeyPromoCodeEnabled:                    "false", service.SettingKeyInvitationCodeEnabled: "false",
	}
}

func authSettingKeys() []string {
	return []string{service.SettingKeyRegistrationEnabled, service.SettingKeyEmailVerifyEnabled, service.SettingKeyPasswordResetEnabled, service.SettingKeyRegistrationEmailSuffixWhitelist, service.SettingKeyRegistrationEmailDomainQuotaEnabled, service.SettingKeyPromoCodeEnabled, service.SettingKeyInvitationCodeEnabled}
}
