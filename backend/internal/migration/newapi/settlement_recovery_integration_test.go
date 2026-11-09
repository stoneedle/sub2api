//go:build integration

package newapi

import (
	"context"
	"database/sql"
	"database/sql/driver"
	"errors"
	"os"
	"path/filepath"
	"sync/atomic"
	"testing"
	"time"

	"entgo.io/ent/dialect"
	entsql "entgo.io/ent/dialect/sql"
	"github.com/Wei-Shaw/sub2api/ent"
	"github.com/Wei-Shaw/sub2api/internal/config"
	"github.com/Wei-Shaw/sub2api/internal/repository"
	"github.com/Wei-Shaw/sub2api/internal/service"
	"github.com/google/uuid"
	"github.com/lib/pq"
	"github.com/redis/go-redis/v9"
	"github.com/shopspring/decimal"
	"github.com/stretchr/testify/require"
)

// This uses only the explicitly fenced, existing sub2api_dev PostgreSQL. The
// completed usage is synthetic; no upstream, payment or new database is used.
func TestNativeDurableSettlementRecoversAfterRestartWithoutReplayingRequest(t *testing.T) {
	testNativeRecovery(t, false)
}

func TestNativeDurableSettlementUnknownCommitOutcomeDoesNotDoubleCharge(t *testing.T) {
	testNativeRecovery(t, true)
}

