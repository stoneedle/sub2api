//go:build integration

package newapi

import (
	"context"
	"testing"

	"entgo.io/ent/dialect"
	entsql "entgo.io/ent/dialect/sql"
	"github.com/Wei-Shaw/sub2api/ent"
	"github.com/Wei-Shaw/sub2api/internal/repository"
	"github.com/Wei-Shaw/sub2api/internal/service"
	"github.com/lib/pq"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestNativePriceBookBindingsReconciliationAndAtomicReplacement(t *testing.T) {
	ctx, db := nativeMigrationTarget(t)
	client := ent.NewClient(ent.Driver(entsql.OpenDB(dialect.Postgres, db)))
	groupRepo := repository.NewGroupRepository(client, db)
	channelRepo := repository.NewChannelRepository(db)
	var channelID int64
	groupIDs := []int64{}
	tables := []string{"channels", "channel_groups", "channel_model_pricing", "channel_pricing_intervals", "groups", "composite_model_routes", "scheduler_outbox"}
	before := map[string]int{}
	for _, table := range tables {
		var n int
		require.NoError(t, db.QueryRowContext(ctx, "SELECT count(*) FROM "+table).Scan(&n))
		before[table] = n
	}
	t.Cleanup(func() {
		cleanup := context.Background()
		if channelID > 0 {
			require.NoError(t, channelRepo.Delete(cleanup, channelID))
		}
		_, err := db.ExecContext(cleanup, "DELETE FROM scheduler_outbox WHERE group_id=ANY($1)", pq.Array(groupIDs))
		require.NoError(t, err)
		_, err = db.ExecContext(cleanup, "DELETE FROM groups WHERE id=ANY($1)", pq.Array(groupIDs))
		require.NoError(t, err)
		for _, table := range tables {
			var n int
			require.NoError(t, db.QueryRowContext(cleanup, "SELECT count(*) FROM "+table).Scan(&n))
			assert.Equal(t, before[table], n, "preserve preexisting %s", table)
		}
	})
	base := service.Group{Name: "New API / pricebook-contract", Platform: service.PlatformComposite, Status: service.StatusActive, SubscriptionType: service.SubscriptionTypeStandard, RateMultiplier: 1, IsExclusive: false, LongContextPricingEnabled: true, AllowImageGeneration: true, ModelAllowlist: service.GroupModelAllowlist{Enabled: true, Models: []string{"migration-token", "migration-image"}}}
	require.NoError(t, groupRepo.Create(ctx, &base))
	groupIDs = append(groupIDs, base.ID)
	anthropic := base
	anthropic.ID = 0
	anthropic.Name = "New API / pricebook-anthropic"
	anthropic.ModelAllowlist = service.GroupModelAllowlist{Enabled: true, Models: []string{"migration-token"}}
	require.NoError(t, groupRepo.Create(ctx, &anthropic))
	groupIDs = append(groupIDs, anthropic.ID)
	scope := anthropic
	scope.ID = 0
	scope.Name = "New API / key 9999001"
	scope.IsExclusive = true
	scope.ModelAllowlist = service.GroupModelAllowlist{Enabled: true, Models: []string{"migration-token"}}
	require.NoError(t, groupRepo.Create(ctx, &scope))
	groupIDs = append(groupIDs, scope.ID)
	image := "0.8"
	book := PricingBook{Name: "contract reviewed native price book", ExpectedModels: 2, BaseGroupIDs: []int64{base.ID, anthropic.ID}, ScopeBaseIDs: map[int64]int64{scope.ID: anthropic.ID}, Models: []PricingContract{
		{Model: "migration-token", Platforms: []string{service.PlatformOpenAI, service.PlatformAnthropic}, Expression: `tier("fixed", p * 2 + c * 6 + cr * 0.2 + cc * 2.5 + cc1h * 4)`},
		{Model: "migration-image", Platforms: []string{service.PlatformOpenAI}, ImagePriceCNY: &image},
	}}
	for _, target := range []struct {
		group           int64
		model, platform string
	}{{base.ID, "migration-token", service.PlatformOpenAI}, {base.ID, "migration-image", service.PlatformOpenAI}, {anthropic.ID, "migration-token", service.PlatformAnthropic}, {scope.ID, "migration-token", service.PlatformAnthropic}} {
		route := service.CompositeModelRoute{GroupID: target.group, PublicModel: target.model, MatchType: "exact", TargetPlatform: target.platform, Endpoint: "any", Enabled: true}
		require.NoError(t, repository.NewCompositeModelRouteRepository(client).Create(ctx, &route))
	}
	scope.IsExclusive = false
	require.NoError(t, groupRepo.Update(ctx, &scope))
	_, err := ImportPriceBook(ctx, db, book)
	require.ErrorContains(t, err, "incompatible native pricing", "price binding must not legitimize a public key scope")
	scope.IsExclusive = true
	require.NoError(t, groupRepo.Update(ctx, &scope))
	missingPlatform := book
	missingPlatform.Models = append([]PricingContract{}, book.Models...)
	missingPlatform.Models[0].Platforms = []string{service.PlatformOpenAI}
	_, err = ImportPriceBook(ctx, db, missingPlatform)
	require.ErrorContains(t, err, "through anthropic without an exact migrated price")
	omitted := book
	omitted.ScopeBaseIDs = nil
	_, err = ImportPriceBook(ctx, db, omitted)
	require.ErrorContains(t, err, "scope is missing")
	receipt, err := ImportPriceBook(ctx, db, book)
	require.NoError(t, err)
	channelID = receipt.ChannelID
	assert.True(t, receipt.Committed)
	assert.False(t, receipt.Activated)
	assert.ElementsMatch(t, groupIDs, receipt.GroupIDs)
	book.NativeChannelID = channelID
	verified, err := VerifyPriceBook(ctx, db, book)
	require.NoError(t, err)
	assert.Equal(t, receipt.SHA256, verified.SHA256)
	repeated, err := ImportPriceBook(ctx, db, book)
	require.NoError(t, err)
	assert.False(t, repeated.Committed)
	assert.False(t, repeated.Created)
	changed := book
	changed.Models = append([]PricingContract{}, book.Models...)
	higher := "0.9"
	changed.Models[1].ImagePriceCNY = &higher
	_, err = ImportPriceBook(ctx, db, changed)
	require.ErrorContains(t, err, "expected_current_pricing_sha256")
	_, err = VerifyPriceBook(ctx, db, book)
	require.NoError(t, err, "rejected change left the old book intact")
	changed.ExpectedCurrentSHA256 = receipt.SHA256
	updated, err := ImportPriceBook(ctx, db, changed)
	require.NoError(t, err)
	assert.True(t, updated.Committed)
	assert.NotEqual(t, receipt.SHA256, updated.SHA256)
	changed.ExpectedCurrentSHA256 = ""
	_, err = VerifyPriceBook(ctx, db, changed)
	require.NoError(t, err)
	// Exercise the native repository's real transaction after it has changed
	// metadata/bindings and deleted/reinserted valid prices. The later numeric
	// overflow must restore every earlier operation, not just the failing card.
	actual, err := channelRepo.GetByID(ctx, channelID)
	require.NoError(t, err)
	broken := *actual
	broken.Name = "must roll back"
	broken.GroupIDs = []int64{base.ID}
	overflow := 1e100
	broken.ModelPricing = append(append([]service.ChannelModelPricing{}, actual.ModelPricing...), service.ChannelModelPricing{Platform: service.PlatformOpenAI, Models: []string{"overflow-card"}, BillingMode: service.BillingModeToken, InputPrice: &overflow})
	err = channelRepo.Update(ctx, &broken)
	require.Error(t, err)
	var pgErr *pq.Error
	require.ErrorAs(t, err, &pgErr)
	assert.Equal(t, pq.ErrorCode("22003"), pgErr.Code)
	_, err = VerifyPriceBook(ctx, db, changed)
	require.NoError(t, err, "failed native replacement must restore prices, intervals, both bindings and name")
	// Only this synthetic fixture's channel is temporarily activated. This
	// traverses the real native cache/repository/resolver, not a mock price map.
	actual, err = channelRepo.GetByID(ctx, channelID)
	require.NoError(t, err)
	actual.Status = service.StatusActive
	require.NoError(t, channelRepo.Update(ctx, actual))
	_, err = ImportPriceBook(ctx, db, changed)
	require.ErrorContains(t, err, "disabled")
	billing := service.NewBillingService(nil, nil)
	channels := service.NewChannelService(channelRepo, nil, nil, nil, nil)
	resolver := service.NewModelPricingResolver(channels, billing)
	for _, target := range []struct {
		group    service.Group
		platform string
	}{{base, service.PlatformOpenAI}, {anthropic, service.PlatformAnthropic}, {scope, service.PlatformAnthropic}} {
		g := target.group
		requestCtx := service.WithResolvedTargetPlatform(ctx, target.platform)
		resolved := resolver.Resolve(requestCtx, service.PricingInput{Model: "migration-token", GroupID: &g.ID, Group: &g})
		assert.Equal(t, service.PricingSourceChannel, resolved.Source, "scopes must not fall back to the catalog")
		cost, err := billing.CalculateCostUnified(service.CostInput{Ctx: requestCtx, Model: "migration-token", GroupID: &g.ID, Group: &g, Resolver: resolver, RateMultiplier: 0.25, Tokens: service.UsageTokens{InputTokens: 100, OutputTokens: 20}})
		require.NoError(t, err)
		assert.InDelta(t, 0.00008, cost.ActualCost, 1e-12, "(100 input * 2 CNY/M + 20 output * 6 CNY/M) * 0.25")
	}
	cost, err := billing.CalculateCostUnified(service.CostInput{Ctx: ctx, Model: "migration-image", GroupID: &base.ID, Group: &base, Resolver: resolver, RequestCount: 3, SizeTier: "4K", RateMultiplier: 0.25})
	require.NoError(t, err)
	assert.InDelta(t, 0.675, cost.ActualCost, 1e-12, "updated 0.9 CNY * 3 generated images * 0.25 group rate")
	actual.Status = service.StatusDisabled
	require.NoError(t, channelRepo.Update(ctx, actual))
	_, err = VerifyPriceBook(ctx, db, changed)
	require.NoError(t, err)
}
