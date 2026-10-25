package newapi

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"math"
	"strings"
	"time"

	"github.com/Wei-Shaw/sub2api/internal/service"
	"github.com/shopspring/decimal"
)

// PricingBook is a reviewed offline price mapping. A single FX applies to the
// entire book. Target IDs and the previous digest come from native receipts.
// An explicit exclusion is visible preparation debt, never fallback pricing.
type PricingBook struct {
	Name                  string            `json:"name"`
	USDPerCNY             string            `json:"usd_per_cny"`
	ExpectedModels        int               `json:"expected_source_models"`
	Models                []PricingContract `json:"models"`
	ExcludedModels        map[string]string `json:"excluded_models"`
	NativeChannelID       int64             `json:"native_channel_id"`
	ExpectedCurrentSHA256 string            `json:"expected_current_pricing_sha256"`
	BaseGroupIDs          []int64           `json:"base_group_ids"`
	ScopeBaseIDs          map[int64]int64   `json:"scope_group_to_base_group_ids"`
}

type PricingContract struct {
	Model         string             `json:"model"`
	Platforms     []string           `json:"platforms"`
	Expression    string             `json:"expression,omitempty"`
	Ratio         *RatioTokenFactors `json:"ratio,omitempty"`
	ImagePriceCNY *string            `json:"image_price_cny,omitempty"`
}

type PriceBookPlan struct {
	USDPerCNY      string                        `json:"usd_per_cny"`
	Pricing        []service.ChannelModelPricing `json:"pricing"`
	ExcludedModels map[string]string             `json:"excluded_models"`
	Findings       []Finding                     `json:"requires_resolution"`
	Ready          bool                          `json:"ready_for_offline_price_import"`
}

func CompilePriceBook(b PricingBook) (*PriceBookPlan, error) {
	if strings.TrimSpace(b.Name) == "" || len(b.Name) > 100 {
		return nil, errors.New("explicit native price book name is required (at most 100 bytes)")
	}
	fx, err := decimal.NewFromString(b.USDPerCNY)
	if err != nil || !fx.IsPositive() {
		return nil, errors.New("explicit positive usd_per_cny is required for the entire price book")
	}
	scale, _ := fx.Float64()
	if math.IsInf(scale, 0) || math.IsNaN(scale) || !decimal.NewFromFloat(scale).Equal(fx) {
		return nil, errors.New("FX does not survive native application float representation")
	}
	if b.ExpectedModels <= 0 || len(b.Models)+len(b.ExcludedModels) != b.ExpectedModels {
		return nil, errors.New("every expected source model requires one contract or an explicit exclusion")
	}
	p := &PriceBookPlan{USDPerCNY: fx.String(), Pricing: []service.ChannelModelPricing{}, ExcludedModels: b.ExcludedModels}
	seen := map[string]bool{}
	for _, m := range b.Models {
		key := strings.ToLower(strings.TrimSpace(m.Model))
		if key == "" || seen[key] {
			return nil, errors.New("empty or duplicate model in price book")
		}
		seen[key] = true
		modes := 0
		if m.Expression != "" {
			modes++
		}
		if m.Ratio != nil {
			modes++
		}
		if m.ImagePriceCNY != nil {
			modes++
		}
		if modes != 1 {
			return nil, fmt.Errorf("model %q requires exactly one expression, ratio or fixed image price", m.Model)
		}
		if len(m.Platforms) == 0 {
			p.Findings = append(p.Findings, Finding{Code: "MODEL_PLATFORM_MAPPING_REQUIRED", Detail: fmt.Sprintf("model %q has no concrete route platforms", m.Model)})
			continue
		}
		platforms := map[string]bool{}
		for _, platform := range m.Platforms {
			if platforms[platform] {
				return nil, errors.New("duplicate concrete platform in one model contract")
			}
			platforms[platform] = true
			var price service.ChannelModelPricing
			switch {
			case m.Ratio != nil:
				price, err = ConvertRatioTextTokenPricing(m.Model, platform, scale, *m.Ratio)
			case m.ImagePriceCNY != nil:
				price, err = ConvertFixedImagePricing(m.Model, platform, *m.ImagePriceCNY, scale)
			default:
				price, err = ConvertTextTokenPricing(m.Model, m.Expression, platform, scale)
			}
			if err != nil {
				p.Findings = append(p.Findings, Finding{Code: "MODEL_PRICE_MAPPING_REQUIRED", Detail: fmt.Sprintf("model %q platform %q: %s", m.Model, platform, err)})
				continue
			}
			p.Pricing = append(p.Pricing, price)
		}
	}
	for model, reason := range b.ExcludedModels {
		key := strings.ToLower(strings.TrimSpace(model))
		if key == "" || seen[key] || strings.TrimSpace(reason) == "" {
			return nil, errors.New("excluded models require unique names and explicit reasons")
		}
		seen[key] = true
	}
	if len(b.ExcludedModels) > 0 && len(b.BaseGroupIDs) > 0 {
		p.Findings = append(p.Findings, Finding{Code: "INCOMPLETE_PRICE_BOOK", Detail: "excluded models are permitted only in an unbound offline preview"})
	}
	if len(p.Pricing) == 0 {
		p.Findings = append(p.Findings, Finding{Code: "EMPTY_PRICE_BOOK", Detail: "no exact native prices were compiled"})
	}
	p.Ready = len(p.Findings) == 0
	return p, nil
}

// CanonicalPricing is shared by preview updates, receipts and independent
// verification. Persistence IDs and timestamps are not part of a tariff.
func CanonicalPricing(entries []service.ChannelModelPricing) ([]byte, error) {
	out := make([]service.ChannelModelPricing, 0, len(entries))
	for _, entry := range entries {
		entry.ID, entry.ChannelID = 0, 0
		entry.CreatedAt, entry.UpdatedAt = time.Time{}, time.Time{}
		entry.Intervals = append([]service.PricingInterval(nil), entry.Intervals...)
		for i := range entry.Intervals {
			entry.Intervals[i].ID, entry.Intervals[i].PricingID = 0, 0
			entry.Intervals[i].CreatedAt, entry.Intervals[i].UpdatedAt = time.Time{}, time.Time{}
		}
		out = append(out, entry)
	}
	return json.Marshal(out)
}
func PricingSHA256(entries []service.ChannelModelPricing) (string, error) {
	raw, err := CanonicalPricing(entries)
	if err != nil {
		return "", err
	}
	sum := sha256.Sum256(raw)
	return hex.EncodeToString(sum[:]), nil
}
