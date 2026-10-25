package newapi

import (
	"errors"
	"fmt"
	"sort"
	"strconv"
	"time"

	"github.com/Wei-Shaw/sub2api/internal/service"
	"github.com/shopspring/decimal"
)

type GiftMapping struct {
	BundleSHA256 string `json:"bundle_sha256"`
	USDPerCNY    string `json:"usd_per_cny"`
}
type PlannedGift struct {
	SourceID      int64      `json:"source_redemption_id"`
	CreatorID     int64      `json:"source_creator_user_id"`
	SourceQuota   string     `json:"source_quota"`
	SourceGiftCNY string     `json:"source_gift_cny"`
	Amount        string     `json:"native_gift_value"`
	Status        string     `json:"native_status"`
	CreatedAt     time.Time  `json:"created_at"`
	ExpiresAt     *time.Time `json:"expires_at,omitempty"`
	// Bearer codes must never be serialized into plans, receipts or findings.
	Native service.RedeemCode `json:"-"`
}
type GiftPlan struct {
	BundleSHA256    string           `json:"bundle_sha256"`
	USDPerCNY       string           `json:"usd_per_cny"`
	Gifts           []PlannedGift    `json:"gifts"`
	Archived        map[int64]string `json:"archived_source_redemptions"`
	AvailableAmount string           `json:"native_available_gift_total"`
	Findings        []Finding        `json:"requires_resolution"`
	Ready           bool             `json:"ready_for_native_gift_import"`
}

func GiftMappingTemplate(b Bundle) (GiftMapping, error) {
	if err := b.Validate(); err != nil {
		return GiftMapping{}, err
	}
	hash, err := b.Fingerprint()
	return GiftMapping{BundleSHA256: hash}, err
}
func PlanGifts(b Bundle, m GiftMapping) (*GiftPlan, error) {
	if err := b.Validate(); err != nil {
		return nil, err
	}
	hash, err := b.Fingerprint()
	if err != nil {
		return nil, err
	}
	if hash != m.BundleSHA256 {
		return nil, errors.New("gift mapping must name the exact source bundle fingerprint")
	}
	observed, err := time.Parse(time.RFC3339Nano, b.Inventory.ObservedAt)
	if err != nil {
		return nil, errors.New("valid source snapshot time is required for gift expiry")
	}
	wallet, err := PlanWallet(b.Inventory)
	if err != nil {
		return nil, err
	}
	per, err := strconv.ParseInt(wallet.QuotaPerCredit, 10, 64)
	if err != nil {
		return nil, err
	}
	p := &GiftPlan{BundleSHA256: hash, USDPerCNY: m.USDPerCNY, Gifts: []PlannedGift{}, Archived: map[int64]string{}, Findings: []Finding{}}
	factor, err := decimal.NewFromString(m.USDPerCNY)
	validFX := err == nil && factor.IsPositive() && factor.Exponent() >= -8 && factor.Exponent() <= 8
	if !validFX {
		p.Findings = append(p.Findings, Finding{Code: "EXPLICIT_FX_REQUIRED", Detail: "gift currency conversion requires reviewed usd_per_cny; no default or rounding"})
	} else if _, err := targetAmount(1, per, factor); err != nil {
		return nil, err
	}
	// Classification is shared with the outstanding-rights owner, not recreated
	// by an importer with different expiry/used/deleted semantics.
	obligations := &ObligationPlan{ObservedAt: observed, HistoricalCounts: map[string]int{}}
	if err := planRedemptionObligations(b, obligations, per); err != nil {
		return nil, err
	}
	for _, f := range obligations.Findings {
		if f.Code != "UNREDEEMED_GIFT_MAPPING_REQUIRED" && f.Code != "DISABLED_REDEMPTION_DISPOSITION_REQUIRED" {
			p.Findings = append(p.Findings, f)
		}
	}
	rows, err := decodeRows[sourceRedemption](b, "redemptions")
	if err != nil {
		return nil, err
	}
	source := map[int64]sourceRedemption{}
	for _, r := range rows {
		source[r.ID] = r
	}
	total := decimal.Zero
	for _, r := range obligations.Redemptions {
		if r.Deleted || r.Status == 3 || (r.Status == 1 && r.ExpiresAt != 0 && r.ExpiresAt < observed.Unix()) {
			p.Archived[r.SourceID] = r.Action
			continue
		}
		if r.Status != 1 && r.Status != 2 {
			continue
		}
		if !validFX {
			continue
		}
		raw := source[r.SourceID]
		amount, err := targetAmount(raw.Quota, per, factor)
		if err != nil || !amount.IsPositive() {
			p.Findings = append(p.Findings, Finding{Code: "GIFT_VALUE_CONVERSION_REQUIRED", Detail: fmt.Sprintf("gift row %d needs a positive exact native ledger amount", r.SourceID)})
			continue
		}
		// Bound to the ISO dates supported by native JSON/UI, without inventing a
		// missing source time. Creation belongs to the source, not the import clock.
		if raw.CreatedAt <= 0 || raw.CreatedAt > 253402300799 {
			p.Findings = append(p.Findings, Finding{Code: "GIFT_SOURCE_TIME_REQUIRED", Detail: fmt.Sprintf("gift row %d has an invalid source creation time", r.SourceID)})
			continue
		}
		var expires *time.Time
		if raw.ExpiresAt != 0 {
			if raw.ExpiresAt < -62135596800 || raw.ExpiresAt >= 253402300799 {
				p.Findings = append(p.Findings, Finding{Code: "GIFT_SOURCE_TIME_REQUIRED", Detail: fmt.Sprintf("gift row %d expiry is not representable", r.SourceID)})
				continue
			}
			// Source expires only when expiry < Unix(now); equality stays usable for
			// the entire expiry second. Native expires at the exclusive instant.
			t := time.Unix(raw.ExpiresAt+1, 0).UTC()
			expires = &t
		}
		status := service.StatusUnused
		if raw.Status == 2 {
			status = service.StatusDisabled
		}
		value, _ := amount.Float64()
		native := service.RedeemCode{Code: raw.Key, Type: service.RedeemTypeBalanceGift, Value: value, Status: status, CreatedAt: time.Unix(raw.CreatedAt, 0).UTC(), ExpiresAt: expires, Notes: fmt.Sprintf("newapi gift source=%s row=%d issuer=%d fx=%s", hash, r.SourceID, r.CreatorID, factor.String())}
		p.Gifts = append(p.Gifts, PlannedGift{SourceID: r.SourceID, CreatorID: r.CreatorID, SourceQuota: r.Quota, SourceGiftCNY: r.GiftCNY, Amount: amount.StringFixed(8), Status: status, CreatedAt: native.CreatedAt, ExpiresAt: expires, Native: native})
		if status == service.StatusUnused {
			total = total.Add(amount)
		}
	}
	p.AvailableAmount = total.StringFixed(8)
	sort.Slice(p.Gifts, func(i, j int) bool { return p.Gifts[i].SourceID < p.Gifts[j].SourceID })
	p.Ready = len(p.Findings) == 0
	return p, nil
}
