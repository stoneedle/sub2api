package service

import (
	"crypto/rand"
	"encoding/hex"
	"math"

	infraerrors "github.com/Wei-Shaw/sub2api/internal/pkg/errors"
	"github.com/shopspring/decimal"
	"time"
)

type RedeemCode struct {
	ID        int64
	Code      string
	Type      string
	Value     float64
	Status    string
	UsedBy    *int64
	UsedAt    *time.Time
	Notes     string
	CreatedAt time.Time
	ExpiresAt *time.Time

	GroupID      *int64
	ValidityDays int

	User  *User
	Group *Group
}

func (r *RedeemCode) IsUsed() bool {
	return r.Status == StatusUsed
}

func (r *RedeemCode) IsExpired() bool {
	return r.IsExpiredAt(time.Now())
}

func (r *RedeemCode) IsExpiredAt(now time.Time) bool {
	if r == nil {
		return false
	}
	if r.Status == StatusExpired {
		return true
	}
	return r.Status == StatusUnused && r.ExpiresAt != nil && !r.ExpiresAt.After(now)
}

func (r *RedeemCode) CanUse() bool {
	return r.Status == StatusUnused && !r.IsExpired()
}

// Gifts are positive native ledger credits, not arbitrary signed adjustments.
// Validate every issuance/redemption entry, including repository-created codes.
func validateGiftBalanceValue(codeType string, value float64) error {
	if codeType != RedeemTypeBalanceGift {
		return nil
	}
	if value <= 0 || math.IsNaN(value) || math.IsInf(value, 0) || value >= 1e12 {
		return infraerrors.BadRequest("REDEEM_GIFT_VALUE_INVALID", "gift balance must be positive and exactly representable in numeric(20,8)")
	}
	amount := decimal.NewFromFloat(value)
	if !amount.Equal(amount.Round(8)) {
		return infraerrors.BadRequest("REDEEM_GIFT_VALUE_INVALID", "gift balance must be positive and exactly representable in numeric(20,8)")
	}
	return nil
}

func GenerateRedeemCode() (string, error) {
	b := make([]byte, 16)
	if _, err := rand.Read(b); err != nil {
		return "", err
	}
	return hex.EncodeToString(b), nil
}
