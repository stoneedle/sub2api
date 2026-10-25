//go:build integration

package newapi

import (
	"context"
	"database/sql"
	"errors"
	"testing"
	"time"

	"entgo.io/ent/dialect"
	entsql "entgo.io/ent/dialect/sql"
	"github.com/Wei-Shaw/sub2api/ent"
	"github.com/Wei-Shaw/sub2api/internal/config"
	"github.com/Wei-Shaw/sub2api/internal/repository"
	"github.com/Wei-Shaw/sub2api/internal/service"
	"github.com/lib/pq"
	"github.com/shopspring/decimal"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

type droppedSettlementUsageWriter struct {
	service.UsageLogRepository
	syncWriter interface {
		CreateBestEffortSync(context.Context, *service.UsageLog) error
	}
	syncCalls int
}

func (w *droppedSettlementUsageWriter) CreateBestEffort(context.Context, *service.UsageLog) error {
	return service.MarkUsageLogCreateDropped(errors.New("synthetic queue failure"))
}
func (w *droppedSettlementUsageWriter) CreateBestEffortSync(ctx context.Context, log *service.UsageLog) error {
	w.syncCalls++
	return w.syncWriter.CreateBestEffortSync(ctx, log)
}

type nativeSettlementFixture struct {
	ctx                    context.Context
	db                     *sql.DB
	client                 *ent.Client
	owner                  *service.User
	group                  *service.Group
	account, claudeAccount *service.Account
	otherAccounts          map[string]*service.Account
	key                    *service.APIKey
	disabledUserID         int64
}

const (
	migrationSizedImage       = "gpt-image-2"
	migrationAliasedImage     = "gpt-image-2.5-sunburst"
	migrationImageAliasTarget = "gpt-image-2.5-sunburst-4k"
)

var migrationAdditionalModels = map[string]string{
	service.PlatformGemini: "gemini-3.6-flash", service.PlatformKimi: "kimi-k3",
	service.PlatformDeepseek: "deepseek-v4.1-flash", service.PlatformGrok: "grok-4.5",
}

func (f nativeSettlementFixture) upstreamAccounts() []*service.Account {
	accounts := []*service.Account{f.account, f.claudeAccount}
	for _, platform := range []string{service.PlatformGemini, service.PlatformKimi, service.PlatformDeepseek, service.PlatformGrok} {
		accounts = append(accounts, f.otherAccounts[platform])
	}
	return accounts
}

// Shared native migration fixture; scoped cleanup owns only these exact IDs.
// Fixture FX=1 is NOT approval of a production currency/rounding contract.
func newNativeSettlementFixture(t *testing.T) nativeSettlementFixture {
	t.Helper()
	ctx, db := nativeMigrationTarget(t)
	client := ent.NewClient(ent.Driver(entsql.OpenDB(dialect.Postgres, db)))
	users := repository.NewUserRepository(client, db)
	keys := repository.NewAPIKeyRepository(client, db)
	groups := repository.NewGroupRepository(client, db)
	channelRepo := repository.NewChannelRepository(db)
	tables := []string{"users", "auth_identities", "api_keys", "groups", "accounts", "account_groups", "composite_model_routes", "scheduler_outbox", "user_group_rate_multipliers", "channels", "channel_groups", "channel_model_pricing", "channel_pricing_intervals", "usage_logs", "usage_billing_dedup"}
	baseline := map[string]int{}
	for _, table := range tables {
		var count int
		require.NoError(t, db.QueryRowContext(ctx, "SELECT count(*) FROM "+table).Scan(&count))
		baseline[table] = count
	}
	require.Zero(t, baseline["users"], "do not merge a synthetic identity fixture into real users")
	userIDs := []int64{}
	accountIDs := []int64{}
	var groupID, accountID, channelID, keyID int64
	t.Cleanup(func() {
		cleanup := context.Background()
		if keyID != 0 {
			_, err := db.ExecContext(cleanup, "DELETE FROM usage_billing_dedup WHERE api_key_id=$1", keyID)
			require.NoError(t, err)
			_, err = db.ExecContext(cleanup, "DELETE FROM usage_billing_dedup_archive WHERE api_key_id=$1", keyID)
			require.NoError(t, err)
		}
		_, err := db.ExecContext(cleanup, "DELETE FROM users WHERE id=ANY($1) AND email=ANY($2)", pq.Array(userIDs), pq.Array([]string{"migration-owner@example.test", "migration-disabled@example.test"}))
		require.NoError(t, err)
		if channelID != 0 {
			require.NoError(t, channelRepo.Delete(cleanup, channelID))
		}
		_, err = db.ExecContext(cleanup, "DELETE FROM accounts WHERE id=ANY($1)", pq.Array(accountIDs))
		require.NoError(t, err)
		_, err = db.ExecContext(cleanup, "DELETE FROM scheduler_outbox WHERE group_id=$1 OR account_id=ANY($2)", groupID, pq.Array(accountIDs))
		require.NoError(t, err)
		if groupID != 0 {
			_, err = db.ExecContext(cleanup, "DELETE FROM groups WHERE id=$1", groupID)
			require.NoError(t, err)
		}
		for _, table := range tables {
			var count int
			require.NoError(t, db.QueryRowContext(cleanup, "SELECT count(*) FROM "+table).Scan(&count))
			assert.Equal(t, baseline[table], count, "preserve native %s", table)
		}
	})
	b, m := userBundleFixture(t)
	m.USDPerCNY = "1"
	imported, err := ImportUsers(ctx, db, b, m, true)
	require.NoError(t, err)
	for _, id := range imported.UserIDs {
		userIDs = append(userIDs, id)
	}
	owner, err := users.GetByID(ctx, imported.UserIDs[1])
	require.NoError(t, err)
	group := service.Group{Name: "New API / settlement-contract", Platform: service.PlatformComposite, Status: service.StatusActive, SubscriptionType: service.SubscriptionTypeStandard, RateMultiplier: 4, IsExclusive: true, LongContextPricingEnabled: true, AllowImageGeneration: true, ImageRateMultiplier: 1, PeakRateMultiplier: 1, ModelAllowlist: service.GroupModelAllowlist{Enabled: true, Models: []string{"migration-settlement-token", "gpt-image-1", migrationSizedImage, migrationAliasedImage}}}
	for _, platform := range []string{service.PlatformGemini, service.PlatformKimi, service.PlatformDeepseek, service.PlatformGrok} {
		group.ModelAllowlist.Models = append(group.ModelAllowlist.Models, migrationAdditionalModels[platform])
	}
	require.NoError(t, groups.Create(ctx, &group))
	groupID = group.ID
	for _, model := range group.ModelAllowlist.Models {
		target := service.PlatformOpenAI
		for platform, name := range migrationAdditionalModels {
			if model == name {
				target = platform
			}
		}
		route := service.CompositeModelRoute{GroupID: groupID, PublicModel: model, MatchType: "exact", TargetPlatform: target, Endpoint: "any", Priority: 100, Enabled: true}
		require.NoError(t, repository.NewCompositeModelRouteRepository(client).Create(ctx, &route))
	}
	one := 1.0
	account := service.Account{Name: "settlement-fixture-never-forwarded", Platform: service.PlatformOpenAI, Type: service.AccountTypeAPIKey, Status: service.StatusDisabled, Schedulable: false, Concurrency: 1, RateMultiplier: &one, Credentials: map[string]any{"api_key": "synthetic-not-real", "base_url": "https://example.test"}}
	require.NoError(t, repository.NewAdminAccountRepository(client, db, nil).CreateWithAccountGroups(ctx, &account, []service.AccountGroup{{GroupID: groupID, Priority: 1}}))
	accountID = account.ID
	accountIDs = append(accountIDs, accountID)
	claudeAccount := account
	claudeAccount.ID = 0
	claudeAccount.Name = "settlement-anthropic-never-forwarded"
	claudeAccount.Platform = service.PlatformAnthropic
	require.NoError(t, repository.NewAdminAccountRepository(client, db, nil).CreateWithAccountGroups(ctx, &claudeAccount, []service.AccountGroup{{GroupID: groupID, Priority: 1}}))
	accountIDs = append(accountIDs, claudeAccount.ID)
	claudeRoute := service.CompositeModelRoute{GroupID: groupID, PublicModel: "migration-settlement-token", MatchType: "exact", TargetPlatform: service.PlatformAnthropic, Endpoint: service.CompositeRouteEndpointMessages, Priority: 200, Enabled: true}
	require.NoError(t, repository.NewCompositeModelRouteRepository(client).Create(ctx, &claudeRoute))
	otherAccounts := map[string]*service.Account{}
	for i, platform := range []string{service.PlatformGemini, service.PlatformKimi, service.PlatformDeepseek, service.PlatformGrok} {
		base := "https://example.test"
		source := sourceChannel{ID: int64(100 + i), Name: "migration-memory-" + platform, Key: "synthetic-not-real", Status: 1, BaseURL: &base, Group: "settlement-contract", Models: migrationAdditionalModels[platform]}
		planned, _, err := convertAccount(source, platform, 1, nil)
		require.NoError(t, err)
		a := planned.Native
		require.NoError(t, repository.NewAdminAccountRepository(client, db, nil).CreateWithAccountGroups(ctx, &a, []service.AccountGroup{{GroupID: groupID, Priority: a.Priority}}))
		accountIDs = append(accountIDs, a.ID)
		otherAccounts[platform] = &a
	}
	key := service.APIKey{UserID: owner.ID, GroupID: &groupID, Name: "settlement-fixture", Key: "sk-migration-settlement-fixture", Status: service.StatusActive, Quota: 1, QuotaUsed: 0.00001, RateLimit5h: 1}
	require.NoError(t, keys.Create(ctx, &key))
	keyID = key.ID
	key.Group = &group
	rates := repository.NewUserGroupRateRepository(db)
	require.NoError(t, rates.SyncUserGroupRates(ctx, owner.ID, map[int64]*float64{groupID: floatPointer(1.25)}))
	imagePrice := "0.1"
	book := PricingBook{Name: "offline settlement fixture", USDPerCNY: "1", ExpectedModels: 2, BaseGroupIDs: []int64{groupID}, Models: []PricingContract{{Model: "migration-settlement-token", Platforms: []string{service.PlatformOpenAI, service.PlatformAnthropic}, Expression: `tier("base", p * 1.25 + c * 10 + cr * 0.1 + cc * 1.5 + cc1h * 2.5)`}, {Model: "gpt-image-1", Platforms: []string{service.PlatformOpenAI}, ImagePriceCNY: &imagePrice}}}
	for _, model := range []string{migrationSizedImage, migrationAliasedImage} {
		book.Models = append(book.Models, PricingContract{Model: model, Platforms: []string{service.PlatformOpenAI}, ImagePriceCNY: &imagePrice})
	}
	// Deliberately different upstream-name tariff: an alias must retain the
	// requested model's price, never silently switch to its provider name.
	upstreamImagePrice := "0.7"
	book.Models = append(book.Models, PricingContract{Model: migrationImageAliasTarget, Platforms: []string{service.PlatformOpenAI}, ImagePriceCNY: &upstreamImagePrice})
	for _, platform := range []string{service.PlatformGemini, service.PlatformKimi, service.PlatformDeepseek, service.PlatformGrok} {
		book.Models = append(book.Models, PricingContract{Model: migrationAdditionalModels[platform], Platforms: []string{platform}, Expression: book.Models[0].Expression})
	}
	book.ExpectedModels = len(book.Models)
	priceReceipt, err := ImportPriceBook(ctx, db, book)
	require.NoError(t, err)
	channelID = priceReceipt.ChannelID
	nativeChannel, err := channelRepo.GetByID(ctx, channelID)
	require.NoError(t, err)
	nativeChannel.Status = service.StatusActive
	require.NoError(t, channelRepo.Update(ctx, nativeChannel))
	return nativeSettlementFixture{ctx: ctx, db: db, client: client, owner: owner, group: &group, account: &account, claudeAccount: &claudeAccount, otherAccounts: otherAccounts, key: &key, disabledUserID: imported.UserIDs[2]}
}

// Uses the real post-forward native gateway billing entry and PostgreSQL, but
// supplies completed synthetic usage directly: no upstream/server is started.
func TestNativeMigratedWalletKeyAndPriceBookSettlement(t *testing.T) {
	f := newNativeSettlementFixture(t)
	ctx, db, client := f.ctx, f.db, f.client
	var err error
	keys := repository.NewAPIKeyRepository(client, db)
	owner, group := f.owner, f.group
	account, claudeAccount, key := *f.account, *f.claudeAccount, *f.key
	groupID, accountID, keyID := group.ID, account.ID, key.ID
	users := repository.NewUserRepository(client, db)
	groups := repository.NewGroupRepository(client, db)
	rates := repository.NewUserGroupRateRepository(db)
	channelRepo := repository.NewChannelRepository(db)
	cfg := &config.Config{RunMode: config.RunModeStandard}
	cfg.Default.RateMultiplier = 7
	billing := service.NewBillingService(cfg, nil)
	channels := service.NewChannelService(channelRepo, nil, nil, nil, nil)
	resolver := service.NewModelPricingResolver(channels, billing)
	keyService := service.NewAPIKeyService(keys, users, groups, nil, rates, nil, cfg)
	usage := repository.NewUsageLogRepository(client, db)
	billingRepo := repository.NewUsageBillingRepository(client, db)
	newGateway := func() *service.OpenAIGatewayService {
		return service.NewOpenAIGatewayService(nil, usage, billingRepo, users, nil, rates, nil, cfg, nil, nil, billing, nil, &service.BillingCacheService{}, nil, &service.DeferredService{}, nil, nil, resolver, channels, nil, nil, nil)
	}
	gateway := newGateway()
	requestCtx := service.WithResolvedTargetPlatform(ctx, service.PlatformOpenAI)
	input := &service.OpenAIRecordUsageInput{Result: &service.OpenAIForwardResult{RequestID: "migration-settlement-rounding", Model: "migration-settlement-token", UpstreamModel: "migration-settlement-token", Usage: service.OpenAIUsage{InputTokens: 10, OutputTokens: 5}, Duration: time.Millisecond}, APIKey: &key, User: owner, Account: &account, APIKeyService: keyService, RequestPayloadHash: "fixture-payload"}
	require.NoError(t, gateway.RecordUsage(requestCtx, input))
	var balance, quota, window, logged string
	require.NoError(t, db.QueryRowContext(ctx, "SELECT balance::text FROM users WHERE id=$1", owner.ID).Scan(&balance))
	require.NoError(t, db.QueryRowContext(ctx, "SELECT quota_used::text,usage_5h::text FROM api_keys WHERE id=$1", keyID).Scan(&quota, &window))
	require.NoError(t, db.QueryRowContext(ctx, "SELECT actual_cost::text FROM usage_logs WHERE request_id=$1 AND api_key_id=$2", input.Result.RequestID, keyID).Scan(&logged))
	debit := decimal.RequireFromString("1.000002").Sub(decimal.RequireFromString(balance))
	assert.Equal(t, "0.00007813", debit.String(), "native 8dp half-away rounding applies after the absolute user-group override, not 4*1.25")
	assert.True(t, decimal.RequireFromString(quota).Sub(decimal.RequireFromString("0.00001")).Equal(debit))
	assert.True(t, decimal.RequireFromString(window).Equal(debit))
	assert.True(t, decimal.RequireFromString(logged).Equal(debit), "usage actual_cost must equal the actual wallet/Key charge")
	t.Logf("raw=0.000078125 native_debit=%s source_quota_rounded_debit=0.000078 (FX=1 fixture only)", debit)
	// Bypass the hot duplicate cache: even a fresh repository must not let
	// later best-effort input rewrite a paid entry or turn it into a failure.
	coldUsage := repository.NewUsageLogRepository(client, db)
	duplicateLog := &service.UsageLog{UserID: owner.ID, APIKeyID: keyID, AccountID: accountID, RequestID: input.Result.RequestID, Model: "must-not-replace-paid-model", TotalCost: 7, ActualCost: 7, CreatedAt: time.Now()}
	writer := coldUsage.(interface {
		CreateBestEffort(context.Context, *service.UsageLog) error
	})
	require.NoError(t, writer.CreateBestEffort(ctx, duplicateLog))
	duplicateLog.ActualCost = 0
	require.NoError(t, writer.CreateBestEffort(ctx, duplicateLog))
	var preservedModel string
	require.NoError(t, db.QueryRowContext(ctx, "SELECT model, actual_cost::text FROM usage_logs WHERE request_id=$1 AND api_key_id=$2", input.Result.RequestID, keyID).Scan(&preservedModel, &logged))
	assert.Equal(t, input.Result.Model, preservedModel)
	assert.True(t, decimal.RequireFromString(logged).Equal(debit), "a paid log is immutable even on a cold cache")
	require.NoError(t, gateway.RecordUsage(requestCtx, input))
	var repeated string
	require.NoError(t, db.QueryRowContext(ctx, "SELECT balance::text FROM users WHERE id=$1", owner.ID).Scan(&repeated))
	assert.Equal(t, balance, repeated, "same request is not charged twice")
	var repeatQuota, repeatWindow string
	require.NoError(t, db.QueryRowContext(ctx, "SELECT quota_used::text, usage_5h::text FROM api_keys WHERE id=$1", keyID).Scan(&repeatQuota, &repeatWindow))
	assert.Equal(t, quota, repeatQuota)
	assert.Equal(t, window, repeatWindow)
	conflict := *input
	resultCopy := *input.Result
	resultCopy.Usage.OutputTokens++
	conflict.Result = &resultCopy
	err = gateway.RecordUsage(requestCtx, &conflict)
	require.ErrorIs(t, err, service.ErrUsageBillingRequestConflict)
	require.NoError(t, db.QueryRowContext(ctx, "SELECT balance::text FROM users WHERE id=$1", owner.ID).Scan(&repeated))
	assert.Equal(t, balance, repeated)
	// A real late numeric overflow occurs after wallet UPDATE, not a fake repo
	// error. The wallet, key, and dedup claim must all roll back together.
	_, err = db.ExecContext(ctx, "UPDATE api_keys SET quota_used=999999999999.99999999 WHERE id=$1", keyID)
	require.NoError(t, err)
	failed := *input
	failedResult := *input.Result
	failedResult.RequestID = "migration-settlement-rollback"
	failed.Result = &failedResult
	err = gateway.RecordUsage(requestCtx, &failed)
	require.Error(t, err)
	var pgErr *pq.Error
	require.ErrorAs(t, err, &pgErr)
	assert.Equal(t, pq.ErrorCode("22003"), pgErr.Code)
	require.NoError(t, db.QueryRowContext(ctx, "SELECT balance::text FROM users WHERE id=$1", owner.ID).Scan(&repeated))
	assert.Equal(t, balance, repeated)
	var claims int
	require.NoError(t, db.QueryRowContext(ctx, "SELECT count(*) FROM usage_billing_dedup WHERE request_id=$1 AND api_key_id=$2", failedResult.RequestID, keyID).Scan(&claims))
	assert.Zero(t, claims)
	require.NoError(t, db.QueryRowContext(ctx, "SELECT quota_used::text, usage_5h::text FROM api_keys WHERE id=$1", keyID).Scan(&repeatQuota, &repeatWindow))
	assert.Equal(t, "999999999999.99999999", repeatQuota)
	assert.Equal(t, window, repeatWindow, "later failure must not increment the earlier window")
	_, err = db.ExecContext(ctx, "UPDATE api_keys SET quota_used=$1::numeric WHERE id=$2", quota, keyID)
	require.NoError(t, err)
	require.NoError(t, gateway.RecordUsage(requestCtx, &failed), "retry after rolled-back dedup claim can settle")
	var recoveredLog string
	require.NoError(t, db.QueryRowContext(ctx, "SELECT actual_cost::text FROM usage_logs WHERE request_id=$1 AND api_key_id=$2", failedResult.RequestID, keyID).Scan(&recoveredLog))
	assert.True(t, decimal.RequireFromString(recoveredLog).Equal(debit), "a successful retry must promote its failed usage placeholder to the committed charge")
	// Exercise the real synchronous repository fallback after a simulated
	// queue drop, including promotion of a previously unsettled placeholder.
	syncWriter := usage.(interface {
		CreateBestEffortSync(context.Context, *service.UsageLog) error
	})
	syncInput := *input
	syncResult := *input.Result
	syncResult.RequestID = "migration-settlement-sync-recovery"
	syncInput.Result = &syncResult
	require.NoError(t, syncWriter.CreateBestEffortSync(ctx, &service.UsageLog{UserID: owner.ID, APIKeyID: keyID, AccountID: accountID, RequestID: syncResult.RequestID, Model: syncResult.Model, ActualCost: 0, CreatedAt: time.Now()}))
	dropped := &droppedSettlementUsageWriter{UsageLogRepository: usage, syncWriter: syncWriter}
	normalUsage := usage
	usage = dropped
	require.NoError(t, newGateway().RecordUsage(requestCtx, &syncInput))
	usage = normalUsage
	assert.Equal(t, 1, dropped.syncCalls)
	require.NoError(t, db.QueryRowContext(ctx, "SELECT actual_cost::text FROM usage_logs WHERE request_id=$1 AND api_key_id=$2", syncResult.RequestID, keyID).Scan(&recoveredLog))
	assert.True(t, decimal.RequireFromString(recoveredLog).Equal(debit), "queue failure must not switch to generic insert-only semantics")
	// Native zero override is a genuine free request, not the default group rate.
	require.NoError(t, rates.SyncUserGroupRates(ctx, owner.ID, map[int64]*float64{groupID: floatPointer(0)}))
	require.NoError(t, db.QueryRowContext(ctx, "SELECT balance::text FROM users WHERE id=$1", owner.ID).Scan(&balance))
	free := *input
	freeResult := *input.Result
	freeResult.RequestID = "migration-settlement-free"
	free.Result = &freeResult
	require.NoError(t, newGateway().RecordUsage(requestCtx, &free))
	require.NoError(t, db.QueryRowContext(ctx, "SELECT balance::text FROM users WHERE id=$1", owner.ID).Scan(&repeated))
	assert.Equal(t, balance, repeated)
	require.NoError(t, rates.SyncUserGroupRates(ctx, owner.ID, map[int64]*float64{groupID: floatPointer(1.25)}))
	image := *input
	imageResult := service.OpenAIForwardResult{RequestID: "migration-settlement-image", Model: "gpt-image-1", UpstreamModel: "gpt-image-1", ImageCount: 3, ImageSize: "4K", Usage: service.OpenAIUsage{InputTokens: 1000, OutputTokens: 2000}, Duration: time.Millisecond}
	image.Result = &imageResult
	require.NoError(t, newGateway().RecordUsage(requestCtx, &image))
	require.NoError(t, db.QueryRowContext(ctx, "SELECT balance::text FROM users WHERE id=$1", owner.ID).Scan(&repeated))
	assert.True(t, decimal.RequireFromString(balance).Sub(decimal.RequireFromString(repeated)).Equal(decimal.RequireFromString("0.375")), "actual generated count * reviewed fixed image price * one absolute group rate")
	// The native Anthropic path reports text input excluding separate cache
	// buckets. Both 5m/1h cache rates must survive conversion and actual debit.
	claudeGateway := service.NewGatewayService(nil, groups, usage, billingRepo, users, nil, rates, nil, cfg, nil, nil, billing, nil, &service.BillingCacheService{}, nil, nil, &service.DeferredService{}, nil, nil, nil, nil, nil, nil, channels, resolver, nil, nil, nil)
	beforeClaude := repeated
	claudeInput := &service.RecordUsageInput{Result: &service.ForwardResult{RequestID: "migration-settlement-anthropic-cache", Model: "migration-settlement-token", UpstreamModel: "migration-settlement-token", Usage: service.ClaudeUsage{InputTokens: 10, OutputTokens: 5, CacheCreationInputTokens: 10, CacheCreation5mTokens: 6, CacheCreation1hTokens: 4, CacheReadInputTokens: 20}, Duration: time.Millisecond}, APIKey: &key, User: owner, Account: &claudeAccount, APIKeyService: keyService}
	require.NoError(t, claudeGateway.RecordUsage(service.WithResolvedTargetPlatform(ctx, service.PlatformAnthropic), claudeInput))
	require.NoError(t, db.QueryRowContext(ctx, "SELECT balance::text FROM users WHERE id=$1", owner.ID).Scan(&repeated))
	claudeDebit := decimal.RequireFromString(beforeClaude).Sub(decimal.RequireFromString(repeated))
	assert.Equal(t, "0.00010438", claudeDebit.String())
	var cacheCreationCost, cacheReadCost string
	require.NoError(t, db.QueryRowContext(ctx, "SELECT actual_cost::text, cache_creation_cost::text, cache_read_cost::text FROM usage_logs WHERE request_id=$1 AND api_key_id=$2", claudeInput.Result.RequestID, keyID).Scan(&logged, &cacheCreationCost, &cacheReadCost))
	assert.True(t, decimal.RequireFromString(logged).Equal(claudeDebit))
	assert.Equal(t, "0.000019", decimal.RequireFromString(cacheCreationCost).String())
	assert.Equal(t, "0.000002", decimal.RequireFromString(cacheReadCost).String())
	var debt string
	require.NoError(t, db.QueryRowContext(ctx, "SELECT balance::text FROM users WHERE id=$1", f.disabledUserID).Scan(&debt))
	assert.Equal(t, "-0.00000200", debt, "unrelated migrated debt is not forgiven or charged")
}
