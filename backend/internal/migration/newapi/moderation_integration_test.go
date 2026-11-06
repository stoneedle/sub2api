//go:build integration

package newapi

import (
	"context"
	"entgo.io/ent/dialect"
	entsql "entgo.io/ent/dialect/sql"
	"errors"
	"github.com/Wei-Shaw/sub2api/ent"
	"github.com/Wei-Shaw/sub2api/internal/repository"
	"github.com/Wei-Shaw/sub2api/internal/securityaudit"
	"github.com/Wei-Shaw/sub2api/internal/service"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"testing"
)

func TestNativeModerationConfigurationIsAtomicAndDoesNotEnableOtherSecurityPolicies(t *testing.T) {
	ctx, db := nativeMigrationTarget(t)
	client := ent.NewClient(ent.Driver(entsql.OpenDB(dialect.Postgres, db)))
	settings := repository.NewSettingRepository(client)
	original := map[string]*service.Setting{}
	for _, key := range append(moderationSettingKeys(), moderationDependencyKeys()...) {
		row, err := settings.Get(ctx, key)
		if !errors.Is(err, service.ErrSettingNotFound) {
			require.NoError(t, err)
		}
		original[key] = row
	}
	t.Cleanup(func() {
		for key, row := range original {
			if row == nil {
				require.NoError(t, settings.Delete(context.Background(), key))
			} else {
				_, err := db.ExecContext(context.Background(), "UPDATE settings SET value=$1,updated_at=$2 WHERE id=$3 AND key=$4", row.Value, row.UpdatedAt, row.ID, key)
				require.NoError(t, err)
			}
		}
	})
	snapshot := func() string {
		var hash string
		require.NoError(t, db.QueryRowContext(ctx, `SELECT md5(COALESCE(jsonb_agg(to_jsonb(s) ORDER BY key),'[]'::jsonb)::text) FROM settings s`).Scan(&hash))
		return hash
	}
	require.NoError(t, settings.Set(ctx, service.SettingKeyContentModerationConfig, `{"engine":"typesafe","enabled":false,"api_key":"fictional-preserved-provider-canary","base_url":"https://moderation-never-called.example.test/v1","model":"fictional-model","hit_retention_days":23,"non_hit_retention_days":4,"block_status":422,"ban_threshold":1}`))
	require.NoError(t, settings.Set(ctx, service.SettingKeyRiskControlEnabled, "false"))
	require.NoError(t, settings.Set(ctx, securityaudit.SettingKeyPromptAuditConfig, `{"enabled":false}`))
	require.NoError(t, settings.Set(ctx, service.SettingKeyCyberPolicyUserAllowlist, ""))
	b, _ := routingBundleFixture(t)
	obligationRows(t, &b, "options", map[string]string{"key": "SensitiveWords", "value": "TRIPWIRE\ntripwire\n海棠触发"})
	prepared, err := PrepareModerationMapping(ctx, db, b)
	require.NoError(t, err)
	assert.Empty(t, prepared.Policy)
	assert.False(t, prepared.NativeEnabledAtPreparation)
	_, originalView, err := moderationReader(ctx, settings)
	require.NoError(t, err)
	before := snapshot()
	_, err = ImportModeration(ctx, db, b, *prepared, true)
	require.ErrorContains(t, err, "unresolved findings")
	assert.Equal(t, before, snapshot())
	m := *prepared
	m.Policy = nativeModerationPolicy
	check, err := ImportModeration(ctx, db, b, m, false)
	require.NoError(t, err)
	assert.True(t, check.Verified)
	assert.True(t, check.KeywordBlocking)
	assert.False(t, check.Committed)
	assert.Equal(t, before, snapshot(), "both the global gate and config obey caller rollback")
	require.NoError(t, settings.Set(ctx, securityaudit.SettingKeyPromptAuditConfig, `{"enabled":true}`))
	withOtherAudit := snapshot()
	badMapping, err := PrepareModerationMapping(ctx, db, b)
	require.NoError(t, err)
	badMapping.Policy = nativeModerationPolicy
	_, err = ImportModeration(ctx, db, b, *badMapping, true)
	require.ErrorContains(t, err, "Prompt Audit needs its own reviewed disposition")
	assert.Equal(t, withOtherAudit, snapshot(), "late dependency rejection rolls back the keyword config and shared risk gate")
	require.NoError(t, settings.Set(ctx, securityaudit.SettingKeyPromptAuditConfig, `{"enabled":false}`))
	committed, err := ImportModeration(ctx, db, b, m, true)
	require.NoError(t, err)
	assert.True(t, committed.Committed)
	assert.Equal(t, 2, committed.WordCount)
	assert.False(t, committed.APIModeration)
	assert.False(t, committed.NewBanOrEmail)
	verified, err := VerifyModeration(ctx, db, b, m)
	require.NoError(t, err)
	assert.Equal(t, committed.SettingsSHA256, verified.SettingsSHA256)
	after := snapshot()
	repeat, err := ImportModeration(ctx, db, b, m, true)
	require.NoError(t, err)
	assert.False(t, repeat.Committed)
	assert.Equal(t, after, snapshot(), "repeat preserves settings timestamps and raw values")
	raw, err := settings.GetValue(ctx, service.SettingKeyContentModerationConfig)
	require.NoError(t, err)
	assert.Contains(t, raw, "fictional-preserved-provider-canary")
	assert.Contains(t, raw, "moderation-never-called")
	cfg, err := service.ParseContentModerationConfig(raw)
	require.NoError(t, err)
	assert.Equal(t, originalView.HitRetentionDays, cfg.HitRetentionDays)
	assert.Equal(t, originalView.NonHitRetentionDays, cfg.NonHitRetentionDays)
	assert.Equal(t, 422, cfg.BlockStatus)
	require.NoError(t, settings.Set(ctx, service.SettingKeyCyberPolicyUserAllowlist, "123"))
	_, err = VerifyModeration(ctx, db, b, m)
	require.ErrorContains(t, err, "security dependency changed")
	_, err = ImportModeration(ctx, db, b, m, true)
	require.ErrorContains(t, err, "changed after mapping")
	require.NoError(t, settings.Set(ctx, service.SettingKeyCyberPolicyUserAllowlist, ""))
	inactive, _ := routingBundleFixture(t)
	obligationRows(t, &inactive, "options", map[string]string{"key": "CheckSensitiveEnabled", "value": "false"})
	inactiveMap, err := PrepareModerationMapping(ctx, db, inactive)
	require.NoError(t, err)
	inactiveMap.Policy = nativeModerationPolicy
	beforeInactive := snapshot()
	_, err = ImportModeration(ctx, db, inactive, *inactiveMap, true)
	require.ErrorContains(t, err, "inactive; refusing to disable")
	assert.Equal(t, beforeInactive, snapshot())
	// Add a fictional selected-engine credential through the real owner, so
	// zero HTTP calls proves keyword_only rather than merely missing keys.
	providerKeys := []string{"fictional-selected-provider-canary"}
	_, err = service.NewContentModerationService(settings, nil, nil, nil, nil, nil, nil, nil).UpdateConfig(ctx, service.UpdateContentModerationConfigInput{APIKeys: &providerKeys})
	require.NoError(t, err)
	httpMapping, err := PrepareModerationMapping(ctx, db, b)
	require.NoError(t, err)
	httpMapping.Policy = nativeModerationPolicy
	// Native evaluation and gateway coverage run while the reviewed fictional
	// configuration is committed; no real source keyword policy is accepted.
	t.Run("native-http", func(t *testing.T) { verifyNativeModerationHTTP(t, b, *httpMapping) })
	off := false
	_, err = service.NewContentModerationService(settings, nil, nil, nil, nil, nil, nil, nil).UpdateConfig(ctx, service.UpdateContentModerationConfigInput{Enabled: &off})
	require.NoError(t, err)
	inactiveMap, err = PrepareModerationMapping(ctx, db, inactive)
	require.NoError(t, err)
	inactiveMap.Policy = nativeModerationPolicy
	untouched := snapshot()
	noop, err := ImportModeration(ctx, db, inactive, *inactiveMap, true)
	require.NoError(t, err)
	assert.True(t, noop.Verified)
	assert.False(t, noop.KeywordBlocking)
	assert.False(t, noop.Committed)
	assert.Equal(t, untouched, snapshot(), "inactive native credentials/words/gate and all timestamps stay untouched")
	_, err = VerifyModeration(ctx, db, inactive, *inactiveMap)
	require.NoError(t, err)
}
