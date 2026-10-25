//go:build integration

package newapi

import (
	"context"
	"database/sql"
	"os"
	"testing"
	"time"

	"github.com/Wei-Shaw/sub2api/internal/config"
	"github.com/lib/pq"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// Uses the already authorized native sub2api_dev database, not another DB or
// service. Synthetic target fixtures are explicitly cleaned by their receipt
// IDs; they are not mappings for the real source users who lack email.
func TestNativeUserImportTransactionAndReconciliation(t *testing.T) {
	if os.Getenv("NEWAPI_MIGRATION_TARGET_TEST") != "1" {
		t.Skip("set NEWAPI_MIGRATION_TARGET_TEST=1 to use the existing empty native development user domain")
	}
	cwd, err := os.Getwd()
	require.NoError(t, err)
	require.NoError(t, os.Chdir("../../.."))
	defer func() { require.NoError(t, os.Chdir(cwd)) }()
	cfg, err := config.Load()
	require.NoError(t, err)
	require.Equal(t, "sub2api_dev", cfg.Database.DBName)
	require.Equal(t, "debug", cfg.Server.Mode)
	require.Contains(t, []string{"localhost", "127.0.0.1", "::1"}, cfg.Database.Host)
	db, err := sql.Open("postgres", cfg.Database.DSNWithTimezone(cfg.Timezone))
	require.NoError(t, err)
	defer db.Close()
	ctx, cancel := context.WithTimeout(context.Background(), time.Minute)
	defer cancel()
	var before int
	require.NoError(t, db.QueryRowContext(ctx, "SELECT count(*) FROM users").Scan(&before))
	require.Zero(t, before, "test must never clear existing native users")
	b, m := userBundleFixture(t)

	// The successful dry run traverses native creation, email identities, exact
	// numeric writes and reads, then leaves no application rows behind.
	receipt, err := ImportUsers(ctx, db, b, m, false)
	require.NoError(t, err)
	assert.False(t, receipt.Committed)
	assert.True(t, receipt.Verified)
	assert.Len(t, receipt.UserIDs, 2)
	require.NoError(t, db.QueryRowContext(ctx, "SELECT count(*) FROM users").Scan(&before))
	require.Zero(t, before)

	// Source user 1 is inserted and funded first. The second user then violates
	// a REAL native FK through the existing group-grant repository path.
	broken := m
	broken.Users = append([]UserIdentity(nil), m.Users...)
	broken.Users[1].AllowedGroupIDs = []int64{9223372036854775807}
	_, err = ImportUsers(ctx, db, b, broken, true)
	require.Error(t, err)
	var pgErr *pq.Error
	require.ErrorAs(t, err, &pgErr)
	assert.Equal(t, pq.ErrorCode("23503"), pgErr.Code)
	for _, table := range []string{"users", "auth_identities", "user_allowed_groups"} {
		require.NoError(t, db.QueryRowContext(ctx, "SELECT count(*) FROM "+table).Scan(&before))
		assert.Zero(t, before, "mid-import failure must roll back %s, including earlier wallets", table)
	}

	// Commit once, verify independently, then prove a second import cannot
	// recreate owners or credit balances a second time.
	receipt, err = ImportUsers(ctx, db, b, m, true)
	require.NoError(t, err)
	ids := []int64{}
	for _, id := range receipt.UserIDs {
		ids = append(ids, id)
	}
	defer func() {
		result, err := db.ExecContext(context.Background(), `DELETE FROM users WHERE id=ANY($1) AND email=ANY($2)`, pq.Array(ids), pq.Array([]string{"migration-owner@example.test", "migration-disabled@example.test"}))
		require.NoError(t, err)
		n, err := result.RowsAffected()
		require.NoError(t, err)
		assert.Equal(t, int64(2), n)
	}()
	assert.True(t, receipt.Committed)
	verified, err := VerifyUsers(ctx, db, b, m)
	require.NoError(t, err)
	assert.Equal(t, receipt.UserIDs, verified.UserIDs)
	assert.Equal(t, "0.14000000", verified.ImportedBalance)
	assert.Equal(t, "0.07000000", verified.ArchivedBalance)
	_, err = ImportUsers(ctx, db, b, m, true)
	require.ErrorContains(t, err, "refusing duplicate import")
	_, err = VerifyUsers(ctx, db, b, m)
	require.NoError(t, err, "rejected duplicate did not change any wallet or identity")
	_, err = db.ExecContext(ctx, `UPDATE users SET deleted_at=NOW() WHERE id=ANY($1)`, pq.Array(ids))
	require.NoError(t, err)
	_, err = ImportUsers(ctx, db, b, m, true)
	require.ErrorContains(t, err, "refusing duplicate import", "a soft-deleted native population is not an empty migration target")
	_, err = db.ExecContext(ctx, `UPDATE users SET deleted_at=NULL WHERE id=ANY($1)`, pq.Array(ids))
	require.NoError(t, err)
	_, err = VerifyUsers(ctx, db, b, m)
	require.NoError(t, err)
}
