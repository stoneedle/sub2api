package newapi

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"sort"
)

// Bundle is an offline, SECRET-BEARING source snapshot, never a target schema.
// Tables retain ALL original rows. OpenBundle keeps their archive sections on
// disk, while domain converters decode only the tables they actually own.
// The caller owns Close; copies passed to planners share that read-only file.
type Bundle struct {
	Format    string                  `json:"format"`
	Inventory Inventory               `json:"inventory"`
	Tables    map[string]*bundleTable `json:"tables"`
	file      *os.File
}

func (b Bundle) Close() error {
	if b.file != nil {
		return b.file.Close()
	}
	return nil
}

func (b Bundle) Validate() error {
	if b.Format != "newapi-private-bundle-v1" || len(b.Tables) != len(tablePolicies) {
		return errors.New("not a complete recognized private migration bundle")
	}
	raw, err := json.Marshal(b.Inventory)
	if err != nil {
		return err
	}
	if _, err = Parse(raw); err != nil {
		return err
	}
	if len(b.Inventory.UnclassifiedTables) != 0 {
		return errors.New("bundle contains unclassified source tables")
	}
	for table := range tablePolicies {
		rows, ok := b.Tables[table]
		if !ok || rows == nil || rows.count() != b.Inventory.RowCounts[table] {
			return fmt.Errorf("bundle row count mismatch for %s", table)
		}
	}
	return nil
}

func (b Bundle) rowCount(table string) int64 { return b.Tables[table].count() }

// writeCanonical retains the exact existing json.Marshal(Bundle) byte semantics
// without allocating the whole snapshot. Historical v1 fingerprints stay valid.
func writeBundleHeader(w io.Writer, format string, inventory Inventory) error {
	for _, part := range []struct {
		prefix string
		value  any
	}{{`{"format":`, format}, {`,"inventory":`, inventory}} {
		if _, err := io.WriteString(w, part.prefix); err != nil {
			return err
		}
		raw, err := json.Marshal(part.value)
		if err != nil {
			return err
		}
		if _, err = w.Write(raw); err != nil {
			return err
		}
	}
	_, err := io.WriteString(w, `,"tables":{`)
	return err
}
func (b Bundle) writeCanonical(w io.Writer) error {
	if err := writeBundleHeader(w, b.Format, b.Inventory); err != nil {
		return err
	}
	names := make([]string, 0, len(b.Tables))
	for name := range b.Tables {
		names = append(names, name)
	}
	sort.Strings(names)
	for i, name := range names {
		if i > 0 {
			if _, err := io.WriteString(w, ","); err != nil {
				return err
			}
		}
		raw, err := json.Marshal(name)
		if err != nil {
			return err
		}
		if _, err = w.Write(raw); err != nil {
			return err
		}
		if _, err = io.WriteString(w, ":"); err != nil {
			return err
		}
		if err = b.Tables[name].writeCanonical(w); err != nil {
			return fmt.Errorf("read source table %s: %w", name, err)
		}
	}
	_, err := io.WriteString(w, "}}")
	return err
}

func (b Bundle) Fingerprint() (string, error) {
	h := sha256.New()
	if err := b.writeCanonical(h); err != nil {
		return "", err
	}
	return hex.EncodeToString(h.Sum(nil)), nil
}

func decodeRows[T any](b Bundle, table string) ([]T, error) {
	rows, ok := b.Tables[table]
	if !ok || rows == nil {
		return nil, fmt.Errorf("missing source table %s", table)
	}
	out := make([]T, 0, rows.count())
	err := rows.each(func(raw json.RawMessage) error {
		var row T
		if err := json.Unmarshal(raw, &row); err != nil {
			return fmt.Errorf("decode source %s: %w", table, err)
		}
		out = append(out, row)
		return nil
	})
	return out, err
}
