//go:build integration

package newapi

import (
	"context"
	"database/sql"
	"os"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"github.com/subosito/gotenv"
)

// This test uses the existing source database read-only. It creates no database,
// container, schema or source fixture, and uses PostgreSQL's actual numeric type
// to verify every real development wallet's forward/reverse conversion.
func TestWalletPlanPostgresRoundTrip(t *testing.T) {
	path := os.Getenv("NEWAPI_SOURCE_ENV_FILE")
	if path == "" {
		t.Skip("set NEWAPI_SOURCE_ENV_FILE to the existing development dotenv file")
	}
	values, err := gotenv.Read(path)
	require.NoError(t, err)
	require.NotEmpty(t, values["SQL_DSN"])
	db, err := sql.Open("postgres", values["SQL_DSN"])
	require.NoError(t, err)
	t.Cleanup(func() { _ = db.Close() })
	ctx, cancel := context.WithTimeout(context.Background(), time.Minute)
	defer cancel()
	inv, err := Collect(ctx, db, "public")
	require.NoError(t, err)
	require.True(t, inv.ReadOnly)
	require.Equal(t, "repeatable read", inv.Isolation)
	plan, err := PlanWallet(inv)
	require.NoError(t, err)
	require.NotEmpty(t, plan.Rows, "real development wallet data is required")
	tx, err := db.BeginTx(ctx, &sql.TxOptions{ReadOnly: true})
	require.NoError(t, err)
	defer tx.Rollback()
	for _, row := range plan.Rows {
		var balanceMatches, principalMatches bool
		err := tx.QueryRowContext(ctx, `SELECT
			$1::numeric(20,8) * $3::numeric = $4::numeric,
			$2::numeric(20,8) * $3::numeric = $5::numeric`,
			row.Balance, row.PrincipalBalance, plan.QuotaPerCredit, row.SourceQuota, row.SourcePrincipal).
			Scan(&balanceMatches, &principalMatches)
		require.NoError(t, err, "PostgreSQL numeric conversion for source user %d", row.UserID)
		assert.True(t, balanceMatches, "balance identity for source user %d", row.UserID)
		assert.True(t, principalMatches, "principal identity for source user %d", row.UserID)
	}
}
