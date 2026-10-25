package newapi

import (
	"encoding/json"
	"maps"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestParseDoesNotTreatPartialOrWritableSnapshotAsEmptySource(t *testing.T) {
	counts := make(map[string]int64, len(tablePolicies))
	for name := range tablePolicies {
		counts[name] = 0
	}
	valid := Inventory{
		Format: "newapi-inventory-v1", ObservedAt: "2026-10-25T00:00:00Z",
		Database: "source_dev", Schema: "public", ReadOnly: true, Isolation: "repeatable read",
		RowCounts: counts, UnclassifiedTables: []string{}, Channels: []Channel{}, WalletRows: []WalletRow{},
		Identity: map[string]int64{}, Tokens: map[string]int64{}, TaskStates: map[string]int64{},
		PaymentStates: map[string]int64{}, MonetaryOptions: map[string]string{}, OptionKeys: []string{},
	}
	raw, err := json.Marshal(valid)
	require.NoError(t, err)
	_, err = Parse(raw)
	require.NoError(t, err)

	for _, tc := range []struct {
		name   string
		mutate func(*Inventory)
	}{
		{"writable transaction", func(i *Inventory) { i.ReadOnly = false }},
		{"inconsistent transaction", func(i *Inventory) { i.Isolation = "read committed" }},
		{"missing wallet owners", func(i *Inventory) { i.WalletRows = nil }},
		{"missing identity policies", func(i *Inventory) { i.Identity = nil }},
		{"omitted source table", func(i *Inventory) { i.RowCounts = map[string]int64{"users": 0} }},
		{"channel detail missing", func(i *Inventory) { i.RowCounts = maps.Clone(counts); i.RowCounts["channels"] = 1 }},
	} {
		t.Run(tc.name, func(t *testing.T) {
			inv := valid
			tc.mutate(&inv)
			raw, err := json.Marshal(inv)
			require.NoError(t, err)
			_, err = Parse(raw)
			require.Error(t, err)
		})
	}
}

func TestAnalyzeIdentifiesNativeSemanticMismatches(t *testing.T) {
	inv := Inventory{
		Identity:      map[string]int64{"missing_email": 2},
		Tokens:        map[string]int64{"finite_exhausted": 3, "model_restricted": 4},
		RowCounts:     map[string]int64{},
		TaskStates:    map[string]int64{"SUCCESS": 5, "SUBMITTED": 1},
		PaymentStates: map[string]int64{"alipay/success": 6, "alipay/expired": 2},
	}
	report := Analyze(inv)
	findings := map[string]int64{}
	for _, finding := range report.Findings {
		findings[finding.Code] += finding.Count
	}
	assert.Equal(t, int64(3), findings["KEY_EXHAUSTED"], "remaining=0 must not become native unlimited=0")
	assert.Equal(t, int64(4), findings["KEY_MODEL_RESTRICTIONS"], "key restrictions are not already covered by group restrictions")
	assert.Equal(t, int64(2), findings["IDENTITY_WITHOUT_EMAIL"])
	assert.Equal(t, int64(1), findings["UNSETTLED_TASKS"])
	assert.Equal(t, int64(2), findings["PAYMENT_CALLBACK_OWNERSHIP"], "expired orders can still carry late payment rights")
	assert.Nil(t, report.WalletPlan, "missing unit configuration cannot yield a monetary plan")
}
