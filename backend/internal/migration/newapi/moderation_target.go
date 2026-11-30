package newapi

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"reflect"

	"github.com/Wei-Shaw/sub2api/internal/securityaudit"
	"github.com/Wei-Shaw/sub2api/internal/service"
)

type ModerationReceipt struct {
	BundleSHA256    string `json:"bundle_sha256"`
	SettingsSHA256  string `json:"native_moderation_sha256"`
	Verified        bool   `json:"native_configuration_verified"`
	KeywordBlocking bool   `json:"native_keyword_blocking_enabled"`
	WordCount       int    `json:"native_word_count"`
	APIModeration   bool   `json:"api_moderation_enabled_by_import"`
	NewBanOrEmail   bool   `json:"ban_or_email_enabled_by_import"`
	Committed       bool   `json:"committed_by_this_operation"`
}

func moderationSettingKeys() []string {
	return []string{service.SettingKeyContentModerationConfig, service.SettingKeyRiskControlEnabled}
}
func moderationDependencyKeys() []string {
	return []string{securityaudit.SettingKeyPromptAuditConfig, service.SettingKeyCyberPolicyUserAllowlist}
}

func moderationPreservedSHA(view *service.ContentModerationConfigView, deps map[string]string) (string, error) {
	// The updater can materialize an implicit default engine profile. Freeze
	// the native reader's effective policy and credential hashes for BOTH
	// engines, not the optional persisted representation or live key health.
	raw, err := json.Marshal(view)
	if err != nil {
		return "", errors.New("native moderation policy cannot be fingerprinted; values suppressed")
	}
	var copy service.ContentModerationConfigView
	if err := json.Unmarshal(raw, &copy); err != nil {
		return "", errors.New("native moderation policy cannot be copied; values suppressed")
	}
	var mask func(*service.ContentModerationConfigView)
	mask = func(cfg *service.ContentModerationConfigView) {
		cfg.Enabled = false
		cfg.Mode = ""
		cfg.SampleRate = 0
		cfg.AllGroups = false
		cfg.GroupIDs = nil
		cfg.RecordNonHits = false
		cfg.EmailOnHit = false
		cfg.AutoBanEnabled = false
		cfg.PreHashCheckEnabled = false
		cfg.BlockedKeywords = nil
		cfg.KeywordBlockingMode = ""
		cfg.ModelFilter = service.ContentModerationModelFilter{}
		for i, status := range cfg.APIKeyStatuses {
			cfg.APIKeyStatuses[i] = service.ContentModerationAPIKeyStatus{KeyHash: status.KeyHash}
		}
		for _, profile := range cfg.EngineConfigs {
			mask(profile)
		}
	}
	mask(&copy)
	raw, err = json.Marshal(copy)
	if err != nil {
		return "", errors.New("native moderation policy cannot be fingerprinted; values suppressed")
	}
	preserved := map[string]string{"normalized_native_moderation_policy": string(raw)}
	for key, value := range deps {
		preserved[key] = value
	}
	return settingsValuesSHA256(preserved), nil
}

func moderationReader(ctx context.Context, repo service.SettingRepository) (map[string]string, *service.ContentModerationConfigView, error) {
	values, err := repo.GetMultiple(ctx, moderationSettingKeys())
	if err != nil {
		return nil, nil, errors.New("native moderation settings read failed; values suppressed")
	}
	// A configuration reader/updater needs no log repository, so it starts no
	// workers and has no provider, logging, ban or mail lifecycle.
	view, err := service.NewContentModerationService(repo, nil, nil, nil, nil, nil, nil, nil).GetConfig(ctx)
	if err != nil {
		return nil, nil, errors.New("native moderation reader failed; values suppressed")
	}
	return values, view, nil
}
func moderationEffective(values map[string]string, view *service.ContentModerationConfigView) bool {
	return values[service.SettingKeyRiskControlEnabled] == "true" && view.Enabled && view.Mode != service.ContentModerationModeOff
}

func PrepareModerationMapping(ctx context.Context, db *sql.DB, b Bundle) (*ModerationMapping, error) {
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
	values, view, err := moderationReader(ctx, repo)
	if err != nil {
		return nil, err
	}
	deps, err := repo.GetMultiple(ctx, moderationDependencyKeys())
	if err != nil {
		return nil, errors.New("native moderation dependencies read failed; values suppressed")
	}
	preserved, err := moderationPreservedSHA(view, deps)
	if err != nil {
		return nil, err
	}
	return &ModerationMapping{BundleSHA256: hash, ExpectedSettingsSHA256: settingsValuesSHA256(values), PreservedPolicySHA256: preserved, NativeEnabledAtPreparation: moderationEffective(values, view)}, nil
}

