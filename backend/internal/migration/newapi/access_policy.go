package newapi

import (
	"encoding/json"
	"errors"
	"strings"

	"github.com/shopspring/decimal"
)

// The source eligibility and absolute-rate rules have one owner. Existing-user
// access and native public defaults must not derive different interpretations.
type sourceAccessPolicy struct {
	usable    map[string]string
	special   map[string]map[string]string
	overrides map[string]map[string]decimal.Decimal
	baseRates json.RawMessage
}

func readSourceAccessPolicy(b Bundle) (*sourceAccessPolicy, error) {
	o, err := sourceAccessOptions(b)
	if err != nil {
		return nil, err
	}
	p := &sourceAccessPolicy{}
	if err := json.Unmarshal([]byte(o["UserUsableGroups"]), &p.usable); err != nil || p.usable == nil {
		return nil, errors.New("explicit source UserUsableGroups is required")
	}
	if err := json.Unmarshal([]byte(o["group_ratio_setting.group_special_usable_group"]), &p.special); err != nil || p.special == nil {
		return nil, errors.New("explicit source special usable groups is required")
	}
	if err := json.Unmarshal([]byte(o["GroupGroupRatio"]), &p.overrides); err != nil || p.overrides == nil {
		return nil, errors.New("explicit source GroupGroupRatio is required")
	}
	if raw, exists := o["GroupRatio"]; exists {
		p.baseRates = json.RawMessage(raw)
	}
	return p, nil
}

func (p *sourceAccessPolicy) eligible(userGroup string) map[string]bool {
	out := map[string]bool{}
	for group := range p.usable {
		out[group] = true
	}
	for group := range p.special[userGroup] {
		switch {
		case strings.HasPrefix(group, "-:"):
			delete(out, strings.TrimPrefix(group, "-:"))
		case strings.HasPrefix(group, "+:"):
			out[strings.TrimPrefix(group, "+:")] = true
		default:
			out[group] = true
		}
	}
	// Source GetUserUsableGroups always restores the user's own group last.
	if userGroup != "" {
		out[userGroup] = true
	}
	return out
}

func (p *sourceAccessPolicy) baseRateValues() (map[string]json.RawMessage, error) {
	// Source init defaults, distinct from GetGroupRatio's missing-name fallback.
	rates := map[string]json.RawMessage{"default": []byte("1"), "vip": []byte("1"), "svip": []byte("1")}
	if len(p.baseRates) > 0 {
		rates = map[string]json.RawMessage{}
		if err := json.Unmarshal(p.baseRates, &rates); err != nil {
			return nil, errors.New("source GroupRatio is malformed")
		}
	}
	return rates, nil
}

func (p *sourceAccessPolicy) baseRate(group string) (decimal.Decimal, error) {
	rates, err := p.baseRateValues()
	if err != nil {
		return decimal.Zero, err
	}
	if raw, exists := rates[group]; exists {
		return decimal.NewFromString(string(raw))
	}
	return decimal.NewFromInt(1), nil // source GetGroupRatio fallback
}
