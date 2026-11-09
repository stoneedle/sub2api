//go:build unit

package service

import (
	"context"
	"testing"

	"github.com/stretchr/testify/require"
)

func TestInflightEstimateDistinguishesExplicitFreePriceFromMissingPrice(t *testing.T) {
	for _, mode := range []BillingMode{BillingModeToken, BillingModePerRequest} {
		t.Run(string(mode), func(t *testing.T) {
			zero := 0.0
			groupID := int64(81)
			group := &Group{ID: groupID, Platform: PlatformOpenAI, RateMultiplier: 1, ModelPricing: []ChannelModelPricing{{
				Models: []string{"explicit-free-price"}, BillingMode: mode,
				InputPrice: &zero, OutputPrice: &zero, CacheWritePrice: &zero, CacheReadPrice: &zero, PerRequestPrice: &zero,
			}}}
			gateway := newInflightEstimateGateway(t, nil)
			key := &APIKey{User: &User{ID: 1}, GroupID: &groupID, Group: group}
			cost, priced := gateway.EstimateInflightReservation(context.Background(), key, InflightEstimateRequest{Model: "explicit-free-price", BodyBytes: 400, MaxTokens: 100})
			require.True(t, priced, "zero is a valid configured tariff, not a lookup failure")
			require.Zero(t, cost)
			_, priced = gateway.EstimateInflightReservation(context.Background(), key, InflightEstimateRequest{Model: "missing-tariff"})
			require.False(t, priced, "a missing tariff must not be treated as the configured free tariff")
		})
	}
}

func TestEmptyOrInapplicableTariffIsNotExplicitlyFree(t *testing.T) {
	zero, one := 0.0, 1.0
	for _, tc := range []struct {
		name  string
		entry ChannelModelPricing
	}{
		{"empty token card", ChannelModelPricing{BillingMode: BillingModeToken}},
		{"partial input card", ChannelModelPricing{BillingMode: BillingModeToken, InputPrice: &one}},
		{"undeclared cache prices", ChannelModelPricing{BillingMode: BillingModeToken, InputPrice: &one, OutputPrice: &one}},
		{"empty per-request card", ChannelModelPricing{BillingMode: BillingModePerRequest}},
		{"per-request tier outside configured range", ChannelModelPricing{BillingMode: BillingModePerRequest, Intervals: []PricingInterval{{MinTokens: 10000, PerRequestPrice: &one}}}},
		{"per-request tier without request price", ChannelModelPricing{BillingMode: BillingModePerRequest, Intervals: []PricingInterval{{InputPrice: &zero}}}},
		{"multiplier without base price", ChannelModelPricing{BillingMode: BillingModeToken, Intervals: []PricingInterval{{InputMultiplier: &one}}}},
		{"token tier outside configured range", ChannelModelPricing{BillingMode: BillingModeToken, Intervals: []PricingInterval{{MinTokens: 10000, InputPrice: &zero}}}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			tc.entry.Models = []string{"missing-applicable-tariff"}
			group := &Group{ID: 82, Platform: PlatformOpenAI, RateMultiplier: 1, LongContextPricingEnabled: true, ModelPricing: []ChannelModelPricing{tc.entry}}
			key := &APIKey{User: &User{ID: 1}, GroupID: &group.ID, Group: group}
			gateway := newInflightEstimateGateway(t, nil)
			_, priced := gateway.EstimateInflightReservation(context.Background(), key, InflightEstimateRequest{Model: tc.entry.Models[0], BodyBytes: 40, MaxTokens: 10})
			require.False(t, priced)
			_, err := gateway.billingService.CalculateCostUnified(CostInput{Ctx: context.Background(), Model: tc.entry.Models[0], Group: group, GroupID: &group.ID, Tokens: UsageTokens{InputTokens: 10, OutputTokens: 10}, RateMultiplier: 1, Resolver: gateway.resolver})
			require.Error(t, err, "an absent applicable tariff must not produce a successful zero-cost settlement")
		})
	}
}

func TestFreeGroupStillRequiresAnIdentifiableTariff(t *testing.T) {
	gateway := newInflightEstimateGateway(t, nil)
	group := &Group{ID: 85, Platform: PlatformOpenAI, RateMultiplier: 0}
	key := &APIKey{User: &User{ID: 1}, GroupID: &group.ID, Group: group}
	_, priced := gateway.EstimateInflightReservation(context.Background(), key, InflightEstimateRequest{Model: "unknown-free-group-model", BodyBytes: 100})
	require.False(t, priced, "a zero group multiplier cannot invent the missing model tariff")
}

func TestInvalidConfiguredTariffCannotUseAccountModelFallback(t *testing.T) {
	one := 1.0
	group := &Group{ID: 84, Platform: PlatformOpenAI, RateMultiplier: 1, ModelPricing: []ChannelModelPricing{{
		Models: []string{"partial-priced-alias"}, BillingMode: BillingModeToken, InputPrice: &one,
	}}}
	key := &APIKey{User: &User{ID: 1}, GroupID: &group.ID, Group: group}
	gateway := newInflightEstimateGateway(t, nil)
	deps := inflightEstimateDeps{
		billing: gateway.billingService, resolver: gateway.resolver,
		accountMappedModels: func(context.Context, *APIKey, string) []string { return []string{"claude-sonnet-4-5"} },
	}
	_, priced := deps.estimate(context.Background(), key, InflightEstimateRequest{Model: "partial-priced-alias", BodyBytes: 100, MaxTokens: 100})
	require.False(t, priced, "an incomplete explicit tariff cannot borrow an unrelated catalog tariff")
}

func TestExplicitZeroRequestTierDoesNotFallBackToPaidDefault(t *testing.T) {
	zero, one := 0.0, 1.0
	gateway := newInflightEstimateGateway(t, nil)
	group := &Group{ID: 83, Platform: PlatformOpenAI, RateMultiplier: 1, ModelPricing: []ChannelModelPricing{{Models: []string{"free-image-tier"}, BillingMode: BillingModeImage, PerRequestPrice: &one, Intervals: []PricingInterval{{TierLabel: "1K", PerRequestPrice: &zero}}}}}
	cost, err := gateway.billingService.CalculateCostUnified(CostInput{Ctx: context.Background(), Model: "free-image-tier", Group: group, GroupID: &group.ID, SizeTier: "1K", RateMultiplier: 1, Resolver: gateway.resolver})
	require.NoError(t, err)
	require.Zero(t, cost.ActualCost, "an explicit zero tier must not be replaced by a paid default")
}
