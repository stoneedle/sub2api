package newapi

import (
	"context"
	"database/sql"
	"errors"
	"reflect"

	"github.com/Wei-Shaw/sub2api/internal/config"
	"github.com/Wei-Shaw/sub2api/internal/service"
)

type AuthReceipt struct {
	BundleSHA256               string `json:"bundle_sha256"`
	AuthSHA256                 string `json:"native_auth_sha256"`
	Registration               bool   `json:"password_registration_enabled"`
	EmailVerification          bool   `json:"email_verification_enabled"`
	PasswordReset              bool   `json:"effective_password_reset_enabled"`
	NativeConcurrency          int    `json:"native_signup_concurrency"`
	Verified                   bool   `json:"native_configuration_verified"`
	MailChecked                bool   `json:"smtp_configuration_checked"`
	DeliveryTested             bool   `json:"mail_delivery_tested"`
	NativeExternalAuthDisabled bool   `json:"native_external_auth_disabled_verified"`
	NativeCaptchaDisabled      bool   `json:"native_captcha_disabled_verified"`
	Committed                  bool   `json:"committed_by_this_operation"`
}

func PrepareAuthMapping(ctx context.Context, db *sql.DB, b Bundle, cfg *config.Config) (*AuthMapping, error) {
	if err := b.Validate(); err != nil {
		return nil, err
	}
	hash, err := b.Fingerprint()
	if err != nil {
		return nil, err
	}
	ctx, tx, repo, err := beginNativeSettingsTx(ctx, db, false)
	if err != nil {
		return nil, err
	}
	defer func() { _ = tx.Rollback() }()
	values, err := repo.GetMultiple(ctx, authSettingKeys())
	if err != nil {
		return nil, err
	}
	resolved, _, err := service.NewSettingService(repo, cfg).ResolveAuthSourceGrantSettings(ctx, "email", false)
	if err != nil {
		return nil, err
	}
	m := &AuthMapping{BundleSHA256: hash, ExpectedCurrentAuthSHA256: settingsValuesSHA256(values), NativeConcurrency: resolved.Concurrency}
	// Preparation captures facts, never manufactures acceptance of changed
	// email/alias/manual-Key semantics or claims provider delivery evidence.
	p, err := PlanAuth(b, *m)
	if err != nil {
		return nil, err
	}
	if p.EmailVerification {
		smtp, err := repo.GetMultiple(ctx, smtpSettingKeys())
		if err != nil {
			return nil, errors.New("native auth SMTP dependency read failed; credentials suppressed")
		}
		m.ExpectedSMTPSHA256 = settingsValuesSHA256(smtp)
	}
	return m, nil
}

func ImportAuth(ctx context.Context, db *sql.DB, b Bundle, m AuthMapping, cfg *config.Config, commit bool) (*AuthReceipt, error) {
	p, err := PlanAuth(b, m)
	if err != nil {
		return nil, err
	}
	if !p.Ready {
		return nil, errors.New("auth mapping has unresolved findings; run plan-auth first")
	}
	ctx, tx, repo, err := beginNativeSettingsTx(ctx, db, true)
	if err != nil {
		return nil, err
	}
	defer func() { _ = tx.Rollback() }()
	current, err := repo.GetMultiple(ctx, authSettingKeys())
	if err != nil {
		return nil, err
	}
	if reflect.DeepEqual(current, authValues(p)) {
		return verifyAuth(ctx, repo, p, m, cfg)
	}
	if settingsValuesSHA256(current) != m.ExpectedCurrentAuthSHA256 {
		return nil, errors.New("native local auth settings changed after mapping preparation; refusing replacement")
	}
	if err := repo.SetMultiple(ctx, authValues(p)); err != nil {
		return nil, err
	}
	receipt, err := verifyAuth(ctx, repo, p, m, cfg)
	if err != nil {
		return nil, err
	}
	if commit {
		if err := tx.Commit(); err != nil {
			return nil, errors.New("native auth commit outcome may be unknown; independently verify auth before retry")
		}
		receipt.Committed = true
	}
	return receipt, nil
}