func verifyModeration(ctx context.Context, repo service.SettingRepository, p *ModerationPlan, m ModerationMapping) (*ModerationReceipt, error) {
	values, view, err := moderationReader(ctx, repo)
	if err != nil {
		return nil, err
	}
	deps, err := repo.GetMultiple(ctx, moderationDependencyKeys())
	if err != nil {
		return nil, errors.New("native moderation dependencies read failed; values suppressed")
	}
	preserved, err := moderationPreservedSHA(view, deps)
	if err != nil {
		return nil, err
	}
	if preserved != m.PreservedPolicySHA256 {
		return nil, errors.New("native moderation retained configuration or security dependency changed after review")
	}
	// The shared risk-control switch also gates Prompt Audit. Never activate an
	// existing classifier/provider or leave an exemption hole by enabling it.
	prompt, err := securityaudit.ParseStorageConfig(deps[securityaudit.SettingKeyPromptAuditConfig])
	if err != nil || prompt.Enabled {
		return nil, errors.New("native Prompt Audit needs its own reviewed disposition before moderation import; values suppressed")
	}
	allowlist, err := service.ParseCyberPolicyUserAllowlist(deps[service.SettingKeyCyberPolicyUserAllowlist])
	if err != nil || len(allowlist) > 0 {
		return nil, errors.New("native risk-control user exemptions need explicit disposition before moderation import; values suppressed")
	}
	active := moderationEffective(values, view)
	if !p.Active {
		if active || settingsValuesSHA256(values) != m.ExpectedSettingsSHA256 {
			return nil, errors.New("source keyword blocking is inactive but native policy differs from its untouched baseline; refusing takeover")
		}
	} else if !active || view.Mode != service.ContentModerationModePreBlock || view.KeywordBlockingMode != service.ContentModerationKeywordModeKeywordOnly || view.SampleRate != 100 || !view.AllGroups || len(view.GroupIDs) != 0 || view.ModelFilter.Type != service.ContentModerationModelFilterAll || len(view.ModelFilter.Models) != 0 || view.EmailOnHit || view.AutoBanEnabled || view.PreHashCheckEnabled || view.RecordNonHits || !reflect.DeepEqual(moderationKeywordSet(view.BlockedKeywords), moderationKeywordSet(p.Keywords)) {
		return nil, errors.New("native keyword scope, rules or no-API/no-ban/no-email policy differs from review")
	}
	return &ModerationReceipt{BundleSHA256: p.BundleSHA256, SettingsSHA256: settingsValuesSHA256(values), Verified: true, KeywordBlocking: active, WordCount: len(view.BlockedKeywords)}, nil
}

func ImportModeration(ctx context.Context, db *sql.DB, b Bundle, m ModerationMapping, commit bool) (*ModerationReceipt, error) {
	p, err := PlanModeration(b, m)
	if err != nil {
		return nil, err
	}
	if !p.Ready {
		return nil, errors.New("moderation mapping has unresolved findings; run plan-moderation first")
	}
	ctx, tx, repo, err := beginNativeSettingsTx(ctx, db, true)
	if err != nil {
		return nil, err
	}
	defer func() { _ = tx.Rollback() }()
	if _, err := tx.Client().ExecContext(ctx, "LOCK TABLE users, api_keys, accounts, channel_groups IN SHARE ROW EXCLUSIVE MODE"); err != nil {
		return nil, err
	}
	rows, err := tx.Client().QueryContext(ctx, `SELECT EXISTS(SELECT 1 FROM users) OR EXISTS(SELECT 1 FROM api_keys) OR EXISTS(SELECT 1 FROM channel_groups) OR EXISTS(SELECT 1 FROM accounts WHERE status<>'disabled' OR schedulable)`)
	if err != nil {
		return nil, err
	}
	if !rows.Next() {
		_ = rows.Close()
		return nil, errors.New("cannot read native moderation preconditions")
	}
	var blocked bool
	err = rows.Scan(&blocked)
	closeErr := rows.Close()
	if err != nil {
		return nil, err
	}
	if closeErr != nil {
		return nil, closeErr
	}
	if blocked {
		return nil, errors.New("configure moderation before users, active accounts or prices; refusing live safety-policy changes")
	}
	if receipt, err := verifyModeration(ctx, repo, p, m); err == nil {
		return receipt, nil
	}
	values, view, err := moderationReader(ctx, repo)
	if err != nil {
		return nil, err
	}
	if settingsValuesSHA256(values) != m.ExpectedSettingsSHA256 || moderationEffective(values, view) != m.NativeEnabledAtPreparation {
		return nil, errors.New("native moderation changed after mapping preparation; refusing replacement")
	}
	if !p.Active {
		return nil, errors.New("source keyword blocking is inactive; refusing to disable or replace native policy")
	}
	on, off, all := true, false, true
	mode, keywordMode, rate := service.ContentModerationModePreBlock, service.ContentModerationKeywordModeKeywordOnly, 100
	filter := service.ContentModerationModelFilter{Type: service.ContentModerationModelFilterAll, Models: []string{}}
	groups := []int64{}
	_, err = service.NewContentModerationService(repo, nil, nil, nil, nil, nil, nil, nil).UpdateConfig(ctx, service.UpdateContentModerationConfigInput{
		Enabled: &on, Mode: &mode, SampleRate: &rate, AllGroups: &all, GroupIDs: &groups, ModelFilter: &filter,
		KeywordBlockingMode: &keywordMode, BlockedKeywords: &p.Keywords, AutoBanEnabled: &off, EmailOnHit: &off, PreHashCheckEnabled: &off, RecordNonHits: &off,
	})
	if err != nil {
		return nil, errors.New("native moderation update failed; values suppressed")
	}
	if err := repo.Set(ctx, service.SettingKeyRiskControlEnabled, "true"); err != nil {
		return nil, errors.New("native moderation gate update failed; values suppressed")
	}
	receipt, err := verifyModeration(ctx, repo, p, m)
	if err != nil {
		return nil, err
	}
	if commit {
		if err := tx.Commit(); err != nil {
			return nil, errors.New("native moderation commit outcome may be unknown; independently verify-moderation before retry")
		}
		receipt.Committed = true
	}
	return receipt, nil
}

func VerifyModeration(ctx context.Context, db *sql.DB, b Bundle, m ModerationMapping) (*ModerationReceipt, error) {
	p, err := PlanModeration(b, m)
	if err != nil {
		return nil, err
	}
	if !p.Ready {
		return nil, errors.New("cannot verify unresolved native moderation")
	}
	ctx, tx, repo, err := beginNativeSettingsTx(ctx, db, false)
	if err != nil {
		return nil, err
	}
	defer func() { _ = tx.Rollback() }()
	return verifyModeration(ctx, repo, p, m)
}
