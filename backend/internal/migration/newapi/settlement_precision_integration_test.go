//go:build integration

package newapi

import (
	"context"
	"testing"
	"time"

	"github.com/Wei-Shaw/sub2api/internal/pkg/timezone"
	"github.com/Wei-Shaw/sub2api/internal/repository"
	"github.com/Wei-Shaw/sub2api/internal/service"
	"github.com/shopspring/decimal"
	"github.com/stretchr/testify/require"
)

func TestNativePlatformQuotaRetainsEightDecimalIncrementsAtLargeTotals(t *testing.T) {
	f := newNativeRecoveryFixture(t)
	ctx, db := f.ctx, f.db
	now := time.Now().UTC()
	_, err := db.ExecContext(ctx, `
		INSERT INTO user_platform_quotas (user_id, platform, daily_limit_cny,
			daily_usage_cny, weekly_usage_cny, monthly_usage_cny,
			daily_window_start, weekly_window_start, monthly_window_start)
		VALUES ($1, $2, 1, 1000000000.0000000100, 1000000000.0000000100, 1000000000.0000000100, $3, $4, $5)
	`, f.owner.ID, service.PlatformOpenAI, timezone.StartOfDay(now), timezone.StartOfWeek(now), now)
	require.NoError(t, err)
	repo, _, err := repository.NewDurableUsageBillingRepository(f.client, db, nil, t.TempDir())
	require.NoError(t, err)
	recorder := repo.(interface {
		ApplyWithUsageLog(context.Context, *service.UsageBillingCommand, *service.UsageLog) (*service.UsageBillingApplyResult, error)
	})
	cmd := &service.UsageBillingCommand{
		RequestID: "native-eight-decimal-precision", APIKeyID: f.key.ID, UserID: f.owner.ID,
		AccountID: f.account.ID, AccountType: service.AccountTypeAPIKey,
		QuotaPlatform: service.PlatformOpenAI, BalanceCost: 0.00000001,
		APIKeyQuotaCost: 0.00000001, APIKeyRateLimitCost: 0.00000001,
	}
	usage := &service.UsageLog{
		RequestID: cmd.RequestID, UserID: cmd.UserID, APIKeyID: cmd.APIKeyID, AccountID: cmd.AccountID,
		Model: "synthetic-eight-decimal-cost", InputTokens: 1, TotalCost: 0.00000001, ActualCost: 0.00000001,
		RateMultiplier: 1,
	}
	result, err := recorder.ApplyWithUsageLog(ctx, cmd, usage)
	require.NoError(t, err)
	require.True(t, result.Applied)
	result, err = recorder.ApplyWithUsageLog(ctx, cmd, usage)
	require.NoError(t, err)
	require.False(t, result.Applied)

	var daily, weekly, monthly string
	require.NoError(t, db.QueryRowContext(ctx, `SELECT daily_usage_cny::text, weekly_usage_cny::text, monthly_usage_cny::text
		FROM user_platform_quotas WHERE user_id=$1 AND platform=$2`, f.owner.ID, service.PlatformOpenAI).Scan(&daily, &weekly, &monthly))
	for _, total := range []string{daily, weekly, monthly} {
		require.Equal(t, "1000000000.0000000200", total, "an 8dp quota increment must neither vanish nor be rounded through float64")
	}
	var balance, logged string
	require.NoError(t, db.QueryRowContext(ctx, "SELECT balance::text FROM users WHERE id=$1", f.owner.ID).Scan(&balance))
	require.Equal(t, "99.99999999", balance)
	require.NoError(t, db.QueryRowContext(ctx, "SELECT actual_cost::text FROM usage_logs WHERE api_key_id=$1 AND request_id=$2", f.key.ID, cmd.RequestID).Scan(&logged))
	require.True(t, decimal.RequireFromString("0.00000001").Equal(decimal.RequireFromString(logged)))
}
