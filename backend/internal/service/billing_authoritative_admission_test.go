//go:build unit

package service

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/Wei-Shaw/sub2api/internal/config"
	"github.com/stretchr/testify/require"
)

type staleMonetaryCache struct {
	balanceEligibilityCacheStub
	subscription *SubscriptionCacheData
	windows      *APIKeyRateLimitCacheData
}

func (s *staleMonetaryCache) GetSubscriptionCache(context.Context, int64, int64) (*SubscriptionCacheData, error) {
	return s.subscription, nil
}

func (s *staleMonetaryCache) GetAPIKeyRateLimit(context.Context, int64) (*APIKeyRateLimitCacheData, error) {
	return s.windows, nil
}

type authoritativeSubscriptionRepo struct {
	UserSubscriptionRepository
	subscription *UserSubscription
}

func (r *authoritativeSubscriptionRepo) GetActiveByUserIDAndGroupID(context.Context, int64, int64) (*UserSubscription, error) {
	return r.subscription, nil
}

func TestMonetaryAdmissionRejectsStaleBalanceRefilledAfterSettlement(t *testing.T) {
	cache := &balanceEligibilityCacheStub{balance: 100}
	svc := NewBillingCacheService(cache, &balanceLoadUserRepoStub{balance: 0}, nil, nil, nil, nil, &config.Config{}, nil)
	t.Cleanup(svc.Stop)
	err := svc.CheckBillingEligibility(context.Background(), &User{ID: 1}, nil, nil, nil, "")
	require.ErrorIs(t, err, ErrInsufficientBalance)
}

func TestMonetaryAdmissionRejectsStaleSubscriptionRefilledAfterSettlement(t *testing.T) {
	expires := time.Now().Add(time.Hour)
	limit := 10.0
	subscription := &UserSubscription{ID: 2, Status: StatusActive, ExpiresAt: expires, DailyUsageCNY: limit}
	cache := &staleMonetaryCache{subscription: &SubscriptionCacheData{Status: StatusActive, ExpiresAt: expires}}
	svc := NewBillingCacheService(cache, nil, &authoritativeSubscriptionRepo{subscription: subscription}, nil, nil, nil, &config.Config{}, nil)
	t.Cleanup(svc.Stop)
	group := &Group{ID: 3, SubscriptionType: SubscriptionTypeSubscription, DailyLimitCNY: &limit}
	err := svc.CheckBillingEligibility(context.Background(), &User{ID: 1}, nil, group, subscription, "")
	require.ErrorIs(t, err, ErrDailyLimitExceeded)
}

func TestMonetaryAdmissionRechecksTotalQuotaAfterStaleAuthentication(t *testing.T) {
	svc := NewBillingCacheService(nil, &balanceLoadUserRepoStub{balance: 100}, nil,
		&fixedChargeAPIKeyRepoStub{data: &APIKeyRateLimitData{QuotaUsed: 10}}, nil, nil, &config.Config{}, nil)
	t.Cleanup(svc.Stop)
	err := svc.CheckBillingEligibility(context.Background(), &User{ID: 1}, &APIKey{ID: 4, Quota: 10, QuotaUsed: 0}, nil, nil, "")
	require.ErrorIs(t, err, ErrAPIKeyQuotaExhausted)
}

func TestMonetaryPlatformAdmissionRejectsStaleSnapshotsAndUnavailableLedger(t *testing.T) {
	limit := 10.0
	today := currentDayStart()
	for _, tc := range []struct {
		name string
		err  error
		want error
	}{
		{"stale usage", nil, ErrUserPlatformDailyQuotaExhausted},
		{"unavailable ledger", errors.New("ledger unavailable"), ErrBillingServiceUnavailable},
	} {
		t.Run(tc.name, func(t *testing.T) {
			repo := &fakeQuotaRepo{rec: &UserPlatformQuotaRecord{
				DailyLimitCNY: &limit, DailyUsageCNY: limit, DailyWindowStart: today,
			}, err: tc.err}
			for _, entry := range []*UserPlatformQuotaCacheEntry{
				{SchemaVersion: UserPlatformQuotaCacheSchemaV1, DailyLimitCNY: &limit, DailyWindowStart: today},
				{SchemaVersion: UserPlatformQuotaCacheSchemaV1},
			} {
				svc := newServiceForPreflight(t, repo, &fakeFullCache{entry: entry})
				err := svc.checkUserPlatformQuotaEligibility(context.Background(), 1, PlatformAnthropic)
				require.ErrorIs(t, err, tc.want)
				require.True(t, svc.HasUserPlatformQuotaLimit(context.Background(), 1, PlatformAnthropic),
					"a stale missing-row sentinel must not hide a configured limit")
			}
		})
	}
}

func TestMonetaryWindowAdmissionRejectsStaleCacheAndUnavailableLedger(t *testing.T) {
	now := time.Now()
	for _, tc := range []struct {
		name string
		data *APIKeyRateLimitData
		err  error
		want error
	}{
		{"exhausted ledger", &APIKeyRateLimitData{Usage5h: 10, Window5hStart: &now}, nil, ErrAPIKeyRateLimit5hExceeded},
		{"unavailable ledger", nil, errors.New("ledger unavailable"), ErrBillingServiceUnavailable},
	} {
		t.Run(tc.name, func(t *testing.T) {
			svc := &BillingCacheService{
				cache:                 &staleMonetaryCache{windows: &APIKeyRateLimitCacheData{Window5h: now.Unix()}},
				apiKeyRateLimitLoader: &simpleModeRateLimitLoaderStub{data: tc.data, err: tc.err},
			}
			err := svc.checkAPIKeyRateLimits(context.Background(), &APIKey{ID: 4, RateLimit5h: 10})
			require.ErrorIs(t, err, tc.want)
		})
	}
}
