package newapi

import (
	"context"
	"crypto/sha256"
	"database/sql"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"sort"

	"github.com/lib/pq"
)

// Bundle is an offline, SECRET-BEARING source snapshot, not a target schema.
// Keeping original rows permits audit/archival of rights which native Sub2API
// does not model. Only explicitly converted entities may enter the application.
// Unlike Inventory, a Bundle must never be printed or committed to Git.
type Bundle struct {
	Format    string                       `json:"format"`
	Inventory Inventory                    `json:"inventory"`
	Tables    map[string][]json.RawMessage `json:"tables"`
}

func Export(ctx context.Context, db *sql.DB, schema string) (Bundle, error) {
	query, err := Query(schema)
	if err != nil {
		return Bundle{}, err
	}
	tx, err := db.BeginTx(ctx, &sql.TxOptions{Isolation: sql.LevelRepeatableRead, ReadOnly: true})
	if err != nil {
		return Bundle{}, err
	}
	defer tx.Rollback()
	if _, err := tx.ExecContext(ctx, "SET LOCAL statement_timeout = '90s'"); err != nil {
		return Bundle{}, err
	}
	inv, err := collectInventory(ctx, tx, query)
	if err != nil {
		return Bundle{}, err
	}
	if len(inv.UnclassifiedTables) != 0 {
		return Bundle{}, errors.New("classify all source tables before exporting a migration bundle")
	}
	bundle := Bundle{Format: "newapi-private-bundle-v1", Inventory: inv, Tables: make(map[string][]json.RawMessage)}
	names := make([]string, 0, len(tablePolicies))
	for name := range tablePolicies {
		names = append(names, name)
	}
	sort.Strings(names)
	for _, name := range names {
		// Stable ordering also works for tables without an id. Values are never
		// interpolated; identifiers come from the existing table-policy owner.
		rows, err := tx.QueryContext(ctx, fmt.Sprintf("SELECT to_jsonb(t) FROM %s.%s t ORDER BY to_jsonb(t)::text", pq.QuoteIdentifier(schema), pq.QuoteIdentifier(name)))
		if err != nil {
			return Bundle{}, fmt.Errorf("export table %s: %w", name, err)
		}
		data := make([]json.RawMessage, 0)
		for rows.Next() {
			var raw json.RawMessage
			if err := rows.Scan(&raw); err != nil {
				rows.Close()
				return Bundle{}, err
			}
			data = append(data, raw)
		}
		err = rows.Err()
		rows.Close()
		if err != nil {
			return Bundle{}, err
		}
		bundle.Tables[name] = data
	}
	return bundle, bundle.Validate()
}

func (b Bundle) Validate() error {
	if b.Format != "newapi-private-bundle-v1" || len(b.Tables) != len(tablePolicies) {
		return errors.New("not a complete recognized private migration bundle")
	}
	raw, err := json.Marshal(b.Inventory)
	if err != nil {
		return err
	}
	if _, err := Parse(raw); err != nil {
		return err
	}
	if len(b.Inventory.UnclassifiedTables) != 0 {
		return errors.New("bundle contains unclassified source tables")
	}
	for table := range tablePolicies {
		rows, ok := b.Tables[table]
		if !ok || int64(len(rows)) != b.Inventory.RowCounts[table] {
			return fmt.Errorf("bundle row count mismatch for %s", table)
		}
	}
	return nil
}

func (b Bundle) Fingerprint() (string, error) {
	raw, err := json.Marshal(b)
	if err != nil {
		return "", err
	}
	sum := sha256.Sum256(raw)
	return hex.EncodeToString(sum[:]), nil
}

func decodeRows[T any](b Bundle, table string) ([]T, error) {
	out := make([]T, 0, len(b.Tables[table]))
	for _, raw := range b.Tables[table] {
		var row T
		if err := json.Unmarshal(raw, &row); err != nil {
			return nil, fmt.Errorf("decode source %s: %w", table, err)
		}
		out = append(out, row)
	}
	return out, nil
}
