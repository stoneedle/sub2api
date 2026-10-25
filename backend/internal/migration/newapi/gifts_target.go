package newapi

import (
	"context"
	"database/sql"
	"errors"
	"fmt"

	"entgo.io/ent/dialect"
	entsql "entgo.io/ent/dialect/sql"
	"github.com/Wei-Shaw/sub2api/ent"
	"github.com/Wei-Shaw/sub2api/internal/repository"
	"github.com/Wei-Shaw/sub2api/internal/service"
	"github.com/shopspring/decimal"
)

type GiftReceipt struct {
	BundleSHA256    string           `json:"bundle_sha256"`
	USDPerCNY       string           `json:"usd_per_cny"`
	GiftIDs         map[int64]int64  `json:"source_to_target_gift_ids"`
	Archived        map[int64]string `json:"archived_source_redemptions"`
	AvailableAmount string           `json:"native_available_gift_total"`
	Committed       bool             `json:"committed_by_this_operation"`
	Verified        bool             `json:"verified"`
}

// ImportGifts reserves bearer rights, not wallet credit. The native redeem
// owner will atomically mark one code used and credit its eventual holder.
// Initial balances, historical used codes and creators receive no new money.
func ImportGifts(ctx context.Context, db *sql.DB, b Bundle, m GiftMapping, commit bool) (*GiftReceipt, error) {
	p, err := PlanGifts(b, m)
	if err != nil {
		return nil, err
	}
	if !p.Ready {
		return nil, errors.New("gift mapping has unresolved findings; run plan-gifts before importing")
	}
	client := ent.NewClient(ent.Driver(entsql.OpenDB(dialect.Postgres, db)))
	tx, err := client.BeginTx(ctx, &sql.TxOptions{Isolation: sql.LevelSerializable})
	if err != nil {
		return nil, err
	}
	defer tx.Rollback()
	c := tx.Client()
	txctx := ent.NewTxContext(ctx, tx)
	if _, err := c.ExecContext(txctx, "LOCK TABLE redeem_codes IN SHARE ROW EXCLUSIVE MODE"); err != nil {
		return nil, err
	}
	count, err := c.RedeemCode.Query().Count(txctx)
	if err != nil {
		return nil, err
	}
	if count != 0 {
		return nil, errors.New("native redeem-code domain is not empty; refusing duplicate codes, reset or overwrite")
	}
	repo := repository.NewRedeemCodeRepository(c)
	for _, g := range p.Gifts {
		code := g.Native
		if err := repo.Create(txctx, &code); err != nil {
			return nil, fmt.Errorf("create native gift for source row %d failed (bearer code suppressed)", g.SourceID)
		}
	}
	receipt, err := verifyGifts(txctx, c, p)
	if err != nil {
		return nil, err
	}
	if commit {
		if err := tx.Commit(); err != nil {
			return nil, err
		}
		receipt.Committed = true
	}
	return receipt, nil
}

// VerifyGifts is a preactivation reconciliation: unused/disabled rights must
// still match exactly. Legitimate post-cutover consumption is not a reimport.
func VerifyGifts(ctx context.Context, db *sql.DB, b Bundle, m GiftMapping) (*GiftReceipt, error) {
	p, err := PlanGifts(b, m)
	if err != nil {
		return nil, err
	}
	if !p.Ready {
		return nil, errors.New("gift mapping has unresolved findings")
	}
	client := ent.NewClient(ent.Driver(entsql.OpenDB(dialect.Postgres, db)))
	tx, err := client.BeginTx(ctx, &sql.TxOptions{Isolation: sql.LevelRepeatableRead, ReadOnly: true})
	if err != nil {
		return nil, err
	}
	defer tx.Rollback()
	return verifyGifts(ent.NewTxContext(ctx, tx), tx.Client(), p)
}
func verifyGifts(ctx context.Context, c *ent.Client, p *GiftPlan) (*GiftReceipt, error) {
	receipt := &GiftReceipt{BundleSHA256: p.BundleSHA256, USDPerCNY: p.USDPerCNY, GiftIDs: map[int64]int64{}, Archived: p.Archived, AvailableAmount: p.AvailableAmount}
	count, err := c.RedeemCode.Query().Count(ctx)
	if err != nil {
		return nil, err
	}
	if count != len(p.Gifts) {
		return nil, errors.New("native gift count differs from source retained rights")
	}
	repo := repository.NewRedeemCodeRepository(c)
	total := decimal.Zero
	for _, g := range p.Gifts {
		code, err := repo.GetByCode(ctx, g.Native.Code)
		if err != nil {
			return nil, fmt.Errorf("missing native gift for source row %d (bearer code suppressed)", g.SourceID)
		}
		var value string
		rows, err := c.QueryContext(ctx, `SELECT value::text FROM redeem_codes WHERE id=$1`, code.ID)
		if err != nil {
			return nil, err
		}
		if !rows.Next() {
			rows.Close()
			return nil, errors.New("native gift value disappeared during verification")
		}
		err = rows.Scan(&value)
		rows.Close()
		if err != nil {
			return nil, err
		}
		amount, err := decimal.NewFromString(value)
		if err != nil || amount.StringFixed(8) != g.Amount || !decimal.NewFromFloat(code.Value).Equal(amount) || code.Type != service.RedeemTypeBalanceGift || code.Status != g.Status || code.UsedBy != nil || code.UsedAt != nil || code.GroupID != nil || code.ValidityDays != g.Native.ValidityDays || code.Notes != g.Native.Notes || !code.CreatedAt.Equal(g.CreatedAt) || !sameOptionalTime(code.ExpiresAt, g.ExpiresAt) {
			return nil, fmt.Errorf("native gift amount/state/provenance mismatch for source row %d", g.SourceID)
		}
		if code.Status == service.StatusUnused {
			total = total.Add(amount)
		}
		receipt.GiftIDs[g.SourceID] = code.ID
	}
	if total.StringFixed(8) != p.AvailableAmount {
		return nil, errors.New("native gift aggregate reconciliation failed")
	}
	receipt.Verified = true
	return receipt, nil
}
