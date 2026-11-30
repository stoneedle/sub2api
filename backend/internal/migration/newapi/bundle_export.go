package newapi

import (
	"bufio"
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"sort"
	"strings"

	"github.com/lib/pq"
)

// Export streams all forty tables from ONE source read-only snapshot. The
// caller reserves a new private file before calling and removes partial output
// on any error. No row/table/snapshot-sized collection is retained here.
func Export(ctx context.Context, db *sql.DB, schema string, out io.Writer) error {
	query, err := Query(schema)
	if err != nil {
		return err
	}
	tx, err := db.BeginTx(ctx, &sql.TxOptions{Isolation: sql.LevelRepeatableRead, ReadOnly: true})
	if err != nil {
		return err
	}
	defer func() { _ = tx.Rollback() }()
	if _, err = tx.ExecContext(ctx, "SET LOCAL statement_timeout = '90s'"); err != nil {
		return err
	}
	inv, err := collectInventory(ctx, tx, query)
	if err != nil {
		return err
	}
	if len(inv.UnclassifiedTables) != 0 {
		return errors.New("classify all source tables before exporting a migration bundle")
	}
	writer := bufio.NewWriterSize(out, 64*1024)
	if err = writeBundleHeader(writer, "newapi-private-bundle-v1", inv); err != nil {
		return err
	}
	names := make([]string, 0, len(tablePolicies))
	for name := range tablePolicies {
		names = append(names, name)
	}
	sort.Strings(names)
	for i, name := range names {
		if i > 0 {
			if _, err = writer.WriteString(","); err != nil {
				return err
			}
		}
		label, _ := json.Marshal(name)
		if _, err = writer.Write(label); err != nil {
			return err
		}
		if _, err = writer.WriteString(":["); err != nil {
			return err
		}
		if err = exportBundleTable(ctx, tx, schema, name, inv.RowCounts[name], writer); err != nil {
			return fmt.Errorf("export table %s: %w", name, err)
		}
		if _, err = writer.WriteString("]"); err != nil {
			return err
		}
	}
	if _, err = writer.WriteString("}}\n"); err != nil {
		return err
	}
	return writer.Flush()
}

func exportBundleTable(ctx context.Context, tx *sql.Tx, schema, table string, expected int64, out io.Writer) error {
	// Large history tables have indexed primary keys. Sorting their entire JSON
	// values wastes memory/disk on the server; ask the catalog for the actual key.
	// Tables without a PK retain deterministic JSON ordering (e.g. derived edges).
	keys, err := tx.QueryContext(ctx, `SELECT a.attname FROM pg_index i JOIN pg_class c ON c.oid=i.indrelid JOIN pg_namespace n ON n.oid=c.relnamespace CROSS JOIN LATERAL unnest(i.indkey) WITH ORDINALITY k(attnum,position) JOIN pg_attribute a ON a.attrelid=c.oid AND a.attnum=k.attnum WHERE i.indisprimary AND k.position<=i.indnkeyatts AND n.nspname=$1 AND c.relname=$2 ORDER BY k.position`, schema, table)
	if err != nil {
		return err
	}
	columns := []string{}
	for keys.Next() {
		var name string
		if err = keys.Scan(&name); err != nil {
			_ = keys.Close()
			return err
		}
		columns = append(columns, "t."+pq.QuoteIdentifier(name))
	}
	err = keys.Err()
	_ = keys.Close()
	if err != nil {
		return err
	}
	order := strings.Join(columns, ",")
	if order == "" {
		order = "to_jsonb(t)::text"
	}
	queryCtx, cancel := context.WithCancel(ctx)
	rows, err := tx.QueryContext(queryCtx, fmt.Sprintf("SELECT to_jsonb(t) FROM %s.%s t ORDER BY %s", pq.QuoteIdentifier(schema), pq.QuoteIdentifier(table), order))
	if err != nil {
		cancel()
		return err
	}
	// Cancel before Close on sink failure, so the driver does not drain a giant
	// result into a failed archive just to release its read-only transaction.
	defer func() { cancel(); _ = rows.Close() }()
	var count int64
	for rows.Next() {
		var raw json.RawMessage
		if err = rows.Scan(&raw); err != nil {
			return err
		}
		if count > 0 {
			if _, err = io.WriteString(out, ","); err != nil {
				return err
			}
		}
		canonical, err := json.Marshal(raw)
		if err != nil {
			return err
		}
		if _, err = out.Write(canonical); err != nil {
			return err
		}
		count++
	}
	if err = rows.Err(); err != nil {
		return err
	}
	if count != expected {
		return errors.New("same-snapshot table count differs from inventory")
	}
	return nil
}