func testNativeRecovery(t *testing.T, loseCommitAck bool) {
	t.Helper()
	f := newNativeRecoveryFixture(t)
	ctx, db, client := f.ctx, f.db, f.client
	dir := t.TempDir()
	local := nativeMigrationTargetConfig(t)
	require.Contains(t, []string{"localhost", "127.0.0.1", "::1"}, local.Redis.Host)
	require.Equal(t, 2, local.Redis.DB, "use only the existing native development Redis namespace")
	rdb := repository.InitRedis(local)
	t.Cleanup(func() { require.NoError(t, rdb.Close()) })
	require.NoError(t, rdb.Ping(ctx).Err())
	cache := repository.NewBillingCache(rdb)
	t.Cleanup(func() {
		require.NoError(t, cache.InvalidateUserBalance(context.Background(), f.owner.ID))
		require.NoError(t, cache.InvalidateAPIKeyRateLimit(context.Background(), f.key.ID))
		require.NoError(t, cache.DeleteUserPlatformQuotaCache(context.Background(), f.owner.ID, service.PlatformOpenAI))
	})
	require.NoError(t, cache.SetUserBalance(ctx, f.owner.ID, 100))
	applyDB := db
	if loseCommitAck {
		connector, err := pq.NewConnector(local.Database.DSNWithTimezone(local.Timezone))
		require.NoError(t, err)
		fault := &commitAckLossConnector{Connector: connector}
		fault.loseNext.Store(true)
		applyDB = sql.OpenDB(fault)
		t.Cleanup(func() { require.NoError(t, applyDB.Close()) })
	}
	billingRepo, oldRecovery, err := repository.NewDurableUsageBillingRepository(client, applyDB, cache, dir)
	require.NoError(t, err)
	t.Cleanup(oldRecovery.Stop)
	cfg := &config.Config{RunMode: config.RunModeStandard}
	cfg.Default.RateMultiplier = 1
	billing := service.NewBillingService(cfg, nil)
	channels := service.NewChannelService(repository.NewChannelRepository(db), nil, nil, nil, nil)
	resolver := service.NewModelPricingResolver(channels, billing)
	users := repository.NewUserRepository(client, db)
	rates := repository.NewUserGroupRateRepository(db)
	usage := repository.NewUsageLogRepository(client, db)
	gateway := service.NewOpenAIGatewayService(nil, usage, billingRepo, users, nil, rates, nil, cfg, nil, nil, billing, nil, &service.BillingCacheService{}, nil, &service.DeferredService{}, nil, nil, resolver, channels, nil, nil, nil)
	one := 1.0
	quotaRepo := repository.NewUserPlatformQuotaRepository(client)
	require.NoError(t, quotaRepo.BulkInsertInitial(ctx, []repository.UserPlatformQuotaRecord{{UserID: f.owner.ID, Platform: service.PlatformOpenAI, DailyLimitCNY: &one}}))
	require.NoError(t, cache.SetAPIKeyRateLimit(ctx, f.key.ID, &service.APIKeyRateLimitCacheData{Usage5h: 0.5}))
	require.NoError(t, cache.SetUserPlatformQuotaCache(ctx, f.owner.ID, service.PlatformOpenAI, &service.UserPlatformQuotaCacheEntry{SchemaVersion: 1, DailyLimitCNY: &one, DailyUsageCNY: 0.5}, time.Minute))

	var before, after string
	require.NoError(t, db.QueryRowContext(ctx, "SELECT balance::text FROM users WHERE id=$1", f.owner.ID).Scan(&before))
	if !loseCommitAck {
		_, err = db.ExecContext(ctx, "UPDATE api_keys SET quota_used=999999999999.99999999 WHERE id=$1", f.key.ID)
		require.NoError(t, err)
	}
	input := &service.OpenAIRecordUsageInput{
		Result: &service.OpenAIForwardResult{
			RequestID: "durable-settlement-restart", Model: "migration-settlement-token",
			Usage: service.OpenAIUsage{InputTokens: 10, OutputTokens: 5}, Duration: time.Millisecond,
		},
		APIKey: f.key, User: f.owner, Account: f.account, QuotaPlatform: service.PlatformOpenAI,
		APIKeyService: service.NewAPIKeyService(repository.NewAPIKeyRepository(client, db), users, repository.NewGroupRepository(client, db), nil, rates, nil, cfg),
	}
	err = gateway.RecordUsage(service.WithResolvedTargetPlatform(ctx, service.PlatformOpenAI), input)
	if loseCommitAck {
		require.ErrorIs(t, err, errCommitAckLost)
	} else {
		var pgError *pq.Error
		require.ErrorAs(t, err, &pgError)
		require.Equal(t, pq.ErrorCode("22003"), pgError.Code)
	}
	blocked := service.ProvideBillingCacheService(cache, billingRepo, users, nil, repository.NewAPIKeyRepository(client, db), nil, rates, cfg, nil)
	t.Cleanup(blocked.Stop)
	require.ErrorIs(t, blocked.CheckBillingEligibility(ctx, f.owner, f.key, f.group, nil, service.PlatformOpenAI), service.ErrBillingServiceUnavailable, "unsettled usage must prevent further admission")
	require.NoError(t, db.QueryRowContext(ctx, "SELECT balance::text FROM users WHERE id=$1", f.owner.ID).Scan(&after))
	if loseCommitAck {
		require.Equal(t, "0.00007813", decimal.RequireFromString(before).Sub(decimal.RequireFromString(after)).String(), "the real transaction committed despite the returned acknowledgement error")
	} else {
		require.Equal(t, before, after, "a failed transaction must roll back the wallet")
	}
	var platformUsage float64
	var claims int
	require.NoError(t, db.QueryRowContext(ctx, "SELECT count(*) FROM usage_billing_dedup WHERE request_id=$1 AND api_key_id=$2", input.Result.RequestID, f.key.ID).Scan(&claims))
	expectedClaims, expectedPlatformUsage := 0, 0.0
	if loseCommitAck {
		expectedClaims, expectedPlatformUsage = 1, 0.00007813
	}
	require.Equal(t, expectedClaims, claims)
	require.NoError(t, db.QueryRowContext(ctx, "SELECT daily_usage_cny FROM user_platform_quotas WHERE user_id=$1 AND platform=$2", f.owner.ID, service.PlatformOpenAI).Scan(&platformUsage))
	require.InDelta(t, expectedPlatformUsage, platformUsage, 1e-12)
	entries, err := os.ReadDir(filepath.Join(dir, "usage-billing-pending"))
	require.NoError(t, err)
	require.Len(t, entries, 1, "completed usage must have a durable intent despite DB rollback")

	if !loseCommitAck {
		_, err = db.ExecContext(ctx, "UPDATE api_keys SET quota_used=0.00001 WHERE id=$1", f.key.ID)
		require.NoError(t, err)
	}
	// Discard all request/service state. Only the persisted native accounting
	// facts are available to a newly constructed repository/worker.
	restartedRepo, recovery, err := repository.NewDurableUsageBillingRepository(client, db, cache, dir)
	require.NoError(t, err)
	t.Cleanup(recovery.Stop)
	guard := restartedRepo.(interface{ PendingUsageBilling(int64) bool })
	require.True(t, guard.PendingUsageBilling(f.owner.ID))
	recovery.Start()
	require.Eventually(t, func() bool {
		return !guard.PendingUsageBilling(f.owner.ID)
	}, 10*time.Second, 10*time.Millisecond, "the production worker must recover without another RecordUsage call")
	recovery.Stop()
	_, err = cache.GetUserBalance(ctx, f.owner.ID)
	require.ErrorIs(t, err, redis.Nil, "stale pre-debit balance must not survive recovery")
	_, err = cache.GetAPIKeyRateLimit(ctx, f.key.ID)
	require.ErrorIs(t, err, redis.Nil)
	_, found, err := cache.GetUserPlatformQuotaCache(ctx, f.owner.ID, service.PlatformOpenAI)
	require.NoError(t, err)
	require.False(t, found)

	var logged, keyUsed, keyWindow, quotaUsed string
	require.NoError(t, db.QueryRowContext(ctx, "SELECT balance::text FROM users WHERE id=$1", f.owner.ID).Scan(&after))
	debit := decimal.RequireFromString(before).Sub(decimal.RequireFromString(after))
	require.Equal(t, "0.00007813", debit.String())
	require.NoError(t, db.QueryRowContext(ctx, "SELECT actual_cost::text FROM usage_logs WHERE request_id=$1 AND api_key_id=$2", input.Result.RequestID, f.key.ID).Scan(&logged))
	require.True(t, debit.Equal(decimal.RequireFromString(logged)))
	require.NoError(t, db.QueryRowContext(ctx, "SELECT quota_used::text, usage_5h::text FROM api_keys WHERE id=$1", f.key.ID).Scan(&keyUsed, &keyWindow))
	require.True(t, debit.Equal(decimal.RequireFromString(keyUsed).Sub(decimal.RequireFromString("0.00001"))))
	require.True(t, debit.Equal(decimal.RequireFromString(keyWindow)))
	require.NoError(t, db.QueryRowContext(ctx, "SELECT daily_usage_cny::text FROM user_platform_quotas WHERE user_id=$1 AND platform=$2", f.owner.ID, service.PlatformOpenAI).Scan(&quotaUsed))
	require.True(t, debit.Equal(decimal.RequireFromString(quotaUsed)), "platform quota is in the same idempotent transaction")
	entries, err = os.ReadDir(filepath.Join(dir, "usage-billing-pending"))
	require.NoError(t, err)
	require.Empty(t, entries)

	// The caller may still retry after losing its acknowledgement. Neither the
	// recovered wallet nor any key/platform quota may be incremented twice.
	require.NoError(t, gateway.RecordUsage(service.WithResolvedTargetPlatform(context.Background(), service.PlatformOpenAI), input))
	var repeated string
	require.NoError(t, db.QueryRowContext(ctx, "SELECT balance::text FROM users WHERE id=$1", f.owner.ID).Scan(&repeated))
	require.Equal(t, after, repeated)
	require.NoError(t, db.QueryRowContext(ctx, "SELECT daily_usage_cny::text FROM user_platform_quotas WHERE user_id=$1 AND platform=$2", f.owner.ID, service.PlatformOpenAI).Scan(&repeated))
	require.Equal(t, quotaUsed, repeated)
}

