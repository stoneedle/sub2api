package newapi

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"strconv"

	"github.com/Wei-Shaw/sub2api/internal/service"
)

const nativeOperationsPolicy = "native-passive-monitor-login-no-source-probes"

type OperationsMapping struct {
	BundleSHA256                string `json:"bundle_sha256"`
	Policy                      string `json:"policy"`
	ExpectedSettingsSHA256      string `json:"expected_native_settings_sha256"`
	ExpectedConfigSHA256        string `json:"expected_native_monitor_config_sha256"`
	PreservedConfigPolicySHA256 string `json:"preserved_native_monitor_policy_sha256"`
}

type OperationsPlan struct {
	BundleSHA256             string    `json:"bundle_sha256"`
	SourceDashboardAggregate bool      `json:"source_dashboard_aggregation_enabled"`
	SourceFlushMinutes       int       `json:"source_dashboard_flush_minutes"`
	SourceHostMonitor        bool      `json:"source_host_monitor_enabled"`
	SourceUptimePanelEnabled bool      `json:"source_external_uptime_panel_enabled"`
	Platforms                []string  `json:"native_passive_platforms"`
	Differences              []string  `json:"native_behavior_changes"`
	Findings                 []Finding `json:"requires_resolution"`
	Ready                    bool      `json:"ready_for_preactivation_native_operations"`
}

func PlanOperations(b Bundle, m OperationsMapping) (*OperationsPlan, error) {
	if err := b.Validate(); err != nil {
		return nil, err
	}
	hash, err := b.Fingerprint()
	if err != nil {
		return nil, err
	}
	if hash != m.BundleSHA256 {
		return nil, errors.New("operations mapping must name the exact source bundle fingerprint")
	}
	p := &OperationsPlan{BundleSHA256: hash, Platforms: []string{}, Findings: []Finding{}, Differences: []string{
		"DataExportEnabled/Interval own source hourly quota_data accumulation and flushing, not Excel downloads; native dashboard aggregation owns future native usage facts and its own configured interval. Historical quota_data/logs/perf_metrics remain exact source archives, not replayed debits or fabricated native usage",
		"native authenticated, available-group-scoped passive V2 monitoring replaces the source pricing-page request-status view; native windows, latency/error taxonomy, ignored categories and health thresholds are not source-measurement equivalence",
		"empty native model/group selections mean actual models in the authenticated viewer's permitted groups, not a copied global source catalog or fixed IDs that omit future native Key scopes. User rankings, quota and fleet-throughput exposure remain off",
		"native Ops owns host/runtime monitoring and native config owns dashboard aggregation. Source host thresholds, disk-cache tuning, RetryTimes UI and source auto-test environment overrides are not copied. No active monitor/probe or external Uptime Kuma request is created",
	}}
	validHash := func(s string) bool { raw, err := hex.DecodeString(s); return err == nil && len(raw) == sha256.Size }
	if !validHash(m.ExpectedSettingsSHA256) || !validHash(m.ExpectedConfigSHA256) || !validHash(m.PreservedConfigPolicySHA256) {
		p.Findings = append(p.Findings, Finding{Code: "NATIVE_OPERATIONS_BASELINE_REQUIRED", Detail: "capture native settings, monitor configuration and the retained interval/error/health policy before replacement"})
	}
	if m.Policy != nativeOperationsPolicy {
		p.Findings = append(p.Findings, Finding{Code: "NATIVE_OPERATIONS_POLICY_REQUIRED", Detail: "explicit native-passive-monitor-login-no-source-probes disposition required; no anonymous API alias or legacy probe runtime"})
	}
	values := map[string]string{"DataExportEnabled": "true", "DataExportInterval": "5", "performance_setting.monitor_enabled": "true", "console_setting.uptime_kuma_enabled": "true", "console_setting.uptime_kuma_groups": ""}
	seen := map[string]bool{}
	rows, err := decodeRows[struct{ Key, Value string }](b, "options")
	if err != nil {
		return nil, err
	}
	for _, row := range rows {
		if _, ok := values[row.Key]; !ok {
			continue
		}
		if seen[row.Key] {
			return nil, errors.New("duplicate source operations option; refusing ambiguous effective configuration")
		}
		seen[row.Key], values[row.Key] = true, row.Value
	}
	p.SourceDashboardAggregate = values["DataExportEnabled"] == "true"
	p.SourceFlushMinutes, err = strconv.Atoi(values["DataExportInterval"])
	if err != nil || p.SourceFlushMinutes <= 0 {
		return nil, errors.New("invalid source dashboard aggregation interval")
	}
	p.SourceHostMonitor, err = strconv.ParseBool(values["performance_setting.monitor_enabled"])
	if err != nil {
		return nil, errors.New("invalid source host monitor enablement")
	}
	p.SourceUptimePanelEnabled, err = strconv.ParseBool(values["console_setting.uptime_kuma_enabled"])
	if err != nil {
		return nil, errors.New("invalid source uptime panel enablement")
	}
	var external []map[string]any
	if raw := values["console_setting.uptime_kuma_groups"]; raw != "" {
		if err := json.Unmarshal([]byte(raw), &external); err != nil {
			return nil, errors.New("invalid source external uptime groups; values suppressed")
		}
	}
	if len(external) > 0 {
		p.Findings = append(p.Findings, Finding{Code: "SOURCE_EXTERNAL_STATUS_DISPOSITION_REQUIRED", Detail: "configured external Uptime Kuma groups need a separate explicit native menu/integration disposition, even when the old panel is disabled; no external requests made"})
	}
	channels, err := decodeRows[sourceChannel](b, "channels")
	if err != nil {
		return nil, err
	}
	platforms := map[string]bool{}
	for _, ch := range channels {
		if platform, ok := sourcePlatforms[ch.Type]; ok {
			platforms[platform] = true
		}
	}
	p.Platforms = sortedKeys(platforms)
	p.Ready = len(p.Findings) == 0
	return p, nil
}

func operationsValues() map[string]string {
	return map[string]string{
		service.SettingKeyChannelMonitorEnabled: "true", service.SettingKeyChannelMonitorMode: service.ChannelMonitorModeV2,
		service.SettingKeyChannelMonitorHideThroughput: "true", service.SettingKeyChannelMonitorShowQuota: "false", service.SettingKeyChannelMonitorHideUserRanking: "true",
	}
}
func operationsSettingKeys() []string { return sortedKeys(operationsValues()) }
