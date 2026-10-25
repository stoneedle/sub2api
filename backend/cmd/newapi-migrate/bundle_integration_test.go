//go:build integration

package main

import (
	"bytes"
	"context"
	"errors"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/Wei-Shaw/sub2api/internal/migration/newapi"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

type archiveFailingWriter struct {
	remaining int
	written   int
	failure   error
}

func (w *archiveFailingWriter) Write(p []byte) (int, error) {
	n := len(p)
	if n > w.remaining {
		n = w.remaining
	}
	w.remaining -= n
	w.written += n
	if n < len(p) {
		return n, w.failure
	}
	return n, nil
}

func TestNativeSourceBundleStreamsCompleteDevelopmentSnapshotAndCleansFailures(t *testing.T) {
	source, root := os.Getenv("NEWAPI_SOURCE_ENV_FILE"), os.Getenv("NEWAPI_MIGRATION_FILE_TEST_ROOT")
	if source == "" || root == "" {
		t.Skip("requires existing read-only development source and repository-local private file root")
	}
	dir, err := os.MkdirTemp(root, "source-bundle-stream-")
	require.NoError(t, err)
	t.Cleanup(func() { os.RemoveAll(dir) })
	path := filepath.Join(dir, "private-source.json")
	var stdout, stderr bytes.Buffer
	require.NoError(t, run([]string{"-export-source", source, "-out", path}, &stdout, &stderr))
	assert.Empty(t, stdout.String(), "private archive must not leak to stdout")
	b, err := newapi.OpenBundle(path)
	require.NoError(t, err)
	t.Cleanup(func() { b.Close() })
	require.NoError(t, b.Validate())
	assert.Equal(t, "new-api-alipay-debug", b.Inventory.Database)
	assert.True(t, b.Inventory.ReadOnly)
	assert.Equal(t, "repeatable read", b.Inventory.Isolation)
	assert.Len(t, b.Tables, 40)
	assert.Positive(t, b.Inventory.RowCounts["logs"], "real history must be present, not dropped for a small core snapshot")
	_, err = b.Fingerprint()
	require.NoError(t, err)
	_, err = newapi.PlanWallet(b.Inventory)
	require.NoError(t, err)
	// Exercise the actual second-stage loader, not only the export/header path.
	report := filepath.Join(dir, "obligations.json")
	require.NoError(t, run([]string{"-data-action", "plan-obligations", "-bundle-file", path, "-out", report}, &stdout, &stderr))
	require.NoError(t, b.Close())
	_, err = b.Fingerprint()
	require.Error(t, err, "the archive lifecycle must remain explicit, not secretly materialized")
	// A real source transaction with a failing sink must rollback/release its
	// single source connection and propagate the I/O failure, not report success.
	db, err := openSourceFromFile(source)
	require.NoError(t, err)
	defer db.Close()
	ctx, cancel := context.WithTimeout(context.Background(), time.Minute)
	defer cancel()
	failure := errors.New("synthetic private archive disk write failure")
	sink := &archiveFailingWriter{remaining: 1024, failure: failure}
	err = newapi.Export(ctx, db, "public", sink)
	require.ErrorIs(t, err, failure)
	assert.Positive(t, sink.written)
	var one int
	require.NoError(t, db.QueryRowContext(ctx, "SELECT 1").Scan(&one))
	assert.Equal(t, 1, one)
	// CLI reservation must disappear on a genuine source-query failure as well.
	failed := filepath.Join(dir, "must-not-survive.json")
	err = run([]string{"-export-source", source, "-source-schema", "migration_absent_contract_schema", "-out", failed}, &stdout, &stderr)
	require.ErrorContains(t, err, "private source export failed")
	_, err = os.Stat(failed)
	require.ErrorIs(t, err, os.ErrNotExist)
	assert.Empty(t, stdout.String())
}