// The migration fixture requires an empty target because it imports source IDs.
// Recovery instead owns fresh synthetic IDs and can coexist with dev users.
func newNativeRecoveryFixture(t *testing.T) nativeSettlementFixture {
	t.Helper()
	ctx, db := nativeMigrationTarget(t)
	client := ent.NewClient(ent.Driver(entsql.OpenDB(dialect.Postgres, db)))
	var f nativeSettlementFixture
	f.ctx, f.db, f.client = ctx, db, client
	tag := "billing-recovery-" + uuid.NewString()
	keyValue := "sk-synthetic-" + tag
	channelRepo := repository.NewChannelRepository(db)
	channel := &service.Channel{}
	var baselineUsers int
	require.NoError(t, db.QueryRowContext(ctx, "SELECT count(*) FROM users").Scan(&baselineUsers))
	t.Cleanup(func() {
		cleanup := context.Background()
		if f.key != nil && f.key.ID != 0 {
			for _, table := range []string{"usage_billing_dedup", "usage_billing_dedup_archive", "usage_logs"} {
				_, err := db.ExecContext(cleanup, "DELETE FROM "+table+" WHERE api_key_id=$1", f.key.ID)
				require.NoError(t, err)
			}
			_, err := db.ExecContext(cleanup, "DELETE FROM api_keys WHERE id=$1 AND key=$2", f.key.ID, keyValue)
			require.NoError(t, err)
		}
		if channel.ID != 0 {
			require.NoError(t, channelRepo.Delete(cleanup, channel.ID))
		}
		if f.account != nil && f.account.ID != 0 {
			_, err := db.ExecContext(cleanup, "DELETE FROM accounts WHERE id=$1 AND name=$2", f.account.ID, tag)
			require.NoError(t, err)
		}
		if f.group != nil && f.group.ID != 0 {
			_, err := db.ExecContext(cleanup, "DELETE FROM scheduler_outbox WHERE group_id=$1 OR account_id=$2", f.group.ID, f.account.ID)
			require.NoError(t, err)
			_, err = db.ExecContext(cleanup, "DELETE FROM groups WHERE id=$1 AND name=$2", f.group.ID, tag)
			require.NoError(t, err)
		}
		if f.owner != nil && f.owner.ID != 0 {
			_, err := db.ExecContext(cleanup, "DELETE FROM users WHERE id=$1 AND email=$2", f.owner.ID, tag+"@example.test")
			require.NoError(t, err)
		}
		_, err := db.ExecContext(cleanup, "DELETE FROM auth_cache_invalidation_outbox WHERE cache_key=encode(sha256(convert_to($1, 'UTF8')), 'hex')", keyValue)
		require.NoError(t, err)
		var afterUsers int
		require.NoError(t, db.QueryRowContext(cleanup, "SELECT count(*) FROM users").Scan(&afterUsers))
		require.Equal(t, baselineUsers, afterUsers, "preserve every existing development identity")
	})
	f.owner = &service.User{Email: tag + "@example.test", PasswordHash: "synthetic-not-a-login", Role: service.RoleUser, Status: service.StatusDisabled, Balance: 100, Concurrency: 1}
	require.NoError(t, repository.NewUserRepository(client, db).Create(ctx, f.owner))
	f.group = &service.Group{Name: tag, Platform: service.PlatformOpenAI, Status: service.StatusDisabled, SubscriptionType: service.SubscriptionTypeStandard, RateMultiplier: 1.25}
	require.NoError(t, repository.NewGroupRepository(client, db).Create(ctx, f.group))
	one := 1.0
	f.account = &service.Account{Name: tag, Platform: service.PlatformOpenAI, Type: service.AccountTypeAPIKey, Status: service.StatusDisabled, Schedulable: false, Concurrency: 1, RateMultiplier: &one, Credentials: map[string]any{"api_key": "synthetic-not-real"}}
	require.NoError(t, repository.NewAccountRepository(client, db, nil).Create(ctx, f.account))
	f.key = &service.APIKey{UserID: f.owner.ID, GroupID: &f.group.ID, Name: tag, Key: keyValue, Status: service.StatusActive, Quota: 1, QuotaUsed: 0.00001, RateLimit5h: 1, Group: f.group}
	require.NoError(t, repository.NewAPIKeyRepository(client, db).Create(ctx, f.key))
	inputPrice, outputPrice := 0.00000125, 0.00001
	*channel = service.Channel{Name: tag, Status: service.StatusActive, GroupIDs: []int64{f.group.ID}, ModelPricing: []service.ChannelModelPricing{{Platform: service.PlatformOpenAI, Models: []string{"migration-settlement-token"}, InputPrice: &inputPrice, OutputPrice: &outputPrice, CacheWritePrice: new(float64), CacheReadPrice: new(float64)}}}
	require.NoError(t, channelRepo.Create(ctx, channel))
	return f
}

var errCommitAckLost = errors.New("synthetic acknowledgement loss after a real PostgreSQL commit")

type commitAckLossConnector struct {
	driver.Connector
	loseNext atomic.Bool
}

func (c *commitAckLossConnector) Connect(ctx context.Context) (driver.Conn, error) {
	conn, err := c.Connector.Connect(ctx)
	if err != nil {
		return nil, err
	}
	return &commitAckLossConn{Conn: conn, fault: c}, nil
}

type commitAckLossConn struct {
	driver.Conn
	fault *commitAckLossConnector
}

func (c *commitAckLossConn) BeginTx(ctx context.Context, opts driver.TxOptions) (driver.Tx, error) {
	tx, err := c.Conn.(driver.ConnBeginTx).BeginTx(ctx, opts)
	if err != nil {
		return nil, err
	}
	return &commitAckLossTx{Tx: tx, fault: c.fault}, nil
}

type commitAckLossTx struct {
	driver.Tx
	fault *commitAckLossConnector
}

func (t *commitAckLossTx) Commit() error {
	if err := t.Tx.Commit(); err != nil {
		return err
	}
	if t.fault.loseNext.CompareAndSwap(true, false) {
		return errCommitAckLost
	}
	return nil
}
