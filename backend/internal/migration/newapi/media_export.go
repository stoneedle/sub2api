package newapi

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"math"
	"os"
	"path/filepath"
	"reflect"
	"strconv"
)

type MediaExportReceipt struct {
	Format                  string          `json:"format"`
	BundleSHA256            string          `json:"bundle_sha256"`
	Objects                 []MediaTransfer `json:"objects"`
	Bytes                   int64           `json:"total_bytes"`
	Verified                bool            `json:"verified"`
	NativeOwnershipImported bool            `json:"native_ownership_imported"`
}

// ExportMediaObjects only GETs source objects. Local paths derive from numeric
// row IDs, never provider object keys or user-controlled filenames. All files
// are checked against source size AND SHA256 before a manifest is finalized.
// Nothing here creates a bucket, changes lifecycle, deletes source objects,
// imports native ownership or replays a generation/billing operation.
func ExportMediaObjects(ctx context.Context, b Bundle, dir string, open func(context.Context, string) (io.ReadCloser, error)) (*MediaExportReceipt, error) {
	p, err := PlanMedia(b)
	if err != nil {
		return nil, err
	}
	if !p.Ready {
		return nil, errors.New("media plan has identity/integrity findings; no automatic object export")
	}
	if dir == "" || open == nil {
		return nil, errors.New("new private archive directory and source GET reader are required")
	}
	if err = os.Mkdir(dir, 0700); err != nil {
		return nil, fmt.Errorf("reserve new private media directory: %w", err)
	}
	complete := false
	defer func() {
		if !complete {
			_ = os.RemoveAll(dir)
		}
	}()
	if err = os.Mkdir(filepath.Join(dir, "objects"), 0700); err != nil {
		return nil, err
	}
	receipt := &MediaExportReceipt{Format: "newapi-media-archive-v1", BundleSHA256: p.BundleSHA256, Objects: p.Transfers}
	for _, a := range p.Transfers {
		if err = ctx.Err(); err != nil {
			return nil, err
		}
		r, err := open(ctx, a.ObjectKey)
		if err != nil {
			return nil, fmt.Errorf("source GET failed for media row %d; storage credentials/details suppressed", a.SourceID)
		}
		path := mediaArchivePath(dir, a.SourceID)
		f, err := os.OpenFile(path, os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0600)
		if err != nil {
			_ = r.Close()
			return nil, err
		}
		digest := sha256.New()
		n, copyErr := io.Copy(io.MultiWriter(f, digest), io.LimitReader(r, a.Size))
		// Read one additional byte without overflowing a source-controlled size+1.
		var extra [1]byte
		more, extraErr := io.ReadFull(r, extra[:])
		closeErr := r.Close()
		fileErr := f.Close()
		if copyErr != nil || closeErr != nil || fileErr != nil || n != a.Size || more != 0 || extraErr != io.EOF || hex.EncodeToString(digest.Sum(nil)) != a.SHA256 {
			return nil, fmt.Errorf("source bytes/size/SHA256 mismatch for media row %d; no completed archive was written", a.SourceID)
		}
		if receipt.Bytes > math.MaxInt64-n {
			return nil, errors.New("archive total byte count exceeds int64")
		}
		receipt.Bytes += n
	}
	receipt.Verified = true
	raw, err := json.MarshalIndent(receipt, "", "  ")
	if err != nil {
		return nil, err
	}
	if err = os.WriteFile(filepath.Join(dir, "manifest.json"), append(raw, '\n'), 0600); err != nil {
		return nil, err
	}
	complete = true
	return receipt, nil
}

func VerifyMediaExport(b Bundle, dir string) (*MediaExportReceipt, error) {
	p, err := PlanMedia(b)
	if err != nil {
		return nil, err
	}
	if !p.Ready {
		return nil, errors.New("cannot verify an unresolved media identity/integrity plan")
	}
	f, err := os.Open(filepath.Join(dir, "manifest.json"))
	if err != nil {
		return nil, err
	}
	defer func() { _ = f.Close() }()
	var receipt MediaExportReceipt
	decoder := json.NewDecoder(f)
	decoder.DisallowUnknownFields()
	if err = decoder.Decode(&receipt); err != nil {
		return nil, err
	}
	if decoder.Decode(new(any)) != io.EOF {
		return nil, errors.New("media manifest must contain exactly one JSON value")
	}
	if receipt.Format != "newapi-media-archive-v1" || receipt.BundleSHA256 != p.BundleSHA256 || !receipt.Verified || receipt.NativeOwnershipImported || !reflect.DeepEqual(receipt.Objects, p.Transfers) {
		return nil, errors.New("media manifest differs from the exact original bundle/ownership/retention plan")
	}
	var total int64
	for _, a := range p.Transfers {
		path := mediaArchivePath(dir, a.SourceID)
		stat, err := os.Lstat(path)
		if err != nil {
			return nil, err
		}
		if !stat.Mode().IsRegular() || stat.Size() != a.Size {
			return nil, fmt.Errorf("local media row %d is missing, not regular or has a different size", a.SourceID)
		}
		object, err := os.Open(path)
		if err != nil {
			return nil, err
		}
		digest := sha256.New()
		n, readErr := io.Copy(digest, object)
		closeErr := object.Close()
		if readErr != nil || closeErr != nil || n != a.Size || hex.EncodeToString(digest.Sum(nil)) != a.SHA256 {
			return nil, fmt.Errorf("local media row %d failed independent SHA256 verification", a.SourceID)
		}
		if total > math.MaxInt64-n {
			return nil, errors.New("archive total byte count exceeds int64")
		}
		total += n
	}
	if total != receipt.Bytes {
		return nil, errors.New("archive aggregate byte reconciliation failed")
	}
	return &receipt, nil
}
func mediaArchivePath(dir string, id int64) string {
	return filepath.Join(dir, "objects", strconv.FormatInt(id, 10)+".bin")
}
