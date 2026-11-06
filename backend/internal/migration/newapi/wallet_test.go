package newapi

import (
	"math"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestQuotaToDecimalPreservesSignedRightsExactly(t *testing.T) {
	cases := []struct {
		name  string
		quota int64
		want  string
	}{
		{"zero", 0, "0.00000000"},
		{"one source quota", 1, "0.00000200"},
		{"negative liability", -170224, "-0.34044800"},
		{"above int32", 2147483648, "4294.96729600"},
		{"JavaScript safe wallet boundary", 9007199254740991, "18014398509.48198200"},
		{"int64 negative without absolute-value overflow", math.MinInt64, "-18446744073709.55161600"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			got, err := QuotaToDecimal(tc.quota, 500000)
			if tc.quota == math.MinInt64 {
				// decimal(20,8) holds at most 12 digits before the decimal.
				require.Error(t, err)
				return
			}
			require.NoError(t, err)
			assert.Equal(t, tc.want, got)
		})
	}
}

func TestQuotaToDecimalRejectsLossyDenominationsAndOverflow(t *testing.T) {
	for _, denomination := range []int64{0, -1, 3, 100000001} {
		_, err := QuotaToDecimal(0, denomination)
		require.Error(t, err, "even zero cannot approve a lossy denomination: %d", denomination)
	}
	_, err := QuotaToDecimal(math.MaxInt64, 1)
	require.ErrorContains(t, err, "decimal(20,8)")
}

func TestPlanWalletReconcilesEveryOwnerIncludingDeletedAndNegative(t *testing.T) {
	inv := Inventory{
		RowCounts:       map[string]int64{"users": 2},
		MonetaryOptions: map[string]string{"QuotaPerUnit": "500000", "USDExchangeRate": "1"},
		Wallet:          Wallet{Users: 2, Quota: "499999", PrincipalQuota: "500000", UsedQuota: "3"},
		WalletRows: []WalletRow{
			{UserID: 1, Quota: "500000", PrincipalQuota: "500000", UsedQuota: "1"},
			{UserID: 2, Deleted: true, Quota: "-1", PrincipalQuota: "0", UsedQuota: "2"},
		},
	}
	plan, err := PlanWallet(inv)
	require.NoError(t, err)
	require.Len(t, plan.Rows, 2)
	assert.Equal(t, "0.99999800", plan.TotalBalance)
	assert.Equal(t, "1.00000000", plan.Rows[0].PrincipalBalance)
	assert.Equal(t, "-0.00000200", plan.Rows[1].Balance)
	assert.True(t, plan.Rows[1].Deleted)
	assert.Equal(t, "CNY", plan.Currency)

	t.Run("a correct grand total cannot hide a missing owner", func(t *testing.T) {
		bad := inv
		bad.WalletRows = inv.WalletRows[:1]
		_, err := PlanWallet(bad)
		require.ErrorContains(t, err, "incomplete")
	})
	t.Run("duplicate owner is not another balance credit", func(t *testing.T) {
		bad := inv
		bad.WalletRows = []WalletRow{inv.WalletRows[0], inv.WalletRows[0]}
		_, err := PlanWallet(bad)
		require.ErrorContains(t, err, "duplicate")
	})
	t.Run("sum mismatch cannot produce an importable plan", func(t *testing.T) {
		bad := inv
		bad.Wallet.Quota = "500000"
		_, err := PlanWallet(bad)
		require.ErrorContains(t, err, "do not match")
	})
	t.Run("a foreign source denomination is not silently relabeled CNY", func(t *testing.T) {
		withSourceRate := inv
		withSourceRate.MonetaryOptions = map[string]string{"QuotaPerUnit": "500000", "USDExchangeRate": "7.3"}
		_, err := PlanWallet(withSourceRate)
		require.ErrorContains(t, err, "CNY-denominated")
	})
}