func VerifyAuth(ctx context.Context, db *sql.DB, b Bundle, m AuthMapping, cfg *config.Config) (*AuthReceipt, error) {
	p, err := PlanAuth(b, m)
	if err != nil {
		return nil, err
	}
	if !p.Ready {
		return nil, errors.New("cannot verify unresolved local auth settings")
	}
	ctx, tx, repo, err := beginNativeSettingsTx(ctx, db, false)
	if err != nil {
		return nil, err
	}
	defer func() { _ = tx.Rollback() }()
	return verifyAuth(ctx, repo, p, m, cfg)
}

func verifyAuth(ctx context.Context, repo service.SettingRepository, p *AuthPlan, m AuthMapping, cfg *config.Config) (*AuthReceipt, error) {
	values, err := repo.GetMultiple(ctx, authSettingKeys())
	if err != nil {
		return nil, err
	}
	svc := service.NewSettingService(repo, cfg)
	if !reflect.DeepEqual(values, authValues(p)) || svc.IsRegistrationEnabled(ctx) != p.Registration || svc.IsEmailVerifyEnabled(ctx) != p.EmailVerification || svc.IsPasswordResetEnabled(ctx) != p.PasswordReset || !reflect.DeepEqual(svc.GetRegistrationEmailSuffixWhitelist(ctx), p.EmailDomains) || svc.IsRegistrationEmailDomainQuotaEnabled(ctx) || svc.IsPromoCodeEnabled(ctx) || svc.IsInvitationCodeEnabled(ctx) {
		return nil, errors.New("native local auth settings or effective readers differ from the reviewed policy")
	}
	// These are dependencies, not permission to overwrite native financial or
	// access defaults. The local auth owner writes only its seven settings.
	resolved, enabled, err := svc.ResolveAuthSourceGrantSettings(ctx, "email", false)
	if err != nil {
		return nil, err
	}
	firstBind, err := svc.GetAuthSourceDefaultSettings(ctx)
	if err != nil {
		return nil, err
	}
	if resolved.Balance != 0 || len(resolved.Subscriptions) != 0 || resolved.Concurrency != m.NativeConcurrency || firstBind.Email.GrantOnFirstBind {
		return nil, errors.New("native signup credit/subscription/concurrency or first-bind grants differ; preserve the existing defaults and resolve their owner before auth import")
	}
	quotas, err := svc.GetDefaultPlatformQuotas(ctx)
	if err != nil {
		return nil, err
	}
	if enabled {
		for _, q := range svc.GetAuthSourcePlatformQuotas(ctx, "email") {
			if q.HasAnyLimit() {
				return nil, errors.New("native auth-source platform quotas need explicit disposition before local auth import")
			}
		}
	}
	for _, q := range quotas {
		if q.HasAnyLimit() {
			return nil, errors.New("native signup platform quotas need explicit disposition before local auth import")
		}
	}
	captcha, err := svc.GetCaptchaProviderConfig(ctx)
	if err != nil {
		return nil, errors.New("native captcha dependency read failed; credentials suppressed")
	}
	if captcha.TurnstileEnabled || captcha.Tencent.Enabled || captcha.Aliyun.Enabled || svc.IsBackendModeEnabled(ctx) {
		return nil, errors.New("native captcha/backend-only auth policy needs its own reviewed mapping before local auth import")
	}
	if err := verifyNativeExternalAuthDisabled(ctx, svc); err != nil {
		return nil, err
	}
	if p.EmailVerification {
		smtp, err := repo.GetMultiple(ctx, smtpSettingKeys())
		if err != nil {
			return nil, errors.New("native auth SMTP dependency read failed; credentials suppressed")
		}
		mail, err := service.NewEmailService(repo, nil).GetSMTPConfig(ctx)
		if settingsValuesSHA256(smtp) != m.ExpectedSMTPSHA256 || err != nil || mail == nil {
			return nil, errors.New("native auth requires the reviewed configured SMTP service; credentials suppressed; delivery remains untested")
		}
	}
	return &AuthReceipt{BundleSHA256: p.BundleSHA256, AuthSHA256: settingsValuesSHA256(values), Registration: p.Registration, EmailVerification: p.EmailVerification, PasswordReset: p.PasswordReset, NativeConcurrency: resolved.Concurrency, Verified: true, MailChecked: p.EmailVerification, NativeExternalAuthDisabled: true, NativeCaptchaDisabled: true}, nil
}
