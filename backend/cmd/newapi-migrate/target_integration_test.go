//go:build integration

package main

import (
	"bytes"
	"context"
	"database/sql"
	"encoding/json"
	"os"
	"testing"
	"time"

	"github.com/lib/pq"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestNativeTargetVerificationConnectionsRejectWrites(t *testing.T) {
	if os.Getenv("NEWAPI_MIGRATION_TARGET_TEST") != "1" {
		t.Skip("requires the existing authorized sub2api_dev target")
	}
	t.Chdir("../..")
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	options := migrationTargetOptions{Environment: "development"}
	target, err := openMigrationTarget(ctx, options, targetReadOnly)
	require.NoError(t, err)
	t.Cleanup(func() { target.db.Close() })
	assert.Equal(t, "sub2api_dev", target.identity.Database)
	assert.True(t, target.identity.SessionReadOnly)
	// Hold one pool connection while obtaining another. Both must inherit the
	// read-only startup setting, not just the initial identity-check session.
	first, err := target.db.Conn(ctx)
	require.NoError(t, err)
	defer first.Close()
	second, err := target.db.Conn(ctx)
	require.NoError(t, err)
	defer second.Close()
	for _, conn := range []*sql.Conn{first, second} {
		var readOnly bool
		require.NoError(t, conn.QueryRowContext(ctx, `SELECT current_setting('transaction_read_only')='on'`).Scan(&readOnly))
		assert.True(t, readOnly)
		// Even zero affected rows is a write command; PostgreSQL must reject it.
		_, err := conn.ExecContext(ctx, `UPDATE users SET balance=balance WHERE false`)
		var pgErr *pq.Error
		require.ErrorAs(t, err, &pgErr)
		assert.Equal(t, pq.ErrorCode("25006"), pgErr.Code)
	}
	writer, err := openMigrationTarget(ctx, options, targetWrite)
	require.NoError(t, err)
	defer writer.db.Close()
	assert.False(t, writer.identity.SessionReadOnly)
	tx, err := writer.db.BeginTx(ctx, nil)
	require.NoError(t, err)
	defer tx.Rollback()
	result, err := tx.ExecContext(ctx, `UPDATE users SET balance=balance WHERE false`)
	require.NoError(t, err)
	affected, err := result.RowsAffected()
	require.NoError(t, err)
	assert.Zero(t, affected)
	require.NoError(t, tx.Rollback())
}

func TestNativeTargetCLIReportsIndependentRoutingVerification(t *testing.T) {
	if os.Getenv("NEWAPI_MIGRATION_TARGET_TEST") != "1" {
		t.Skip("requires the existing authorized sub2api_dev target")
	}
	bundle, mapping := os.Getenv("NEWAPI_ROUTING_BUNDLE_FILE"), os.Getenv("NEWAPI_ROUTING_MAPPING_FILE")
	if bundle == "" && mapping == "" {
		t.Skip("set NEWAPI_ROUTING_BUNDLE_FILE and NEWAPI_ROUTING_MAPPING_FILE for existing private routing verification")
	}
	require.NotEmpty(t, bundle)
	require.NotEmpty(t, mapping)
	t.Chdir("../..")
	var out, errOut bytes.Buffer
	require.NoError(t, run([]string{"-data-action", "verify-routing", "-bundle-file", bundle, "-mapping-file", mapping}, &out, &errOut))
	var report struct {
		Target targetIdentity `json:"target"`
		Result struct {
			Verified  bool `json:"verified"`
			Committed bool `json:"committed_by_this_operation"`
		} `json:"result"`
	}
	require.NoError(t, json.Unmarshal(out.Bytes(), &report))
	assert.Equal(t, "development", report.Target.Environment)
	assert.Equal(t, "sub2api_dev", report.Target.Database)
	assert.Equal(t, targetReadOnly, report.Target.Access)
	assert.True(t, report.Target.SessionReadOnly)
	assert.True(t, report.Result.Verified)
	assert.False(t, report.Result.Committed)
}
