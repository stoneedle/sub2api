//go:build unit

package service

import (
	"context"
	"testing"

	"github.com/Wei-Shaw/sub2api/internal/config"
	"github.com/stretchr/testify/require"
)

type pendingBillingUser int64

func (u pendingBillingUser) PendingUsageBilling(userID int64) bool { return int64(u) == userID }

func TestPendingUsageBillingBlocksEveryMonetaryAdmissionMode(t *testing.T) {
	for _, tc := range []struct {
		name    string
		cfg     config.Config
		blocked bool
	}{
		{"standard", config.Config{RunMode: config.RunModeStandard}, true},
		{"simple monetary key windows", config.Config{RunMode: config.RunModeSimple, SimpleModeKeyRateLimitEnabled: true}, true},
		{"explicitly non-billing simple mode", config.Config{RunMode: config.RunModeSimple}, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			svc := &BillingCacheService{cfg: &tc.cfg, settlementGuard: pendingBillingUser(41)}
			err := svc.CheckBillingEligibility(context.Background(), &User{ID: 41}, &APIKey{ID: 11}, nil, nil, PlatformOpenAI)
			if tc.blocked {
				require.ErrorIs(t, err, ErrBillingServiceUnavailable)
			} else {
				require.NoError(t, err)
			}
		})
	}
}

func TestReconciledNativeBillingDoesNotApplyAnotherCacheDelta(t *testing.T) {
	for _, subscription := range []bool{false, true} {
		writes := make(chan cacheWriteTask, 4)
		groupID := int64(5)
		deferred := &DeferredService{}
		finalizePostUsageBilling(context.Background(), &postUsageBillingParams{
			Cost: &CostBreakdown{ActualCost: 3}, User: &User{ID: 7},
			APIKey: &APIKey{ID: 13, GroupID: &groupID, RateLimit5h: 10}, Account: &Account{ID: 9},
			IsSubscriptionBill: subscription,
		}, &billingDeps{
			billingCacheService: &BillingCacheService{cacheWriteChan: writes}, deferredService: deferred,
		}, &UsageBillingApplyResult{Applied: true, CacheUpdatesHandled: true, PlatformQuotaCommitted: true})
		require.Empty(t, writes, "invalidated caches must reload committed DB values, not apply a second delta")
		_, scheduled := deferred.lastUsedUpdates.Load(int64(9))
		require.True(t, scheduled, "account activity must still be updated")
	}
}
