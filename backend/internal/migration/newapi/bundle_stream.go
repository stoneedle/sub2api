package newapi

import (
	"bytes"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"strings"
)

// A table has one row source: a small constructed fixture or an immutable
// section of the SAME source archive, never a second data/manifest store.
type bundleTable struct {
	rows    []json.RawMessage
	section *bundleSection
}
type bundleSection struct {
	reader             io.ReaderAt
	start, size, count int64
	digest             [sha256.Size]byte
}

func (t *bundleTable) count() int64 {
	if t == nil {
		return 0
	}
	if t.section != nil {
		return t.section.count
	}
	return int64(len(t.rows))
}
func (t *bundleTable) each(visit func(json.RawMessage) error) error {
	if t == nil {
		return errors.New("missing source table rows")
	}
	if t.section == nil {
		for _, row := range t.rows {
			if err := visit(row); err != nil {
				return err
			}
		}
		return nil
	}
	s := t.section
	decoder := json.NewDecoder(io.MultiReader(strings.NewReader("["), io.NewSectionReader(s.reader, s.start, s.size)))
	stats, err := scanBundleRows(decoder, visit)
	if err != nil {
		return err
	}
	if stats.count != s.count || stats.digest != s.digest {
		return errors.New("source archive table changed after opening; refusing mixed snapshot")
	}
	return nil
}
func (t *bundleTable) writeCanonical(w io.Writer) error {
	if _, err := io.WriteString(w, "["); err != nil {
		return err
	}
	first := true
	err := t.each(func(raw json.RawMessage) error {
		if !first {
			if _, err := io.WriteString(w, ","); err != nil {
				return err
			}
		}
		first = false
		// RawMessage's native marshaler compacts and HTML-escapes exactly as the
		// old whole-Bundle marshal did, without decoding numbers through float64.
		canonical, err := json.Marshal(raw)
		if err != nil {
			return err
		}
		_, err = w.Write(canonical)
		return err
	})
	if err != nil {
		return err
	}
	_, err = io.WriteString(w, "]")
	return err
}

// JSON marshaling is useful for small constructed fixtures. Production export
// and fingerprints call the streaming writer, not this materializing method.
func (t *bundleTable) MarshalJSON() ([]byte, error) {
	var out bytes.Buffer
	err := t.writeCanonical(&out)
	return out.Bytes(), err
}

type bundleRowStats struct {
	start, end, count int64
	digest            [sha256.Size]byte
}

func bundleDelimiter(d *json.Decoder, want json.Delim) error {
	token, err := d.Token()
	if err != nil {
		return errors.New("invalid private bundle JSON (contents suppressed)")
	}
	if token != want {
		return errors.New("unexpected private bundle structure")
	}
	return nil
}
func scanBundleRows(d *json.Decoder, visit func(json.RawMessage) error) (bundleRowStats, error) {
	var stats bundleRowStats
	if err := bundleDelimiter(d, '['); err != nil {
		return stats, err
	}
	stats.start = d.InputOffset()
	h := sha256.New()
	for d.More() {
		var row json.RawMessage
		if err := d.Decode(&row); err != nil {
			return stats, errors.New("invalid private source row JSON (contents suppressed)")
		}
		if len(row) == 0 || row[0] != '{' {
			return stats, errors.New("source table rows must be JSON objects")
		}
		_, _ = h.Write(row)
		_, _ = h.Write([]byte{0})
		stats.count++
		if visit != nil {
			if err := visit(row); err != nil {
				return stats, err
			}
		}
	}
	if err := bundleDelimiter(d, ']'); err != nil {
		return stats, err
	}
	stats.end = d.InputOffset()
	copy(stats.digest[:], h.Sum(nil))
	return stats, nil
}

// OpenBundle indexes and validates every row in bounded memory. It keeps only
// Inventory + 40 file sections. Call Close after all planners/verifiers finish.
func OpenBundle(path string) (Bundle, error) {
	file, err := os.Open(path)
	if err != nil {
		return Bundle{}, err
	}
	stat, err := file.Stat()
	if err != nil {
		_ = file.Close()
		return Bundle{}, err
	}
	if !stat.Mode().IsRegular() {
		_ = file.Close()
		return Bundle{}, errors.New("private bundle must be a regular seekable file")
	}
	b, err := readBundle(file, stat.Size())
	if err != nil {
		_ = file.Close()
		return Bundle{}, err
	}
	b.file = file
	return b, nil
}
func readBundle(reader io.ReaderAt, size int64) (Bundle, error) {
	b := Bundle{Tables: make(map[string]*bundleTable)}
	decoder := json.NewDecoder(io.NewSectionReader(reader, 0, size))
	decoder.DisallowUnknownFields()
	if err := bundleDelimiter(decoder, '{'); err != nil {
		return Bundle{}, err
	}
	seen := map[string]bool{}
	for decoder.More() {
		token, err := decoder.Token()
		if err != nil {
			return Bundle{}, errors.New("invalid private bundle field")
		}
		key, ok := token.(string)
		if !ok || seen[key] {
			return Bundle{}, errors.New("duplicate or invalid private bundle field")
		}
		seen[key] = true
		switch key {
		case "format":
			if err := decoder.Decode(&b.Format); err != nil {
				return Bundle{}, errors.New("invalid private bundle format")
			}
		case "inventory":
			if err := decoder.Decode(&b.Inventory); err != nil {
				return Bundle{}, errors.New("invalid private bundle inventory (contents suppressed)")
			}
		case "tables":
			if err := bundleDelimiter(decoder, '{'); err != nil {
				return Bundle{}, err
			}
			for decoder.More() {
				token, err := decoder.Token()
				if err != nil {
					return Bundle{}, errors.New("invalid private bundle table")
				}
				name, ok := token.(string)
				if !ok {
					return Bundle{}, errors.New("invalid private bundle table name")
				}
				if _, known := tablePolicies[name]; !known {
					return Bundle{}, errors.New("unclassified private bundle table")
				}
				if _, duplicate := b.Tables[name]; duplicate {
					return Bundle{}, fmt.Errorf("duplicate source table %s", name)
				}
				stats, err := scanBundleRows(decoder, nil)
				if err != nil {
					return Bundle{}, fmt.Errorf("read source table %s: %w", name, err)
				}
				b.Tables[name] = &bundleTable{section: &bundleSection{reader: reader, start: stats.start, size: stats.end - stats.start, count: stats.count, digest: stats.digest}}
			}
			if err := bundleDelimiter(decoder, '}'); err != nil {
				return Bundle{}, err
			}
		default:
			return Bundle{}, errors.New("unknown private bundle field")
		}
	}
	if err := bundleDelimiter(decoder, '}'); err != nil {
		return Bundle{}, err
	}
	if _, err := decoder.Token(); err != io.EOF {
		return Bundle{}, errors.New("private bundle must contain exactly one JSON value")
	}
	if err := b.Validate(); err != nil {
		return Bundle{}, err
	}
	return b, nil
}
