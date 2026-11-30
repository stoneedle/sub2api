package newapi

import (
	"context"
	"database/sql"
	"errors"
	"reflect"

	"github.com/Wei-Shaw/sub2api/internal/service"
)

type BrandingReceipt struct {
	BundleSHA256   string `json:"bundle_sha256"`
	BrandingSHA256 string `json:"native_branding_sha256"`
	SiteName       string `json:"native_site_name"`
	LogoSHA256     string `json:"native_logo_value_sha256"`
	Verified       bool   `json:"verified"`
	Committed      bool   `json:"committed_by_this_operation"`
}

// PrepareBrandingMapping is a read-only capture of the native replacement
// baseline, not a second settings store or permission to overwrite later edits.
func PrepareBrandingMapping(ctx context.Context, db *sql.DB, b Bundle) (*BrandingMapping, error) {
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
	values, err := nativeBrandingValues(ctx, repo)
	if err != nil {
		return nil, err
	}
	return &BrandingMapping{BundleSHA256: hash, ExpectedCurrentBrandingSHA256: settingsValuesSHA256(values)}, nil
}

func ImportBranding(ctx context.Context, db *sql.DB, b Bundle, m BrandingMapping, commit bool) (*BrandingReceipt, error) {
	p, err := PlanBranding(b, m)
	if err != nil {
		return nil, err
	}
	if !p.Ready {
		return nil, errors.New("branding mapping has unresolved findings; run plan-branding first")
	}
	ctx, tx, repo, err := beginNativeSettingsTx(ctx, db, true)
	if err != nil {
		return nil, err
	}
	defer func() { _ = tx.Rollback() }()
	current, err := nativeBrandingValues(ctx, repo)
	if err != nil {
		return nil, err
	}
	if reflect.DeepEqual(current, brandingValues(p)) {
		return verifyBranding(ctx, repo, p)
	}
	if settingsValuesSHA256(current) != m.ExpectedCurrentBrandingSHA256 {
		return nil, errors.New("native branding changed after mapping preparation; refusing unreviewed replacement")
	}
	// Only these two settings belong to this domain. In particular, do not
	// call whole-site UpdateSettings with source defaults for unrelated fields.
	if err := repo.SetMultiple(ctx, brandingValues(p)); err != nil {
		return nil, err
	}
	receipt, err := verifyBranding(ctx, repo, p)
	if err != nil {
		return nil, err
	}
	if commit {
		if err := tx.Commit(); err != nil {
			return nil, err
		}
		receipt.Committed = true
	}
	return receipt, nil
}

func VerifyBranding(ctx context.Context, db *sql.DB, b Bundle, m BrandingMapping) (*BrandingReceipt, error) {
	p, err := PlanBranding(b, m)
	if err != nil {
		return nil, err
	}
	if !p.Ready {
		return nil, errors.New("cannot verify unresolved native branding")
	}
	ctx, tx, repo, err := beginNativeSettingsTx(ctx, db, false)
	if err != nil {
		return nil, err
	}
	defer func() { _ = tx.Rollback() }()
	return verifyBranding(ctx, repo, p)
}

func nativeBrandingValues(ctx context.Context, repo service.SettingRepository) (map[string]string, error) {
	return repo.GetMultiple(ctx, []string{service.SettingKeySiteName, service.SettingKeySiteLogo})
}

func verifyBranding(ctx context.Context, repo service.SettingRepository, p *BrandingPlan) (*BrandingReceipt, error) {
	values, err := nativeBrandingValues(ctx, repo)
	if err != nil {
		return nil, err
	}
	if !reflect.DeepEqual(values, brandingValues(p)) {
		return nil, errors.New("native branding differs from the reviewed source title/logo")
	}
	// Verify the same native reader used by the public API and HTML injection,
	// not just migration-owned hashes over rows.
	public, err := service.NewSettingService(repo, nil).GetPublicSettings(ctx)
	if err != nil {
		return nil, err
	}
	if public.SiteName != p.SiteName || public.SiteLogo != p.Logo {
		return nil, errors.New("native public settings do not expose the reviewed branding")
	}
	return &BrandingReceipt{BundleSHA256: p.BundleSHA256, BrandingSHA256: settingsValuesSHA256(values), SiteName: p.SiteName, LogoSHA256: p.LogoSHA256, Verified: true}, nil
}
