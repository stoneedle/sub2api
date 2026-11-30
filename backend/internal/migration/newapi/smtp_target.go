package newapi

import (
	"context"
	"database/sql"
	"errors"
	"reflect"

	"github.com/Wei-Shaw/sub2api/internal/service"
)

type SMTPReceipt struct {
	BundleSHA256   string `json:"bundle_sha256"`
	SMTPSHA256     string `json:"native_smtp_sha256"`
	Configured     bool   `json:"source_smtp_configured"`
	Verified       bool   `json:"native_configuration_verified"`
	DeliveryTested bool   `json:"delivery_tested"`
	Committed      bool   `json:"committed_by_this_operation"`
}

func PrepareSMTPMapping(ctx context.Context, db *sql.DB, b Bundle) (*SMTPMapping, error) {
	if err := b.Validate(); err != nil {
		return nil, err
	}
	hash, err := b.Fingerprint()
	if err != nil {
		return nil, err
	}
	ctx, tx, repo, err := beginNativeSettingsTx(ctx, db, false)
	if err != nil {
		return nil, errors.New("native SMTP baseline transaction failed; credentials suppressed")
	}
	defer func() { _ = tx.Rollback() }()
	values, err := repo.GetMultiple(ctx, smtpSettingKeys())
	if err != nil {
		return nil, errors.New("native SMTP baseline read failed; credentials suppressed")
	}
	return &SMTPMapping{BundleSHA256: hash, ExpectedCurrentSMTPSHA256: settingsValuesSHA256(values)}, nil
}

func ImportSMTP(ctx context.Context, db *sql.DB, b Bundle, m SMTPMapping, commit bool) (*SMTPReceipt, error) {
	p, err := PlanSMTP(b, m)
	if err != nil {
		return nil, err
	}
	if !p.Ready {
		return nil, errors.New("SMTP mapping has unresolved findings; run plan-smtp first")
	}
	ctx, tx, repo, err := beginNativeSettingsTx(ctx, db, true)
	if err != nil {
		return nil, errors.New("native SMTP import transaction failed; credentials suppressed")
	}
	defer func() { _ = tx.Rollback() }()
	current, err := repo.GetMultiple(ctx, smtpSettingKeys())
	if err != nil {
		return nil, errors.New("native SMTP import baseline read failed; credentials suppressed")
	}
	if p.Configured && reflect.DeepEqual(current, smtpValues(p)) {
		return verifySMTP(ctx, repo, p)
	}
	if settingsValuesSHA256(current) != m.ExpectedCurrentSMTPSHA256 {
		return nil, errors.New("native SMTP settings changed after mapping preparation; refusing unreviewed replacement")
	}
	if !p.Configured {
		// Absence is not permission to erase a separately configured native mail
		// service or its inactive credentials. This path never writes settings.
		return verifySMTP(ctx, repo, p)
	}
	if err := repo.SetMultiple(ctx, smtpValues(p)); err != nil {
		return nil, errors.New("native SMTP settings write failed; credentials suppressed")
	}
	receipt, err := verifySMTP(ctx, repo, p)
	if err != nil {
		return nil, err
	}
	if commit {
		if err := tx.Commit(); err != nil {
			return nil, errors.New("native SMTP commit outcome may be unknown; independently verify SMTP before any retry; credentials suppressed")
		}
		receipt.Committed = true
	}
	return receipt, nil
}

func VerifySMTP(ctx context.Context, db *sql.DB, b Bundle, m SMTPMapping) (*SMTPReceipt, error) {
	p, err := PlanSMTP(b, m)
	if err != nil {
		return nil, err
	}
	if !p.Ready {
		return nil, errors.New("cannot verify unresolved native SMTP settings")
	}
	ctx, tx, repo, err := beginNativeSettingsTx(ctx, db, false)
	if err != nil {
		return nil, errors.New("native SMTP verification transaction failed; credentials suppressed")
	}
	defer func() { _ = tx.Rollback() }()
	return verifySMTP(ctx, repo, p)
}

func verifySMTP(ctx context.Context, repo service.SettingRepository, p *SMTPPlan) (*SMTPReceipt, error) {
	values, err := repo.GetMultiple(ctx, smtpSettingKeys())
	if err != nil {
		return nil, errors.New("native SMTP verification read failed; credentials suppressed")
	}
	native, nativeErr := service.NewEmailService(repo, nil).GetSMTPConfig(ctx)
	if !p.Configured {
		if !errors.Is(nativeErr, service.ErrEmailNotConfigured) {
			return nil, errors.New("source SMTP is unconfigured but target has a configured or unreadable mail service; refusing takeover")
		}
	} else {
		if !reflect.DeepEqual(values, smtpValues(p)) || nativeErr != nil || native == nil || *native != p.Native {
			return nil, errors.New("native SMTP settings or EmailService reader differ from the reviewed source configuration; credentials suppressed")
		}
	}
	return &SMTPReceipt{BundleSHA256: p.BundleSHA256, SMTPSHA256: settingsValuesSHA256(values), Configured: p.Configured, Verified: true}, nil
}
