package newapi

import (
	"fmt"
	"sort"

	"github.com/Wei-Shaw/sub2api/internal/service"
	"github.com/shopspring/decimal"
)

type SettlementQuantum struct {
	QuotaPerCNY          string `json:"source_quota_per_cny"`
	TargetPerSourceQuota string `json:"target_amount_per_source_quota"`
	NativeQuantum        string `json:"native_settlement_quantum"`
	Equal                bool   `json:"same_settlement_quantum"`
}

type BillingCategoryAudit struct {
	Model                  string  `json:"model"`
	SourceMode             string  `json:"source_pricing_mode"`
	CatalogAvailable       bool    `json:"native_catalog_or_fallback_available"`
	ImageInput             float64 `json:"native_image_input_per_token"`
	ImageOutput            float64 `json:"native_image_output_per_token"`
	ImageCacheRead         float64 `json:"native_image_cache_read_per_token"`
	CategoryReviewRequired bool    `json:"category_price_review_required"`
}

type BillingAudit struct {
	USDPerCNY           string                 `json:"usd_per_cny"`
	NativeMonetaryScale int                    `json:"native_monetary_scale"`
	Quanta              []SettlementQuantum    `json:"settlement_quanta"`
	Categories          []BillingCategoryAudit `json:"models"`
	Findings            []Finding              `json:"requires_resolution"`
	Notes               []string               `json:"verification_scope"`
}

// AuditPriceBookBilling inspects the REAL native pricing resolver's catalog /
// fallback choices, not just matching JSON model names. It does not approve FX,
// silently change a tariff or claim that offline conversion proves settlement.
func AuditPriceBookBilling(book PricingBook, billing *service.BillingService) (*BillingAudit, error) {
	if billing == nil {
		return nil, fmt.Errorf("initialized native billing service is required")
	}
	plan, err := CompilePriceBook(book)
	if err != nil {
		return nil, err
	}
	fx, err := decimal.NewFromString(plan.USDPerCNY)
	if err != nil {
		return nil, err
	}
	audit := &BillingAudit{USDPerCNY: plan.USDPerCNY, NativeMonetaryScale: service.UsageBillingMonetaryScale, Quanta: []SettlementQuantum{}, Categories: []BillingCategoryAudit{}, Findings: append([]Finding{}, plan.Findings...), Notes: []string{
		"This is an offline billing-semantic audit, not a forwarding, admission, entitlement or cutover approval.",
		"Expression v1 / fixed-image source contracts use 500000 quota per CNY; ordinary contracts use their explicit quota_per_cny.",
		"Native image/audio endpoints and optional search/storage charges are separate paths; token-category inspection does not prove those APIs equivalent.",
		"Catalog/fallback choices are runtime inputs: repeat this audit against the final frozen catalog before cutover.",
	}}
	quanta := map[string]bool{}
	for _, contract := range book.Models {
		q := decimal.NewFromInt(500000)
		mode := "expression"
		if contract.Ratio != nil {
			mode = "ordinary-token"
			q = decimal.NewFromInt(contract.Ratio.QuotaPerCNY)
		}
		if contract.ImagePriceCNY != nil {
			mode = "fixed-image"
		}
		if q.IsPositive() {
			quanta[q.String()] = true
		}
		item := BillingCategoryAudit{Model: contract.Model, SourceMode: mode}
		native, lookupErr := billing.GetModelPricing(contract.Model)
		if lookupErr == nil && native != nil {
			item.CatalogAvailable = true
			item.ImageInput = native.ImageInputPricePerToken
			item.ImageOutput = native.ImageOutputPricePerToken
			item.ImageCacheRead = native.ImageCacheReadPricePerToken
			// Fixed image prices already use native RequestCount/PerRequestPrice;
			// catalog token-category prices are not read by that pricing mode.
			item.CategoryReviewRequired = mode != "fixed-image" && (item.ImageInput != 0 || item.ImageOutput != 0 || item.ImageCacheRead != 0)
		}
		if item.CategoryReviewRequired {
			audit.Findings = append(audit.Findings, Finding{Code: "NATIVE_CATEGORY_PRICE_REVIEW_REQUIRED", Detail: fmt.Sprintf("model %q token pricing can inherit native image input/output/cache prices; source text/cache conversion alone is insufficient", item.Model)})
		}
		audit.Categories = append(audit.Categories, item)
	}
	nativeQuantum := decimal.New(1, -service.UsageBillingMonetaryScale)
	for _, raw := range sortedKeys(quanta) {
		q, err := decimal.NewFromString(raw)
		if err != nil {
			return nil, err
		}
		quantum, remainder := fx.QuoRem(q, 40)
		same := remainder.IsZero() && quantum.Equal(nativeQuantum)
		audit.Quanta = append(audit.Quanta, SettlementQuantum{QuotaPerCNY: raw, TargetPerSourceQuota: quantum.String(), NativeQuantum: nativeQuantum.String(), Equal: same})
		if !same {
			audit.Findings = append(audit.Findings, Finding{Code: "SETTLEMENT_ROUNDING_DECISION_REQUIRED", Detail: fmt.Sprintf("source one-quota quantum at this FX is %s (division remainder %s), native ledger quantum is %s; equal per-token rates do not imply equal per-request debits", quantum, remainder, nativeQuantum)})
		}
	}
	sort.Slice(audit.Categories, func(i, j int) bool { return audit.Categories[i].Model < audit.Categories[j].Model })
	return audit, nil
}
