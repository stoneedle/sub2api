package newapi

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"reflect"
	"time"

	"github.com/Wei-Shaw/sub2api/ent"
	"github.com/Wei-Shaw/sub2api/internal/config"
	"github.com/Wei-Shaw/sub2api/internal/repository"
	"github.com/Wei-Shaw/sub2api/internal/service"
)

type OperationsReceipt struct {
	BundleSHA256       string `json:"bundle_sha256"`
	SettingsSHA256     string `json:"native_settings_sha256"`
	ConfigSHA256       string `json:"native_monitor_config_sha256"`
	Verified           bool   `json:"native_configuration_verified"`
	ActiveProbes       bool   `json:"active_probes_allowed"`
	HistoricalImported bool   `json:"source_history_imported_as_native_usage"`
	Committed          bool   `json:"committed_by_this_operation"`
}

// The full baseline includes native version/actor/time. The preserved policy
// deliberately excludes only fields owned by this migration's narrow change.
func operationsConfigSHA256(cfg *service.ChannelMonitorV2Config, preserved bool) string {
	copy := *cfg
	if preserved {
		copy.Version, copy.Enabled, copy.Platforms, copy.GroupIDs = 0, false, nil, nil
		copy.UpdatedAt, copy.UpdatedBy = time.Time{}, nil
	}
	raw, _ := json.Marshal(copy)
	return settingsValuesSHA256(map[string]string{"native_monitor_config": string(raw)})
}

func PrepareOperationsMapping(ctx context.Context, db *sql.DB, b Bundle) (*OperationsMapping, error) {
	if err := b.Validate(); err != nil {
		return nil, err
	}
	hash, err := b.Fingerprint()
	if err != nil {
		return nil, err
	}
	ctx, tx, settings, err := beginNativeSettingsTx(ctx, db, false)
	if err != nil {
		return nil, err
	}
	defer func() { _ = tx.Rollback() }()
	values, err := settings.GetMultiple(ctx, operationsSettingKeys())
	if err != nil {
		return nil, err
	}
	monitor, err := repository.NewChannelMonitorV2Repository(db).GetConfig(ctx)
	if err != nil {
		return nil, err
	}
	return &OperationsMapping{BundleSHA256: hash, ExpectedSettingsSHA256: settingsValuesSHA256(values), ExpectedConfigSHA256: operationsConfigSHA256(monitor, false), PreservedConfigPolicySHA256: operationsConfigSHA256(monitor, true)}, nil
}

func operationsPreactivation(ctx context.Context, tx *ent.Tx) error {
	if _, err := tx.Client().ExecContext(ctx, "LOCK TABLE users, api_keys, accounts, channel_groups, channel_monitors, channel_monitor_v2_config IN SHARE ROW EXCLUSIVE MODE"); err != nil {
		return err
	}
	rows, err := tx.Client().QueryContext(ctx, `SELECT EXISTS(SELECT 1 FROM users) OR EXISTS(SELECT 1 FROM api_keys) OR EXISTS(SELECT 1 FROM channel_groups) OR EXISTS(SELECT 1 FROM accounts WHERE status <> 'disabled' OR schedulable) OR EXISTS(SELECT 1 FROM channel_monitors)`)
	if err != nil {
		return err
	}
	defer func() { _ = rows.Close() }()
	if !rows.Next() {
		return errors.New("cannot read native operations preconditions")
	}
	var blocked bool
	if err := rows.Scan(&blocked); err != nil {
		return err
	}
	if blocked {
		return errors.New("configure operations before users, active accounts or prices and without V1 monitors; refusing live visibility/probe changes")
	}
	return rows.Err()
}

func desiredOperationsConfig(current *service.ChannelMonitorV2Config, p *OperationsPlan) service.ChannelMonitorV2Config {
	out := *current
	out.Enabled, out.GroupIDs, out.UpdatedBy = true, []int64{}, nil
	out.Platforms = []service.ChannelMonitorV2PlatformConfig{}
	for _, platform := range p.Platforms {
		out.Platforms = append(out.Platforms, service.ChannelMonitorV2PlatformConfig{Platform: platform, Enabled: true, Models: []string{}})
	}
	return out
}

