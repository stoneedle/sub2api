package newapi

import (
	"errors"
	"fmt"
	"math"
	"regexp"
	"strconv"
	"strings"

	"github.com/Wei-Shaw/sub2api/internal/service"
	"github.com/shopspring/decimal"
)

// These patterns recognize a deliberately small, closed language for OFFLINE
// conversion. Unsupported rules are not evaluated or replaced with a guess.
// The target runtime receives native prices, never an expression interpreter.
var (
	tierPattern       = regexp.MustCompile(`^tier\s*\(\s*"([^"\\]+)"\s*,\s*(.+)\s*\)$`)
	lengthTierPattern = regexp.MustCompile(`^len\s*(<=|<)\s*([0-9]+)\s*\?\s*(tier\s*\(.+\))\s*:\s*(tier\s*\(.+\))$`)
	linearTermPattern = regexp.MustCompile(`^(cc1h|cr|cc|p|c)\s*\*\s*([0-9]+(?:\.[0-9]*)?(?:[eE][+-]?[0-9]+)?)\s*`)
)

// RatioTokenFactors are explicit EFFECTIVE source factors, not an incomplete
// options map. Source completion overrides/defaults must be resolved by its
// existing pricing owner before export. Zero is valid; missing is not zero.
type RatioTokenFactors struct {
	QuotaPerCNY  int64  `json:"quota_per_cny"`
	Model        string `json:"model_ratio"`
	Completion   string `json:"completion_ratio"`
	CacheRead    string `json:"cache_read_ratio"`
	CacheWrite   string `json:"cache_write_ratio"`
	CacheWrite1h string `json:"cache_write_1h_ratio"`
}

// ConvertRatioTextTokenPricing lowers ordinary source text/cache billing into
// the SAME static native price compiler as expressions. Group/UserGroupRate
// remains outside this base card; applying it here would charge it twice.
func ConvertRatioTextTokenPricing(model, platform string, scale float64, factors RatioTokenFactors) (service.ChannelModelPricing, error) {
	unit, err := QuotaToDecimal(1, factors.QuotaPerCNY)
	if err != nil {
		return service.ChannelModelPricing{}, err
	}
	perQuota, err := decimal.NewFromString(unit)
	if err != nil {
		return service.ChannelModelPricing{}, err
	}
	raw := []string{factors.Model, factors.Completion, factors.CacheRead, factors.CacheWrite, factors.CacheWrite1h}
	values := make([]decimal.Decimal, len(raw))
	for i, text := range raw {
		d, err := decimal.NewFromString(text)
		if err != nil || d.IsNegative() {
			return service.ChannelModelPricing{}, errors.New("all five effective ratio factors must be explicit nonnegative decimal values")
		}
		values[i] = d
	}
	// A source token consumes model_ratio quota, hence its CNY price is
	// model_ratio / QuotaPerCNY. The existing compiler accepts per-million CNY.
	input := values[0].Mul(perQuota).Shift(6)
	expression := fmt.Sprintf(`tier("source_ratio", p * %s + c * %s + cr * %s + cc * %s + cc1h * %s)`, input.String(), input.Mul(values[1]).String(), input.Mul(values[2]).String(), input.Mul(values[3]).String(), input.Mul(values[4]).String())
	return ConvertTextTokenPricing(model, expression, platform, scale)
}

// ConvertFixedImagePricing preserves source ModelPrice billing per generated
// image. Native RequestCount carries the actual generated count; this is NOT
// token pricing and must never inherit a catalog token tariff.
func ConvertFixedImagePricing(model, platform, priceCNY string, scale float64) (service.ChannelModelPricing, error) {
	identity, err := ConvertTextTokenPricing(model, `tier("identity", p * 0 + c * 0)`, platform, scale)
	if err != nil {
		return service.ChannelModelPricing{}, err
	}
	source, err := decimal.NewFromString(priceCNY)
	if err != nil || source.IsNegative() {
		return service.ChannelModelPricing{}, errors.New("explicit nonnegative per-image CNY price is required")
	}
	price := source.Mul(decimal.NewFromFloat(scale))
	// channel_model_pricing.per_request_price is numeric(20,10), unlike token
	// prices and interval per_request_price (20,12). No implicit rounding.
	if !price.Equal(price.Round(10)) || !price.LessThan(decimal.New(1, 10)) {
		return service.ChannelModelPricing{}, errors.New("per-image price cannot be exactly stored in native numeric(20,10)")
	}
	value, _ := price.Float64()
	if !decimal.NewFromFloat(value).Equal(price) {
		return service.ChannelModelPricing{}, errors.New("per-image price cannot survive native application float serialization")
	}
	return service.ChannelModelPricing{Platform: identity.Platform, Models: identity.Models, BillingMode: service.BillingModeImage, PerRequestPrice: floatPointer(value), FastMultiplier: floatPointer(1), FlexMultiplier: floatPointer(1)}, nil
}

type staticTier struct {
	name   string
	prices map[string]float64
}

