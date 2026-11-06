//go:build integration

package newapi

import (
	"context"
	"database/sql"
	"errors"
	"testing"

	"entgo.io/ent/dialect"
	entsql "entgo.io/ent/dialect/sql"
	"github.com/Wei-Shaw/sub2api/ent"

	"github.com/Wei-Shaw/sub2api/internal/repository"
	"github.com/Wei-Shaw/sub2api/internal/service"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func preserveNativePassiveMonitorConfig(t *testing.T, ctx context.Context, db *sql.DB) string {
	t.Helper()
	var original string
	require.NoError(t, db.QueryRowContext(ctx, "SELECT to_jsonb(c)::text FROM channel_monitor_v2_config c WHERE id=1").Scan(&original))
	t.Cleanup(func() {
		_, err := db.ExecContext(context.Background(), `UPDATE channel_monitor_v2_config SET
			(version,enabled,refresh_interval_seconds,platforms,group_ids,ignored_error_categories,health_thresholds,updated_at,updated_by)=
			(SELECT version,enabled,refresh_interval_seconds,platforms,group_ids,ignored_error_categories,health_thresholds,updated_at,updated_by
			 FROM jsonb_populate_record(NULL::channel_monitor_v2_config,$1::jsonb)) WHERE id=1`, original)
		require.NoError(t, err)
	})
	return original
}

func TestNativeOperationsConfigurationIsAtomicAndRetainsNativePolicy(t *testing.T) {
	ctx, db := nativeMigrationTarget(t)
	cfg := nativeMigrationTargetConfig(t)
	client := ent.NewClient(ent.Driver(entsql.OpenDB(dialect.Postgres, db)))
	settings := repository.NewSettingRepository(client)
	original := map[string]*service.Setting{}
	for _, key := range operationsSettingKeys() {
		row, err := settings.Get(ctx, key)
		if !errors.Is(err, service.ErrSettingNotFound) {
			require.NoError(t, err)
		}
		original[key] = row
	}
	preserveNativePassiveMonitorConfig(t, ctx, db)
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
		require.NoError(t, db.QueryRowContext(ctx, `SELECT md5(jsonb_build_object('config',(SELECT to_jsonb(c) FROM channel_monitor_v2_config c WHERE id=1),'settings',(SELECT jsonb_agg(to_jsonb(s) ORDER BY key) FROM settings s))::text)`).Scan(&hash))
		return hash
	}
	before := snapshot()
	b, _ := routingBundleFixture(t)
	prepared, err := PrepareOperationsMapping(ctx, db, b)
	require.NoError(t, err)
	assert.Empty(t, prepared.Policy, "fact capture is not acceptance of login-only/passive policy")
	m := *prepared
	m.Policy = nativeOperationsPolicy
	check, err := ImportOperations(ctx, db, b, m, cfg, false)
	require.NoError(t, err)
	assert.True(t, check.Verified)
	assert.False(t, check.Committed)
	assert.Equal(t, before, snapshot(), "dry-run preserves complete rows/timestamps")
	badConfig := *cfg
	badConfig.DashboardAgg.Enabled = false
	_, err = ImportOperations(ctx, db, b, m, &badConfig, true)
	require.ErrorContains(t, err, "native config must retain Ops and dashboard aggregation")
	assert.Equal(t, before, snapshot(), "late native dependency refusal rolls back monitor version and all settings")
	committed, err := ImportOperations(ctx, db, b, m, cfg, true)
	require.NoError(t, err)
	assert.True(t, committed.Committed)
	assert.False(t, committed.ActiveProbes)
	assert.False(t, committed.HistoricalImported)
	verified, err := VerifyOperations(ctx, db, b, m, cfg)
	require.NoError(t, err)
	assert.Equal(t, committed.ConfigSHA256, verified.ConfigSHA256)
	after := snapshot()
	repeat, err := ImportOperations(ctx, db, b, m, cfg, true)
	require.NoError(t, err)
	assert.False(t, repeat.Committed, "identical repeat only verifies, no version/timestamp changes")
	assert.Equal(t, after, snapshot())
	monitor := repository.NewChannelMonitorV2Repository(db)
	changed, err := monitor.GetConfig(ctx)
	require.NoError(t, err)
	originalInterval := changed.RefreshIntervalSeconds
	changed.RefreshIntervalSeconds = 300
	if changed.RefreshIntervalSeconds == 300 && operationsConfigSHA256(changed, true) == m.PreservedConfigPolicySHA256 {
		changed.RefreshIntervalSeconds = 60
	}
	_, err = monitor.UpdateConfig(ctx, *changed, changed.Version)
	require.NoError(t, err)
	_, err = VerifyOperations(ctx, db, b, m, cfg)
	require.ErrorContains(t, err, "retained error/health policy")
	_, err = ImportOperations(ctx, db, b, m, cfg, true)
	require.ErrorContains(t, err, "changed after mapping preparation")
	repaired, err := monitor.GetConfig(ctx)
	require.NoError(t, err)
	repaired.RefreshIntervalSeconds = originalInterval
	_, err = monitor.UpdateConfig(ctx, *repaired, repaired.Version)
	require.NoError(t, err)
	_, err = VerifyOperations(ctx, db, b, m, cfg)
	require.NoError(t, err)
	verifyNativePassiveOperationsReadPath(t)
}

// Settings and the native passive-monitor config must share the caller's
// transaction before a migration may change their mutually exclusive mode.
func TestNativePassiveMonitorConfigHonorsCallerTransaction(t *testing.T) {
	ctx, db := nativeMigrationTarget(t)
	var live int
	require.NoError(t, db.QueryRowContext(ctx, "SELECT (SELECT count(*) FROM users)+(SELECT count(*) FROM api_keys)+(SELECT count(*) FROM accounts WHERE status='active' OR schedulable)").Scan(&live))
	require.Zero(t, live, "passive-monitor migration fixtures are preactivation-only")
	original := preserveNativePassiveMonitorConfig(t, ctx, db)
	monitor := repository.NewChannelMonitorV2Repository(db)
	before, err := monitor.GetConfig(ctx)
	require.NoError(t, err)
	txCtx, tx, settings, err := beginNativeSettingsTx(ctx, db, true)
	require.NoError(t, err)
	defer tx.Rollback()
	// This settings write and the monitor write must remain invisible outside
	// the transaction and disappear together, including version/timestamps.
	require.NoError(t, settings.SetMultiple(txCtx, map[string]string{service.SettingKeyChannelMonitorMode: service.ChannelMonitorModeV2}))
	changed := *before
	changed.Enabled = !before.Enabled
	inside, err := monitor.UpdateConfig(txCtx, changed, before.Version)
	require.NoError(t, err)
	assert.Equal(t, changed.Enabled, inside.Enabled)
	readInside, err := monitor.GetConfig(txCtx)
	require.NoError(t, err)
	assert.Equal(t, *inside, *readInside)
	outside, err := monitor.GetConfig(ctx)
	require.NoError(t, err)
	assert.Equal(t, *before, *outside, "native repository must not commit beyond the caller transaction")
	require.NoError(t, tx.Rollback())
	var after string
	require.NoError(t, db.QueryRowContext(ctx, "SELECT to_jsonb(c)::text FROM channel_monitor_v2_config c WHERE id=1").Scan(&after))
	assert.Equal(t, original, after, "rollback preserves the complete config row, not only its enabled flag")
}