func verifyOperations(ctx context.Context, settings service.SettingRepository, monitor service.ChannelMonitorV2Repository, p *OperationsPlan, m OperationsMapping, cfg *config.Config) (*OperationsReceipt, error) {
	if cfg == nil || !cfg.Ops.Enabled || !cfg.DashboardAgg.Enabled {
		return nil, errors.New("native config must retain Ops and dashboard aggregation; do not copy source flush/host-monitor flags into unrelated native switches")
	}
	values, err := settings.GetMultiple(ctx, operationsSettingKeys())
	if err != nil {
		return nil, err
	}
	current, err := monitor.GetConfig(ctx)
	if err != nil {
		return nil, err
	}
	want := desiredOperationsConfig(current, p)
	// Native repository readers normalize nil arrays; compare the owned fields
	// semantically while verifying all retained policy through its frozen hash.
	platformsMatch := len(current.Platforms) == len(want.Platforms)
	for i, platform := range current.Platforms {
		if i >= len(want.Platforms) || platform.Platform != want.Platforms[i].Platform || !platform.Enabled || len(platform.Models) != 0 {
			platformsMatch = false
		}
	}
	if !current.Enabled || len(current.GroupIDs) != 0 || !platformsMatch || operationsConfigSHA256(current, true) != m.PreservedConfigPolicySHA256 || !reflect.DeepEqual(values, operationsValues()) {
		return nil, errors.New("native passive monitor settings/configuration or retained error/health policy differs from review")
	}
	runtime := service.NewSettingService(settings, cfg).GetChannelMonitorRuntime(ctx)
	if !runtime.PassiveAggregationAllowed() || runtime.ActiveProbesAllowed() || !runtime.HideThroughput || runtime.ShowQuota || !runtime.HideUserRanking {
		return nil, errors.New("native operations runtime reader differs from the reviewed passive/privacy policy")
	}
	return &OperationsReceipt{BundleSHA256: p.BundleSHA256, SettingsSHA256: settingsValuesSHA256(values), ConfigSHA256: operationsConfigSHA256(current, false), Verified: true}, nil
}

func ImportOperations(ctx context.Context, db *sql.DB, b Bundle, m OperationsMapping, cfg *config.Config, commit bool) (*OperationsReceipt, error) {
	p, err := PlanOperations(b, m)
	if err != nil {
		return nil, err
	}
	if !p.Ready {
		return nil, errors.New("operations mapping has unresolved findings; run plan-operations first")
	}
	ctx, tx, settings, err := beginNativeSettingsTx(ctx, db, true)
	if err != nil {
		return nil, err
	}
	defer func() { _ = tx.Rollback() }()
	if err := operationsPreactivation(ctx, tx); err != nil {
		return nil, err
	}
	monitor := repository.NewChannelMonitorV2Repository(db)
	if receipt, err := verifyOperations(ctx, settings, monitor, p, m, cfg); err == nil {
		return receipt, nil
	}
	values, err := settings.GetMultiple(ctx, operationsSettingKeys())
	if err != nil {
		return nil, err
	}
	current, err := monitor.GetConfig(ctx)
	if err != nil {
		return nil, err
	}
	if settingsValuesSHA256(values) != m.ExpectedSettingsSHA256 || operationsConfigSHA256(current, false) != m.ExpectedConfigSHA256 {
		return nil, errors.New("native operations changed after mapping preparation; refusing takeover")
	}
	if _, err := monitor.UpdateConfig(ctx, desiredOperationsConfig(current, p), current.Version); err != nil {
		return nil, err
	}
	if err := settings.SetMultiple(ctx, operationsValues()); err != nil {
		return nil, err
	}
	receipt, err := verifyOperations(ctx, settings, monitor, p, m, cfg)
	if err != nil {
		return nil, err
	}
	if commit {
		if err := tx.Commit(); err != nil {
			return nil, errors.New("native operations commit outcome may be unknown; independently verify-operations before retry")
		}
		receipt.Committed = true
	}
	return receipt, nil
}

func VerifyOperations(ctx context.Context, db *sql.DB, b Bundle, m OperationsMapping, cfg *config.Config) (*OperationsReceipt, error) {
	p, err := PlanOperations(b, m)
	if err != nil {
		return nil, err
	}
	if !p.Ready {
		return nil, errors.New("cannot verify unresolved native operations")
	}
	ctx, tx, settings, err := beginNativeSettingsTx(ctx, db, false)
	if err != nil {
		return nil, err
	}
	defer func() { _ = tx.Rollback() }()
	return verifyOperations(ctx, settings, repository.NewChannelMonitorV2Repository(db), p, m, cfg)
}
