package newapi

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"sort"

	"entgo.io/ent/dialect"
	entsql "entgo.io/ent/dialect/sql"
	"github.com/Wei-Shaw/sub2api/ent"
	"github.com/Wei-Shaw/sub2api/ent/authidentity"
	_ "github.com/Wei-Shaw/sub2api/ent/runtime"
	"github.com/Wei-Shaw/sub2api/ent/schema/mixins"
	"github.com/Wei-Shaw/sub2api/internal/repository"
	"github.com/shopspring/decimal"
)

type UserReceipt struct {
	BundleSHA256    string          `json:"bundle_sha256"`
	UserIDs         map[int64]int64 `json:"source_to_target_user_ids"`
	ImportedBalance string          `json:"imported_balance_usd"`
	ArchivedBalance string          `json:"archived_balance_usd"`
	Committed       bool            `json:"committed_by_this_operation"`
	Verified        bool            `json:"verified"`
}

// ImportUsers is an offline, one-shot import into an empty native user domain.
// Native Ent and UserRepository own creation, email identity and group grants.
// The only direct monetary write is the exact initial numeric balance in that
// SAME transaction; it is not a recharge, so it must not replay commissions.
// Repeating the command is rejected rather than re-crediting existing wallets.
func ImportUsers(ctx context.Context, db *sql.DB, b Bundle, mapping UserMapping, commit bool) (*UserReceipt, error) {
	plan, err := PlanUsers(b, mapping)
	if err != nil {
		return nil, err
	}
	if !plan.Ready {
		return nil, errors.New("user mapping has unresolved findings; run the user plan before importing")
	}
	client := ent.NewClient(ent.Driver(entsql.OpenDB(dialect.Postgres, db)))
	tx, err := client.BeginTx(ctx, &sql.TxOptions{Isolation: sql.LevelSerializable})
	if err != nil {
		return nil, err
	}
	defer tx.Rollback()
	ctx = ent.NewTxContext(ctx, tx)
	c := tx.Client()
	if _, err := c.ExecContext(ctx, "LOCK TABLE users IN SHARE ROW EXCLUSIVE MODE"); err != nil {
		return nil, err
	}
	if count, err := c.User.Query().Count(mixins.SkipSoftDelete(ctx)); err != nil {
		return nil, err
	} else if count != 0 {
		return nil, errors.New("native users are not empty; refusing duplicate import, merge or balance overwrite")
	}
	repo := repository.NewUserRepository(c, db)
	for _, p := range plan.Users {
		if p.Action == "archive-deleted" {
			continue
		}
		u := p.Native
		if err := repo.Create(ctx, &u); err != nil {
			return nil, fmt.Errorf("create source user %d through native repository: %w", p.SourceID, err)
		}
		// Passing decimal strings avoids float64 conversion by the importer.
		if _, err := c.ExecContext(ctx, `UPDATE users SET balance=$1::numeric, created_at=$2, updated_at=$2 WHERE id=$3`, p.Balance, p.CreatedAt, u.ID); err != nil {
			return nil, err
		}
	}
	receipt, err := verifyUsers(ctx, c, plan)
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

// VerifyUsers can reconstruct the non-secret ID receipt from the original
// bundle/mapping after a lost output file. It never writes or re-applies money.
func VerifyUsers(ctx context.Context, db *sql.DB, b Bundle, mapping UserMapping) (*UserReceipt, error) {
	plan, err := PlanUsers(b, mapping)
	if err != nil {
		return nil, err
	}
	if !plan.Ready {
		return nil, errors.New("cannot verify an unresolved user mapping")
	}
	client := ent.NewClient(ent.Driver(entsql.OpenDB(dialect.Postgres, db)))
	tx, err := client.BeginTx(ctx, &sql.TxOptions{Isolation: sql.LevelRepeatableRead, ReadOnly: true})
	if err != nil {
		return nil, err
	}
	defer tx.Rollback()
	return verifyUsers(ent.NewTxContext(ctx, tx), tx.Client(), plan)
}

func verifyUsers(ctx context.Context, c *ent.Client, plan *UserPlan) (*UserReceipt, error) {
	repo := repository.NewUserRepository(c, nil)
	receipt := &UserReceipt{BundleSHA256: plan.BundleSHA256, UserIDs: map[int64]int64{}, ImportedBalance: plan.ImportedBalance, ArchivedBalance: plan.ArchivedBalance}
	total := decimal.Zero
	for _, p := range plan.Users {
		if p.Action == "archive-deleted" {
			continue
		}
		u, err := repo.GetByEmail(ctx, p.Email)
		if err != nil {
			return nil, fmt.Errorf("resolve imported source user %d: %w", p.SourceID, err)
		}
		if u.Role != p.Role || u.Username != p.Native.Username || u.PasswordHash != p.Native.PasswordHash || u.Status != p.Native.Status || u.Concurrency != p.Native.Concurrency || !u.RestrictPublicGroups || !u.CreatedAt.Equal(p.CreatedAt) {
			return nil, fmt.Errorf("native identity/permission mismatch for source user %d", p.SourceID)
		}
		a, b := append([]int64(nil), u.AllowedGroups...), append([]int64(nil), p.Native.AllowedGroups...)
		sort.Slice(a, func(i, j int) bool { return a[i] < a[j] })
		sort.Slice(b, func(i, j int) bool { return b[i] < b[j] })
		if fmt.Sprint(a) != fmt.Sprint(b) {
			return nil, fmt.Errorf("native group grants mismatch for source user %d", p.SourceID)
		}
		identities, err := c.AuthIdentity.Query().Where(authidentity.UserID(u.ID), authidentity.ProviderType("email")).All(ctx)
		if err != nil {
			return nil, err
		}
		if len(identities) != 1 || identities[0].ProviderSubject != p.Email {
			return nil, fmt.Errorf("native email auth identity mismatch for source user %d", p.SourceID)
		}
		rows, err := c.QueryContext(ctx, `SELECT balance::text FROM users WHERE id=$1 AND deleted_at IS NULL`, u.ID)
		if err != nil {
			return nil, err
		}
		var amount string
		if !rows.Next() {
			rows.Close()
			return nil, errors.New("imported user balance row is missing")
		}
		err = rows.Scan(&amount)
		rows.Close()
		if err != nil {
			return nil, err
		}
		actual, err := decimal.NewFromString(amount)
		if err != nil || actual.StringFixed(8) != p.Balance {
			return nil, fmt.Errorf("exact wallet mismatch for source user %d", p.SourceID)
		}
		if !decimal.NewFromFloat(u.Balance).Equal(actual) {
			return nil, fmt.Errorf("native application balance round-trip mismatch for source user %d", p.SourceID)
		}
		total = total.Add(actual)
		receipt.UserIDs[p.SourceID] = u.ID
	}
	count, err := c.User.Query().Count(mixins.SkipSoftDelete(ctx))
	if err != nil {
		return nil, err
	}
	if count != len(receipt.UserIDs) || total.StringFixed(8) != plan.ImportedBalance {
		return nil, errors.New("native user count or aggregate balance reconciliation failed")
	}
	receipt.Verified = true
	return receipt, nil
}