// ConvertTextTokenPricing compiles supported text/cache expressions into native
// ChannelModelPricing. Media-token and request-dependent rules require separate
// native mappings and are rejected, not lowered as text pricing. Coefficients
// are CNY per million tokens; native fields are target credits PER TOKEN.
// targetCreditsPerCNY is explicit: this function does not choose an FX policy.
func ConvertTextTokenPricing(model, expression, platform string, targetCreditsPerCNY float64) (service.ChannelModelPricing, error) {
	var out service.ChannelModelPricing
	if strings.TrimSpace(model) == "" || targetCreditsPerCNY <= 0 || math.IsNaN(targetCreditsPerCNY) || math.IsInf(targetCreditsPerCNY, 0) {
		return out, errors.New("model and a finite positive target-credits-per-CNY factor are required")
	}
	switch platform {
	case service.PlatformOpenAI, service.PlatformAnthropic, service.PlatformGemini, service.PlatformGrok, service.PlatformKimi, service.PlatformDeepseek, service.PlatformZhipu, service.PlatformMiniMax:
	default:
		return out, errors.New("an explicit concrete native platform is required")
	}
	expression = strings.TrimSpace(expression)
	if strings.HasPrefix(expression, "v1:") {
		expression = strings.TrimSpace(strings.TrimPrefix(expression, "v1:"))
	}
	var tiers []staticTier
	var boundary *int
	if match := lengthTierPattern.FindStringSubmatch(expression); match != nil {
		n, err := strconv.ParseInt(match[2], 10, 32)
		if err != nil || n <= 0 {
			return out, errors.New("context boundary must be a positive int32")
		}
		end := int(n)
		if match[1] == "<" {
			end-- // Native intervals are (min, max], unlike a source len < N.
		}
		boundary = &end
		for _, body := range match[3:5] {
			tier, err := parseStaticTier(body, targetCreditsPerCNY)
			if err != nil {
				return out, err
			}
			tiers = append(tiers, tier)
		}
	} else {
		tier, err := parseStaticTier(expression, targetCreditsPerCNY)
		if err != nil {
			return out, err
		}
		tiers = []staticTier{tier}
	}
	out = service.ChannelModelPricing{
		Platform: platform, Models: []string{model}, BillingMode: service.BillingModeToken,
		FastMultiplier: floatPointer(1), FlexMultiplier: floatPointer(1),
	}
	// Explicit category prices prevent native catalog fallbacks from changing
	// a converted text/cache contract. Claude input is text-only; other source
	// formats include unpriced cache categories in p. Media pricing is separate.
	applyStaticBase(&out, tiers[0], platform)
	for i, tier := range tiers {
		iv := service.PricingInterval{TierLabel: tier.name, SortOrder: i}
		if i == 0 {
			iv.MaxTokens = boundary
		} else {
			iv.MinTokens = *boundary
		}
		applyStaticInterval(&iv, tier, platform)
		out.Intervals = append(out.Intervals, iv)
	}
	// Even a single fixed tier is represented as a native interval. This keeps
	// native automatic long-context surcharges out of an explicit fixed contract.
	// Context=0 uses the same explicit base fields, since (0,max] excludes zero.
	return out, nil
}

func parseStaticTier(expression string, scale float64) (staticTier, error) {
	match := tierPattern.FindStringSubmatch(strings.TrimSpace(expression))
	if match == nil {
		return staticTier{}, errors.New("rule is not a supported static token tier; supply an explicit native pricing mapping")
	}
	tier := staticTier{name: match[1], prices: map[string]float64{}}
	rest := strings.TrimSpace(match[2])
	for {
		term := linearTermPattern.FindStringSubmatch(rest)
		if term == nil {
			return staticTier{}, errors.New("tier contains a non-linear, request-dependent or unsupported token term")
		}
		if _, exists := tier.prices[term[1]]; exists {
			return staticTier{}, errors.New("duplicate token term requires an explicit native pricing mapping")
		}
		coefficient, err := decimal.NewFromString(term[2])
		if err != nil {
			return staticTier{}, errors.New("invalid token price")
		}
		price := coefficient.Mul(decimal.NewFromFloat(scale)).Shift(-6)
		if !price.Round(12).Equal(price) || price.GreaterThanOrEqual(decimal.NewFromInt(100000000)) {
			return staticTier{}, errors.New("per-token price cannot be exactly stored in native numeric(20,12); an explicit pricing/rounding decision is required")
		}
		value, _ := price.Float64()
		if !decimal.NewFromFloat(value).Equal(price) {
			return staticTier{}, errors.New("per-token price cannot survive native application float serialization")
		}
		tier.prices[term[1]] = value
		rest = strings.TrimSpace(rest[len(term[0]):])
		if rest == "" {
			break
		}
		if !strings.HasPrefix(rest, "+") {
			return staticTier{}, fmt.Errorf("tier %q is not a sum of static token prices", tier.name)
		}
		rest = strings.TrimSpace(rest[1:])
	}
	return tier, nil
}

func floatPointer(v float64) *float64 { return &v }

func staticCategoryPrice(tier staticTier, category, platform string) *float64 {
	if value, ok := tier.prices[category]; ok {
		return floatPointer(value)
	}
	if category == "p" || category == "c" || platform == service.PlatformAnthropic && (category == "cr" || category == "cc" || category == "cc1h") {
		return floatPointer(0)
	}
	base := "p"
	if category == "cc1h" {
		if value, ok := tier.prices["cc"]; ok {
			return floatPointer(value)
		}
	}
	return floatPointer(tier.prices[base])
}

func applyStaticBase(out *service.ChannelModelPricing, tier staticTier, platform string) {
	out.InputPrice = staticCategoryPrice(tier, "p", platform)
	out.OutputPrice = staticCategoryPrice(tier, "c", platform)
	out.CacheReadPrice = staticCategoryPrice(tier, "cr", platform)
	out.CacheWritePrice = staticCategoryPrice(tier, "cc", platform)
	out.CacheWrite1hPrice = staticCategoryPrice(tier, "cc1h", platform)
}

func applyStaticInterval(out *service.PricingInterval, tier staticTier, platform string) {
	out.InputPrice = staticCategoryPrice(tier, "p", platform)
	out.OutputPrice = staticCategoryPrice(tier, "c", platform)
	out.CacheReadPrice = staticCategoryPrice(tier, "cr", platform)
	out.CacheWritePrice = staticCategoryPrice(tier, "cc", platform)
	out.CacheWrite1hPrice = staticCategoryPrice(tier, "cc1h", platform)
}
