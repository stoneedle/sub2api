//go:build integration

package newapi

import (
	"encoding/json"
	"os"
	"path/filepath"
	"testing"

	"github.com/Wei-Shaw/sub2api/internal/config"
	"github.com/Wei-Shaw/sub2api/internal/service"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// Uses the native PricingService loader/resolver against an explicit immutable
// repository-local catalog fixture. No remote client or database is needed.
func TestBillingAuditDetectsInheritedCategoriesAndDifferentSettlementQuantum(t *testing.T) {
	root := os.Getenv("NEWAPI_MIGRATION_FILE_TEST_ROOT")
	if root == "" {
		t.Skip("provide a repository-local private fixture directory")
	}
	dir, err := os.MkdirTemp(root, "billing-category-contract-")
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, os.RemoveAll(dir)) })
	catalog := map[string]any{}
	for _, model := range []string{"migration-category-token", "migration-category-image"} {
		catalog[model] = map[string]any{"input_cost_per_token": 0.000001, "output_cost_per_token": 0.000002, "input_cost_per_image_token": 0.000009, "output_cost_per_image_token": 0.00003, "cache_read_input_image_token_cost": 0.000004}
	}
	raw, err := json.Marshal(catalog)
	require.NoError(t, err)
	require.NoError(t, os.WriteFile(filepath.Join(dir, "model_pricing.json"), raw, 0600))
	cfg := &config.Config{Pricing: config.PricingConfig{DataDir: dir, UpdateIntervalHours: 24}}
	prices := service.NewPricingService(cfg, nil)
	require.NoError(t, prices.Initialize())
	t.Cleanup(prices.Stop)
	billing := service.NewBillingService(cfg, prices)
	imagePrice := "0.2"
	book := PricingBook{Name: "native category audit fixture", ExpectedModels: 2, Models: []PricingContract{{Model: "migration-category-token", Platforms: []string{service.PlatformOpenAI}, Expression: `tier("base", p * 2 + c * 8)`}, {Model: "migration-category-image", Platforms: []string{service.PlatformOpenAI}, ImagePriceCNY: &imagePrice}}}
	audit, err := AuditPriceBookBilling(book, billing)
	require.NoError(t, err)
	require.Len(t, audit.Categories, 2)
	assert.False(t, audit.Categories[0].CategoryReviewRequired, "fixed image price does not read inherited token-category rates")
	assert.True(t, audit.Categories[1].CategoryReviewRequired, "text/cache conversion does not erase native category prices")
	require.Len(t, audit.Quanta, 1)
	assert.Equal(t, "0.000002", audit.Quanta[0].TargetPerSourceQuota)
	assert.Equal(t, "0.00000001", audit.Quanta[0].NativeQuantum)
	assert.False(t, audit.Quanta[0].Equal)
	codes := []string{}
	for _, finding := range audit.Findings {
		codes = append(codes, finding.Code)
	}
	assert.ElementsMatch(t, []string{"NATIVE_CATEGORY_PRICE_REVIEW_REQUIRED", "SETTLEMENT_ROUNDING_DECISION_REQUIRED"}, codes)
	// A direct quota_per_cny denomination equal to the ledger quantum is a
	// mathematical fixture, not a new conversion capability.
	book.Models[0].Expression = ""
	book.Models[0].Ratio = &RatioTokenFactors{QuotaPerCNY: 100000000, Model: "2", Completion: "8", CacheRead: "1", CacheWrite: "1", CacheWrite1h: "1"}
	audit, err = AuditPriceBookBilling(book, billing)
	require.NoError(t, err)
	assert.True(t, audit.Quanta[0].Equal)
	after, err := os.ReadFile(filepath.Join(dir, "model_pricing.json"))
	require.NoError(t, err)
	assert.Equal(t, raw, after, "audit must not replace the native catalog")
}
