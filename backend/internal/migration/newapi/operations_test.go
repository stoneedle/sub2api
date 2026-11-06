package newapi

import (
	"encoding/json"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestOperationsPlanSeparatesDashboardFlushFromPassiveStatusAndProbeRuntime(t *testing.T) {
	b, _ := routingBundleFixture(t)
	obligationRows(t, &b, "options", map[string]string{"key": "DataExportEnabled", "value": "true"}, map[string]string{"key": "DataExportInterval", "value": "1"}, map[string]string{"key": "performance_setting.monitor_enabled", "value": "false"})
	hash, err := b.Fingerprint()
	require.NoError(t, err)
	m := OperationsMapping{BundleSHA256: hash, Policy: nativeOperationsPolicy, ExpectedSettingsSHA256: strings.Repeat("a", 64), ExpectedConfigSHA256: strings.Repeat("b", 64), PreservedConfigPolicySHA256: strings.Repeat("c", 64)}
	p, err := PlanOperations(b, m)
	require.NoError(t, err)
	require.True(t, p.Ready, "%+v", p.Findings)
	assert.True(t, p.SourceDashboardAggregate)
	assert.Equal(t, 1, p.SourceFlushMinutes)
	assert.False(t, p.SourceHostMonitor)
	assert.True(t, p.SourceUptimePanelEnabled, "missing stored flag retains source default, not an invented disable")
	assert.Equal(t, []string{"anthropic", "deepseek", "gemini", "grok", "kimi", "openai"}, p.Platforms)
	m.Policy = ""
	p, err = PlanOperations(b, m)
	require.NoError(t, err)
	assert.False(t, p.Ready, "source public status/probe policy is not implicitly approved as native login-only passive monitoring")
}

func TestOperationsPlanDoesNotDropConfiguredExternalStatusOrExposeItsValues(t *testing.T) {
	b, _ := routingBundleFixture(t)
	obligationRows(t, &b, "options", map[string]string{"key": "console_setting.uptime_kuma_groups", "value": `[{"url":"https://private-status.example.test","slug":"private-slug","categoryName":"private-name"}]`})
	hash, err := b.Fingerprint()
	require.NoError(t, err)
	p, err := PlanOperations(b, OperationsMapping{BundleSHA256: hash})
	require.NoError(t, err)
	assert.False(t, p.Ready)
	codes := []string{}
	for _, finding := range p.Findings {
		codes = append(codes, finding.Code)
	}
	assert.Contains(t, codes, "SOURCE_EXTERNAL_STATUS_DISPOSITION_REQUIRED")
	raw, err := json.Marshal(p)
	require.NoError(t, err)
	assert.NotContains(t, string(raw), "private-status")
	assert.NotContains(t, string(raw), "private-slug")
}
