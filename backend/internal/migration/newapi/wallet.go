package newapi

import (
	"errors"
	"fmt"
	"math/big"
	"strconv"
)

// WalletRow deliberately excludes identity and authentication material. Original
// signed amounts and deleted-account rights stay visible in the reconciliation.
type WalletRow struct {
	UserID         int64  `json:"user_id"`
	Quota          string `json:"quota"`
	PrincipalQuota string `json:"principal_quota"`
	UsedQuota      string `json:"used_quota"`
	Deleted        bool   `json:"deleted"`
}

type WalletConversion struct {
	UserID           int64  `json:"source_user_id"`
	Deleted          bool   `json:"deleted"`
	SourceQuota      string `json:"source_quota"`
	SourcePrincipal  string `json:"source_principal_quota"`
	Balance          string `json:"balance"`
	PrincipalBalance string `json:"principal_balance"`
}

type WalletPlan struct {
	Currency       string             `json:"currency"`
	QuotaPerCNY    string             `json:"quota_per_cny"`
	TotalQuota     string             `json:"source_total_quota"`
	TotalPrincipal string             `json:"source_total_principal_quota"`
	TotalBalance   string             `json:"total_balance"`
	Rows           []WalletConversion `json:"rows"`
	// The source quota denomination is interpreted directly as CNY; this plan
	// does not authorize a balance write.
	TargetState string `json:"target_state"`
}

// QuotaToDecimal converts an integer quota into the target decimal(20,8)
// representation without going through float64 or rounding away a liability.
// A denomination which cannot represent ONE quota exactly is rejected even if
// one particular account happens to have a divisible balance.
func QuotaToDecimal(quota, quotaPerCNY int64) (string, error) {
	if quotaPerCNY <= 0 || 100000000%quotaPerCNY != 0 {
		return "", errors.New("quota denomination is not exactly representable at target scale 8")
	}
	return decimalFromQuotaSum(big.NewInt(quota), quotaPerCNY, true)
}

func decimalFromQuotaSum(quota *big.Int, quotaPerCNY int64, checkTargetRange bool) (string, error) {
	scaled := new(big.Int).Mul(quota, big.NewInt(100000000/quotaPerCNY))
	negative := scaled.Sign() < 0
	scaled.Abs(scaled)
	if checkTargetRange && len(scaled.String()) > 20 {
		return "", errors.New("amount exceeds target decimal(20,8)")
	}
	whole, fraction := new(big.Int), new(big.Int)
	whole.QuoRem(scaled, big.NewInt(100000000), fraction)
	sign := ""
	if negative {
		sign = "-"
	}
	return fmt.Sprintf("%s%s.%08d", sign, whole.String(), fraction.Int64()), nil
}

func PlanWallet(inv Inventory) (*WalletPlan, error) {
	quotaPerCNY, err := strconv.ParseInt(inv.MonetaryOptions["QuotaPerUnit"], 10, 64)
	if err != nil || quotaPerCNY <= 0 {
		return nil, errors.New("explicit positive integer QuotaPerUnit is required; no inferred defaults")
	}
	// USDExchangeRate is an original source-format key. A direct-CNY importer
	// must not reinterpret a source whose quota unit still needs conversion.
	sourceRate, rateErr := strconv.ParseFloat(inv.MonetaryOptions["USDExchangeRate"], 64)
	if rateErr != nil || sourceRate != 1 {
		return nil, errors.New("source quota must already be CNY-denominated (source USDExchangeRate=1)")
	}
	if _, err := QuotaToDecimal(1, quotaPerCNY); err != nil {
		return nil, err
	}
	if int64(len(inv.WalletRows)) != inv.RowCounts["users"] {
		return nil, errors.New("per-user wallet reconciliation is incomplete")
	}
	plan := &WalletPlan{
		Currency: "CNY", QuotaPerCNY: strconv.FormatInt(quotaPerCNY, 10),
		Rows:        []WalletConversion{},
		TargetState: "direct quota-per-CNY mapping; principal accounting remains a separate archived obligation",
	}
	total, principalTotal := new(big.Int), new(big.Int)
	usedTotal := new(big.Int)
	seen := make(map[int64]bool, len(inv.WalletRows))
	for _, row := range inv.WalletRows {
		if row.UserID <= 0 || seen[row.UserID] {
			return nil, errors.New("invalid or duplicate wallet owner")
		}
		seen[row.UserID] = true
		quota, quotaErr := strconv.ParseInt(row.Quota, 10, 64)
		principal, principalErr := strconv.ParseInt(row.PrincipalQuota, 10, 64)
		used, usedErr := strconv.ParseInt(row.UsedQuota, 10, 64)
		if quotaErr != nil || principalErr != nil || usedErr != nil {
			return nil, fmt.Errorf("wallet user %d has a non-integer or out-of-range source amount", row.UserID)
		}
		balance, err := QuotaToDecimal(quota, quotaPerCNY)
		if err != nil {
			return nil, fmt.Errorf("wallet user %d: %w", row.UserID, err)
		}
		principalBalance, err := QuotaToDecimal(principal, quotaPerCNY)
		if err != nil {
			return nil, fmt.Errorf("principal user %d: %w", row.UserID, err)
		}
		plan.Rows = append(plan.Rows, WalletConversion{
			UserID: row.UserID, Deleted: row.Deleted, SourceQuota: row.Quota,
			SourcePrincipal: row.PrincipalQuota, Balance: balance, PrincipalBalance: principalBalance,
		})
		total.Add(total, big.NewInt(quota))
		principalTotal.Add(principalTotal, big.NewInt(principal))
		usedTotal.Add(usedTotal, big.NewInt(used))
	}
	if total.String() != inv.Wallet.Quota || principalTotal.String() != inv.Wallet.PrincipalQuota || usedTotal.String() != inv.Wallet.UsedQuota {
		return nil, errors.New("per-user wallet/principal/usage totals do not match the source snapshot")
	}
	plan.TotalQuota, plan.TotalPrincipal = total.String(), principalTotal.String()
	// Reconciliation totals are not a single account; do not impose the
	// per-account numeric(20,8) limit on an arbitrarily large account population.
	plan.TotalBalance, err = decimalFromQuotaSum(total, quotaPerCNY, false)
	return plan, err
}
