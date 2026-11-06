//go:build integration

package newapi

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"io"
	"os"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestMediaArchiveProvesBytesAndOriginalOwnershipWithoutSourceMutation(t *testing.T) {
	root := os.Getenv("NEWAPI_MIGRATION_FILE_TEST_ROOT")
	if root == "" {
		t.Skip("provide a repository-local private file fixture directory")
	}
	parent, err := os.MkdirTemp(root, "media-export-contract-")
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, os.RemoveAll(parent)) })
	b, _ := userBundleFixture(t)
	content := []byte("immutable source object bytes")
	sum := sha256.Sum256(content)
	task := int64(100)
	obligationRows(t, &b, "media_assets", sourceMediaAsset{ID: 1, AssetID: "source-asset", UserID: 1, TaskID: &task, ObjectKey: "do-not-use-as-local-path/../../source-object", State: "ready", Size: int64(len(content)), SHA256: hex.EncodeToString(sum[:]), MimeType: "image/png", Kind: "image", ObjectCreatedAt: 1, ExpiresAt: 1})
	// Source GET is the only injected seam. There is deliberately no source
	// PUT/DELETE/lifecycle method available to the archive implementation.
	get := func(context.Context, string) (io.ReadCloser, error) {
		return io.NopCloser(bytes.NewReader(content)), nil
	}
	dir := filepath.Join(parent, "archive")
	receipt, err := ExportMediaObjects(context.Background(), b, dir, get)
	require.NoError(t, err)
	assert.True(t, receipt.Verified)
	assert.False(t, receipt.NativeOwnershipImported)
	assert.Equal(t, int64(len(content)), receipt.Bytes)
	verified, err := VerifyMediaExport(b, dir)
	require.NoError(t, err)
	assert.Equal(t, receipt.BundleSHA256, verified.BundleSHA256)
	assert.Equal(t, int64(1), verified.Objects[0].UserID)
	assert.Equal(t, "task-owned-no-expiry", verified.Objects[0].Lifetime)
	_, err = ExportMediaObjects(context.Background(), b, dir, get)
	require.ErrorContains(t, err, "reserve new private media directory")
	// Same length but different bytes must fail, not trust size or manifest flags.
	damaged := append([]byte{}, content...)
	damaged[0] ^= 1
	require.NoError(t, os.WriteFile(mediaArchivePath(dir, 1), damaged, 0600))
	_, err = VerifyMediaExport(b, dir)
	require.ErrorContains(t, err, "SHA256")
	failed := filepath.Join(parent, "failed-export")
	_, err = ExportMediaObjects(context.Background(), b, failed, func(context.Context, string) (io.ReadCloser, error) {
		return io.NopCloser(bytes.NewReader(damaged)), nil
	})
	require.ErrorContains(t, err, "SHA256 mismatch")
	_, err = os.Stat(failed)
	assert.True(t, os.IsNotExist(err), "failed self-owned export must not leave a completed or partial archive")
}
