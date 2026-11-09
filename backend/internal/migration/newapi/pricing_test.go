package newapi

import (
	"context"
	"fmt"
	"testing"
	"time"

	"github.com/Wei-Shaw/sub2api/internal/service"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestConvertedContextTiersUseNativeBillingWithoutBoundaryDrift(t *testing.T) {
	for _, tc := range []struct {
		operator string
		context  int
		want     float64
	}{
		{"<", 9, 47.4e-6},
		{"<", 10, 98.8e-6},
		{"<=", 10, 49.4e-6},
		{"<=", 11, 102.8e-6},
	} {
		t.Run(fmt.Sprintf("%s/context=%d", tc.operator, tc.context), func(t *testing.T) {
			expression := `len ` + tc.operator + ` 10 ? tier("standard", p * 2 + c * 6 + cr * 0.2 + cc * 2.5 + cc1h * 4) : tier("long", p * 4 + c * 12 + cr * 0.4 + cc * 5 + cc1h * 8)`
			pricing, err := ConvertTextTokenPricing("claude-migration-check", expression, service.PlatformAnthropic)
			require.NoError(t, err)
			billing := service.NewBillingService(nil, nil)
			channels := service.NewChannelService(&nativePricingRepo{pricing: pricing}, nil, nil, nil, nil)
			resolver := service.NewModelPricingResolver(channels, billing)
			groupID := int64(1)
			cost, err := billing.CalculateCostUnified(service.CostInput{
				Ctx: context.Background(), Model: "claude-migration-check", RateMultiplier: 1,
				Resolver: resolver, PricingAt: time.Date(2026, 10, 25, 0, 0, 0, 0, time.UTC),
				GroupID: &groupID,
				Group:   &service.Group{ID: 1, Platform: service.PlatformAnthropic, LongContextPricingEnabled: true},
				Tokens:  service.UsageTokens{InputTokens: tc.context - 5, OutputTokens: 5, CacheReadTokens: 2, CacheCreationTokens: 3, CacheCreation5mTokens: 2, CacheCreation1hTokens: 1},
			})
			require.NoError(t, err)
			assert.InDelta(t, tc.want, cost.ActualCost, 1e-12)
		})
	}
}

func TestConvertedFixedPriceDoesNotInheritNativeCatalogOrFastSurcharges(t *testing.T) {
	pricing, err := ConvertTextTokenPricing("claude-opus-4.5", `tier("base", p * 2 + c * 6 + cr * 0.2)`, service.PlatformAnthropic)
	require.NoError(t, err)
	billing := service.NewBillingService(nil, nil)
	channels := service.NewChannelService(&nativePricingRepo{pricing: pricing}, nil, nil, nil, nil)
	resolver := service.NewModelPricingResolver(channels, billing)
	groupID := int64(1)
	cost, err := billing.CalculateCostUnified(service.CostInput{
		Ctx: context.Background(), Model: "claude-opus-4.5", RateMultiplier: 1, Resolver: resolver,
		ServiceTier: "priority", PricingAt: time.Date(2026, 10, 25, 0, 0, 0, 0, time.UTC),
		GroupID: &groupID,
		Group:   &service.Group{ID: 1, Platform: service.PlatformAnthropic, LongContextPricingEnabled: true},
		Tokens:  service.UsageTokens{InputTokens: 300000, OutputTokens: 100, CacheReadTokens: 1000, CacheCreationTokens: 300, CacheCreation5mTokens: 200, CacheCreation1hTokens: 100},
	})
	require.NoError(t, err)
	// In this source Claude contract only p/c/cr are referenced: creation is
	// not billed. Native catalog defaults must not invent a cache-write charge.
	assert.InDelta(t, 0.6008, cost.ActualCost, 1e-12)
}

func TestTokenPriceConversionRejectsRulesNeedingDifferentNativePrimitives(t *testing.T) {
	for _, expression := range []string{
		`tier("base", p * 2) * (header("x-tier") == "fast" ? 2 : 1)`,
		`tier("base", u("seconds") * 0.4)`,
		`tier("base", p * 2 + img * 4)`,
		`tier("base", p * 2 + ai * 4)`,
		`tier("base", p * -1)`,
		`tier("base", p * 2 + p * 3)`,
		`tier("base", p * 2) trailing-data`,
		`tier("base", p * 0.0000001)`,
	} {
		_, err := ConvertTextTokenPricing("model", expression, service.PlatformOpenAI)
		require.Error(t, err, expression)
	}
	_, err := ConvertTextTokenPricing("model", `tier("base", p * 0.0000001)`, service.PlatformOpenAI)
	require.ErrorContains(t, err, "positive source per-token price rounds to zero")
	for _, coefficient := range []string{"1.0000000000001", "1.23456789", "1.23456749"} {
		_, err := ConvertTextTokenPricing("model", `tier("base", p * `+coefficient+`)`, service.PlatformOpenAI)
		require.ErrorContains(t, err, "cannot be exactly stored", "a nonzero rounded price is still a changed tariff")
	}
	exact, err := ConvertTextTokenPricing("model", `tier("base", p * 1.000001)`, service.PlatformOpenAI)
	require.NoError(t, err)
	require.NotNil(t, exact.InputPrice)
	assert.Equal(t, 0.000001000001, *exact.InputPrice)
}

func TestOrdinaryRatioPricesUseNativeBillingAndApplyGroupRateOnce(t *testing.T) {
	factors := RatioTokenFactors{QuotaPerCNY: 500000, Model: "2.5", Completion: "5", CacheRead: "0.1", CacheWrite: "1.25", CacheWrite1h: "2"}
	pricing, err := ConvertRatioTextTokenPricing("claude-ratio-contract", service.PlatformAnthropic, factors)
	require.NoError(t, err)
	billing := service.NewBillingService(nil, nil)
	channels := service.NewChannelService(&nativePricingRepo{pricing: pricing}, nil, nil, nil, nil)
	resolver := service.NewModelPricingResolver(channels, billing)
	groupID := int64(1)
	cost, err := billing.CalculateCostUnified(service.CostInput{
		Ctx: context.Background(), Model: "claude-ratio-contract", RateMultiplier: 0.2, Resolver: resolver, GroupID: &groupID,
		Group:  &service.Group{ID: 1, Platform: service.PlatformAnthropic, LongContextPricingEnabled: true},
		Tokens: service.UsageTokens{InputTokens: 100, OutputTokens: 20, CacheReadTokens: 10, CacheCreationTokens: 6, CacheCreation5mTokens: 4, CacheCreation1hTokens: 2},
	})
	require.NoError(t, err)
	assert.InDelta(t, 0.00021, cost.ActualCost, 1e-14, "525 source quota / quota_per_cny * 0.2 user-group rate")
	factors.Model = "0"
	free, err := ConvertRatioTextTokenPricing("free-contract", service.PlatformOpenAI, factors)
	require.NoError(t, err)
	require.NotNil(t, free.InputPrice)
	require.NotNil(t, free.CacheWritePrice)
	assert.Zero(t, *free.InputPrice)
	assert.Zero(t, *free.OutputPrice)
	assert.Zero(t, *free.CacheWritePrice)
	factors.Model = "0.0000001"
	factors.Completion = "1"
	_, err = ConvertRatioTextTokenPricing("gemini-zero-price-contract", service.PlatformGemini, factors)
	require.ErrorContains(t, err, "positive source per-token price rounds to zero")
	factors.Completion = ""
	_, err = ConvertRatioTextTokenPricing("missing-factor", service.PlatformOpenAI, factors)
	require.ErrorContains(t, err, "explicit")
}

func TestFixedImagePriceUsesGeneratedCountAndDoesNotInheritTokenRates(t *testing.T) {
	pricing, err := ConvertFixedImagePricing("image-price-contract", service.PlatformOpenAI, "0.8")
	require.NoError(t, err)
	assert.Equal(t, service.BillingModeImage, pricing.BillingMode)
	billing := service.NewBillingService(nil, nil)
	resolver := service.NewModelPricingResolver(service.NewChannelService(&nativePricingRepo{pricing: pricing}, nil, nil, nil, nil), billing)
	id := int64(1)
	for _, count := range []int{1, 3} {
		cost, err := billing.CalculateCostUnified(service.CostInput{Ctx: context.Background(), Model: "image-price-contract", GroupID: &id, Resolver: resolver, RequestCount: count, SizeTier: "4K", RateMultiplier: 0.25, Tokens: service.UsageTokens{InputTokens: 100000, OutputTokens: 100000}})
		require.NoError(t, err)
		assert.InDelta(t, float64(count)*0.2, cost.ActualCost, 1e-12, "source fixed image price is per generated image, not per HTTP call or token")
	}
	_, err = ConvertFixedImagePricing("image", service.PlatformOpenAI, "0.00000000001")
	require.ErrorContains(t, err, "numeric(20,10)")
	free, err := ConvertFixedImagePricing("free-image", service.PlatformOpenAI, "0")
	require.NoError(t, err)
	require.NotNil(t, free.PerRequestPrice)
	assert.Zero(t, *free.PerRequestPrice)
}

func TestPriceBookReportsAllModelFindingsBeforeAnyImport(t *testing.T) {
	image := "0.8"
	book := PricingBook{Name: "book", ExpectedModels: 3, Models: []PricingContract{
		{Model: "image", Platforms: []string{service.PlatformOpenAI}, ImagePriceCNY: &image},
		{Model: "imprecise", Platforms: []string{service.PlatformGemini}, Ratio: &RatioTokenFactors{QuotaPerCNY: 500000, Model: "0.0000001", Completion: "8.333333333333", CacheRead: "0.1", CacheWrite: "1.25", CacheWrite1h: "2"}},
		{Model: "nonlinear", Platforms: []string{service.PlatformOpenAI}, Expression: `tier("x", p * 2) * header("x")`},
	}}
	plan, err := CompilePriceBook(book)
	require.NoError(t, err)
	assert.False(t, plan.Ready)
	assert.Len(t, plan.Pricing, 1)
	assert.Len(t, plan.Findings, 2)
	book.Models = book.Models[:1]
	book.ExcludedModels = map[string]string{"imprecise": "rounding decision pending", "nonlinear": "policy review pending"}
	plan, err = CompilePriceBook(book)
	require.NoError(t, err)
	assert.True(t, plan.Ready, "explicit excluded models may be kept only in an unbound preview")
	book.BaseGroupIDs = []int64{1}
	plan, err = CompilePriceBook(book)
	require.NoError(t, err)
	assert.False(t, plan.Ready, "partial previews must not be bound to runtime groups")
}

// Only repository I/O is substituted. Native cache loading, model/platform
// lookup, resolver, interval selection and billing all run.
type nativePricingRepo struct {
	service.ChannelRepository
	pricing service.ChannelModelPricing
}

func (r *nativePricingRepo) ListAll(context.Context) ([]service.Channel, error) {
	return []service.Channel{{ID: 1, Name: "migration pricing", Status: service.StatusActive, GroupIDs: []int64{1}, ModelPricing: []service.ChannelModelPricing{r.pricing}}}, nil
}

func (r *nativePricingRepo) GetGroupPlatforms(context.Context, []int64) (map[int64]string, error) {
	return map[int64]string{1: r.pricing.Platform}, nil
}
