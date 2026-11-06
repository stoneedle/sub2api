package newapi

import (
	"context"
	"crypto/sha256"
	"database/sql"
	"encoding/hex"
	"encoding/json"

	"entgo.io/ent/dialect"
	entsql "entgo.io/ent/dialect/sql"
	"github.com/Wei-Shaw/sub2api/ent"
	"github.com/Wei-Shaw/sub2api/internal/repository"
	"github.com/Wei-Shaw/sub2api/internal/service"
)

// Each settings domain owns its keys and semantics. This shared transaction
// seam only owns the native repository, lock and read-only snapshot lifecycle.
func beginNativeSettingsTx(ctx context.Context, db *sql.DB, write bool) (context.Context, *ent.Tx, service.SettingRepository, error) {
	options := &sql.TxOptions{Isolation: sql.LevelRepeatableRead, ReadOnly: true}
	if write {
		options = &sql.TxOptions{Isolation: sql.LevelSerializable}
	}
	client := ent.NewClient(ent.Driver(entsql.OpenDB(dialect.Postgres, db)))
	tx, err := client.BeginTx(ctx, options)
	if err != nil {
		return ctx, nil, nil, err
	}
	ctx = ent.NewTxContext(ctx, tx)
	if write {
		if _, err := tx.Client().ExecContext(ctx, "LOCK TABLE settings IN SHARE ROW EXCLUSIVE MODE"); err != nil {
			_ = tx.Rollback()
			return ctx, nil, nil, err
		}
	}
	return ctx, tx, repository.NewSettingRepository(tx.Client()), nil
}

func settingsValuesSHA256(values map[string]string) string {
	// Keep the original branding hash contract: canonical sorted JSON keys,
	// with absent rows distinct from explicitly empty native setting values.
	raw, _ := json.Marshal(values)
	sum := sha256.Sum256(raw)
	return hex.EncodeToString(sum[:])
}
