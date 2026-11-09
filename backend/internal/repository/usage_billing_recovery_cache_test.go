//go:build unit

package repository

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"testing"

	"github.com/DATA-DOG/go-sqlmock"
	"github.com/Wei-Shaw/sub2api/internal/service"
	"github.com/stretchr/testify/require"
)

type recoveryCacheFailure struct {
	service.BillingCache
	failed bool
}

func (c *recoveryCacheFailure) InvalidateUserBalance(context.Context, int64) error {
	if c.failed {
		return errors.New("temporary Redis failure")
	}
	return nil
}

func (c *recoveryCacheFailure) InvalidateAPIKeyRateLimit(context.Context, int64) error { return nil }

func TestUsageBillingRecovery_CacheFailureRetainsIntentWithoutRepeatingDebit(t *testing.T) {
	repo, worker, mock := recoveryFixture(t, t.TempDir())
	cache := &recoveryCacheFailure{failed: true}
	worker.cache = cache
	cmd, usage := frozenBillingFixture()
	cmd.Normalize()
	expectRecoveryDebit(mock, cmd)
	expectRecoveryLog(mock)
	mock.ExpectCommit()
	result, err := repo.ApplyWithUsageLog(context.Background(), cmd, usage)
	require.NoError(t, err, "the debit committed; a cache failure is not an unpaid request")
	require.True(t, result.Applied)
	require.True(t, result.CacheUpdatesHandled)
	require.True(t, repo.PendingUsageBilling(cmd.UserID))

	cache.failed = false
	mock.ExpectBegin()
	mock.ExpectQuery("INSERT INTO usage_billing_dedup").WillReturnRows(sqlmock.NewRows([]string{"id"}))
	mock.ExpectQuery("SELECT request_fingerprint FROM usage_billing_dedup").
		WithArgs(cmd.RequestID, cmd.APIKeyID).
		WillReturnRows(sqlmock.NewRows([]string{"request_fingerprint"}).AddRow(cmd.RequestFingerprint))
	expectRecoveryLog(mock)
	mock.ExpectCommit()
	worker.recoverPending(context.Background())
	require.False(t, repo.PendingUsageBilling(cmd.UserID))
	require.NoError(t, mock.ExpectationsWereMet())
}

func TestUsageBillingRecovery_PromotesCompleteIntentInterruptedBeforeRename(t *testing.T) {
	dir := t.TempDir()
	repo, original, mock := recoveryFixture(t, dir)
	cmd, usage := frozenBillingFixture()
	mock.ExpectBegin().WillReturnError(errors.New("database unavailable"))
	_, err := repo.ApplyWithUsageLog(context.Background(), cmd, usage)
	require.Error(t, err)
	name := usageBillingPendingName(cmd)
	require.NoError(t, os.Rename(filepath.Join(original.dir, name), filepath.Join(original.dir, ".pending-crash")))

	restarted, recovery, retryMock := recoveryFixture(t, dir)
	require.True(t, restarted.PendingUsageBilling(cmd.UserID))
	expectRecoveryDebit(retryMock, cmd)
	expectRecoveryLog(retryMock)
	retryMock.ExpectCommit()
	recovery.recoverPending(context.Background())
	require.False(t, restarted.PendingUsageBilling(cmd.UserID))
	require.NoError(t, retryMock.ExpectationsWereMet())
	require.NoError(t, mock.ExpectationsWereMet())
}

func TestUsageBillingRecovery_IncompleteIntentStopsStartupAndIsNotDeleted(t *testing.T) {
	dir := t.TempDir()
	pendingDir := filepath.Join(dir, "usage-billing-pending")
	require.NoError(t, os.MkdirAll(pendingDir, 0o700))
	path := filepath.Join(pendingDir, ".pending-interrupted")
	require.NoError(t, os.WriteFile(path, []byte(`{"command":`), 0o600))
	_, _, err := NewDurableUsageBillingRepository(nil, nil, nil, dir)
	require.ErrorContains(t, err, "requires reconciliation")
	_, err = os.Stat(path)
	require.NoError(t, err, "unreconciled financial evidence must not be discarded")
}
