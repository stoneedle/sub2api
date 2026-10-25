package newapi

import (
	"encoding/json"
	"maps"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func withRequestLimitOptions(t *testing.T, b Bundle, values map[string]string) Bundle {
	t.Helper()
	rows, err := decodeRows[map[string]any](b, "options")
	require.NoError(t, err)
	seen := map[string]bool{}
	out := []any{}
	for _, row := range rows {
		key, _ := row["key"].(string)
		if value, ok := values[key]; ok {
			row["value"], seen[key] = value, true
		}
		out = append(out, row)
	}
	for _, key := range sortedKeys(values) {
		if !seen[key] {
			out = append(out, map[string]any{"key": key, "value": values[key]})
		}
	}
	// Modified fixture options replace that section; never mutate a file-backed
	// archive or leave its original count/digest beside invented test rows.
	b.Tables = maps.Clone(b.Tables)
	b.Tables["options"] = &bundleTable{}
	b.Inventory.RowCounts = maps.Clone(b.Inventory.RowCounts)
	obligationRows(t, &b, "options", out...)
	return b
}

func TestNativeRequestRPMPlanSharesCapsAcrossRoutingAccessAndNewSignups(t *testing.T) {
	b, m := routingBundleFixture(t)
	b = withRequestLimitOptions(t, b, map[string]string{"ModelRequestRateLimitEnabled": "true", "ModelRequestRateLimitSuccessCount": "10000", "ModelRequestRateLimitGroup": `{"default":[0,10000000]}`})
	var err error
	m.BundleSHA256, err = b.Fingerprint()
	require.NoError(t, err)
	routing, err := PlanRouting(b, m)
	require.NoError(t, err)
	require.True(t, routing.Ready)
	assert.Equal(t, 10000000, routing.SignupRPMLimit)
	assert.Equal(t, 10000000, routing.Groups[0].RPMLimit)
	assert.Equal(t, 10000000, routing.Groups[0].Native.RPMLimit)
	assert.Contains(t, func() []string {
		var codes []string
		for _, d := range routing.Differences {
			codes = append(codes, d.Code)
		}
		return codes
	}(), "NATIVE_REQUEST_RPM_SEMANTICS")

	b, _, access := accessBundleFixture(t)
	b = withRequestLimitOptions(t, b, map[string]string{"ModelRequestRateLimitEnabled": "true", "ModelRequestRateLimitCount": "0", "ModelRequestRateLimitSuccessCount": "10000", "ModelRequestRateLimitGroup": `{"vip":[0,10000000],"pro":[2000,3000]}`})
	access.BundleSHA256, err = b.Fingerprint()
	require.NoError(t, err)
	p, err := PlanAccess(b, access)
	require.NoError(t, err)
	require.True(t, p.Ready)
	assert.Equal(t, map[string]int{"default": 10000, "vip": 10000000, "blocked": 10000, "pro": 2000}, p.GroupRPMLimits)
	for _, u := range p.Users {
		assert.Equal(t, 10000000, u.RPMLimit, "shared ceiling is max eligible cap, not a cap for each key/scope")
	}
	require.Len(t, p.Differences, 1)
	assert.Equal(t, "NATIVE_REQUEST_RPM_SEMANTICS", p.Differences[0].Code)
	encoded, err := json.Marshal(p)
	require.NoError(t, err)
	assert.NotContains(t, string(encoded), "contract-key-one")
}

func TestRequestRPMPlanRefusesInventedWindowsOrRoundedCaps(t *testing.T) {
	for _, tc := range []struct{ key, value, want string }{
		{"ModelRequestRateLimitDurationMinutes", "2", "one-minute"},
		{"ModelRequestRateLimitCount", "-1", "invalid source"},
		{"ModelRequestRateLimitSuccessCount", "2147483648", "signed int32"},
		{"ModelRequestRateLimitGroup", `{"default":[-1,3]}`, "invalid source"},
		{"ModelRequestRateLimitSuccessCount", "2.5", "invalid source"},
	} {
		t.Run(tc.key+tc.value, func(t *testing.T) {
			b, m := routingBundleFixture(t)
			b = withRequestLimitOptions(t, b, map[string]string{"ModelRequestRateLimitEnabled": "true", tc.key: tc.value})
			var err error
			m.BundleSHA256, err = b.Fingerprint()
			require.NoError(t, err)
			_, err = PlanRouting(b, m)
			require.ErrorContains(t, err, tc.want)
		})
	}
	b, m := routingBundleFixture(t)
	b = withRequestLimitOptions(t, b, map[string]string{"ModelRequestRateLimitEnabled": "TRUE", "ModelRequestRateLimitDurationMinutes": "invalid"})
	var err error
	m.BundleSHA256, err = b.Fingerprint()
	require.NoError(t, err)
	p, err := PlanRouting(b, m)
	require.NoError(t, err)
	assert.Zero(t, p.SignupRPMLimit, "source boolean getter is exact true; inactive garbage must not enable native restrictions")
	assert.Zero(t, p.Groups[0].RPMLimit)
	b, m = routingBundleFixture(t)
	b = withRequestLimitOptions(t, b, map[string]string{"ModelRequestRateLimitEnabled": "true", "ModelRequestRateLimitCount": "0", "ModelRequestRateLimitSuccessCount": "0"})
	m.BundleSHA256, err = b.Fingerprint()
	require.NoError(t, err)
	p, err = PlanRouting(b, m)
	require.NoError(t, err)
	assert.Zero(t, p.SignupRPMLimit, "zero stays unlimited, not an invented positive cap")
	m.Policy = strings.Repeat("x", 3)
	_, err = PlanRouting(b, m)
	require.ErrorContains(t, err, "native routing policy")
}
