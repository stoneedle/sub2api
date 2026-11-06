//go:build unit

package service

import (
	"github.com/stretchr/testify/require"
	"math"
	"testing"
)

func TestGiftBalanceValueRejectsSignedNonfiniteAndRoundedCredits(t *testing.T) {
	for _, tc := range []struct {
		name  string
		value float64
		valid bool
	}{
		{"one quantum", 0.00000001, true}, {"normal", 1.25, true}, {"zero", 0, false}, {"debit", -1, false}, {"nan", math.NaN(), false}, {"infinity", math.Inf(1), false}, {"rounded away", 0.000000001, false}, {"native overflow", 1e12, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			err := validateGiftBalanceValue(RedeemTypeBalanceGift, tc.value)
			if tc.valid {
				require.NoError(t, err)
			} else {
				require.Error(t, err)
			}
		})
	}
	require.NoError(t, validateGiftBalanceValue(RedeemTypeBalance, -1), "ordinary signed admin refunds retain their native contract")
}
