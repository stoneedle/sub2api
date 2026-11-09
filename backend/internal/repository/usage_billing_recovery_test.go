//go:build unit

package repository

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"testing"

	"github.com/DATA-DOG/go-sqlmock"
	"github.com/stretchr/testify/require"

	"github.com/Wei-Shaw/sub2api/internal/service"
)

func recoveryFixture(t *testing.T, dir string) (*usageBillingRepository, *UsageBillingRecovery, sqlmock.Sqlmock) {
	t.Helper()
	db, mock, err := sqlmock.New()
	require.NoError(t, err)
	t.Cleanup(func() { _ = db.Close() })
	repo, recovery, err := NewDurableUsageBillingRepository(nil, db, nil, dir)
	require.NoError(t, err)
	return repo.(*usageBillingRepository), recovery, mock
}

func frozenBillingFixture() (*service.UsageBillingCommand, *service.UsageLog) {
	cmd := &service.UsageBillingCommand{
		RequestID: "usage-recovery-request", APIKeyID: 11, UserID: 22, AccountID: 33,
		BalanceCost: 1.25,
	}
	usage := &service.UsageLog{
		RequestID: cmd.RequestID, UserID: cmd.UserID, APIKeyID: cmd.APIKeyID,
		AccountID: cmd.AccountID, Model: "a-model", InputTokens: 100, OutputTokens: 20,
		TotalCost: 1.25, ActualCost: 1.25, RateMultiplier: 1,
	}
	return cmd, usage
}

func expectRecoveryDebit(mock sqlmock.Sqlmock, cmd *service.UsageBillingCommand) {
	mock.ExpectBegin()
	mock.ExpectQuery("INSERT INTO usage_billing_dedup").
		WithArgs(cmd.RequestID, cmd.APIKeyID, cmd.RequestFingerprint).
		WillReturnRows(sqlmock.NewRows([]string{"id"}).AddRow(1))
	mock.ExpectQuery("SELECT request_fingerprint FROM usage_billing_dedup_archive").
		WithArgs(cmd.RequestID, cmd.APIKeyID).
		WillReturnRows(sqlmock.NewRows([]string{"request_fingerprint"}))
	if cmd.BalanceCost > 0 {
		mock.ExpectQuery(conditionalBalanceDeductSQL).
			WithArgs(cmd.BalanceCost, cmd.UserID).
			WillReturnRows(sqlmock.NewRows([]string{"balance"}).AddRow(98.75))
	}
}

func expectRecoveryLog(mock sqlmock.Sqlmock) {
	mock.ExpectExec("INSERT INTO usage_logs").WillReturnResult(sqlmock.NewResult(1, 1))
}

func TestUsageBillingRecovery_RestartUsesFrozenFactsAndDebitsOnce(t *testing.T) {
	dir := t.TempDir()
	repo, recovery, mock := recoveryFixture(t, dir)
	cmd, usage := frozenBillingFixture()
	usage.APIKey = &service.APIKey{Key: "secret-not-to-be-persisted"}
	usage.Account = &service.Account{Credentials: map[string]any{"api_key": "another-secret"}}
	mock.ExpectBegin().WillReturnError(errors.New("temporary database outage"))
	_, err := repo.ApplyWithUsageLog(context.Background(), cmd, usage)
	require.Error(t, err)
	require.True(t, repo.PendingUsageBilling(cmd.UserID))
	name := usageBillingPendingName(cmd)
	data, err := os.ReadFile(filepath.Join(recovery.dir, name))
	require.NoError(t, err)
	require.NotContains(t, string(data), "secret-not-to-be-persisted")
	require.NotContains(t, string(data), "another-secret")
	require.NoError(t, mock.ExpectationsWereMet())

	// A new repository instance has no pricing services, account credentials or
	// original request object. Its on-disk accounting facts must suffice.
	restarted, worker, retryMock := recoveryFixture(t, dir)
	require.True(t, restarted.PendingUsageBilling(cmd.UserID))
	expectRecoveryDebit(retryMock, cmd)
	expectRecoveryLog(retryMock)
	retryMock.ExpectCommit()
	worker.recoverPending(context.Background())
	require.False(t, restarted.PendingUsageBilling(cmd.UserID))
	_, err = os.Stat(filepath.Join(worker.dir, name))
	require.ErrorIs(t, err, os.ErrNotExist)
	worker.recoverPending(context.Background())
	require.NoError(t, retryMock.ExpectationsWereMet())
}

func TestUsageBillingRecovery_UnknownCommitOutcomeDoesNotDebitAgain(t *testing.T) {
	dir := t.TempDir()
	repo, _, mock := recoveryFixture(t, dir)
	cmd, usage := frozenBillingFixture()
	cmd.Normalize()
	expectRecoveryDebit(mock, cmd)
	expectRecoveryLog(mock)
	mock.ExpectCommit().WillReturnError(errors.New("commit acknowledgement lost"))
	_, err := repo.ApplyWithUsageLog(context.Background(), cmd, usage)
	require.Error(t, err)
	require.True(t, repo.PendingUsageBilling(cmd.UserID))
	require.NoError(t, mock.ExpectationsWereMet())

	restarted, worker, retryMock := recoveryFixture(t, dir)
	retryMock.ExpectBegin()
	retryMock.ExpectQuery("INSERT INTO usage_billing_dedup").
		WillReturnRows(sqlmock.NewRows([]string{"id"}))
	retryMock.ExpectQuery("SELECT request_fingerprint FROM usage_billing_dedup").
		WithArgs(cmd.RequestID, cmd.APIKeyID).
		WillReturnRows(sqlmock.NewRows([]string{"request_fingerprint"}).AddRow(cmd.RequestFingerprint))
	// No second debit, key quota or account quota mutation is permitted. The
	// usage upsert is safe even when the first commit already wrote that row.
	expectRecoveryLog(retryMock)
	retryMock.ExpectCommit()
	worker.recoverPending(context.Background())
	require.False(t, restarted.PendingUsageBilling(cmd.UserID))
	require.NoError(t, retryMock.ExpectationsWereMet())
}

func TestUsageBillingRecovery_LogFailureRollsBackDebitAndRetainsIntent(t *testing.T) {
	dir := t.TempDir()
	repo, worker, mock := recoveryFixture(t, dir)
	cmd, usage := frozenBillingFixture()
	cmd.Normalize()
	expectRecoveryDebit(mock, cmd)
	mock.ExpectExec("INSERT INTO usage_logs").WillReturnError(errors.New("temporary usage row failure"))
	mock.ExpectRollback()
	_, err := repo.ApplyWithUsageLog(context.Background(), cmd, usage)
	require.Error(t, err)
	require.True(t, repo.PendingUsageBilling(cmd.UserID))

	expectRecoveryDebit(mock, cmd)
	expectRecoveryLog(mock)
	mock.ExpectCommit()
	worker.recoverPending(context.Background())
	require.False(t, repo.PendingUsageBilling(cmd.UserID))
	require.NoError(t, mock.ExpectationsWereMet())
}

func TestUsageBillingRecovery_ExplicitFreeUsageIsStillRecoverable(t *testing.T) {
	dir := t.TempDir()
	repo, worker, mock := recoveryFixture(t, dir)
	cmd, usage := frozenBillingFixture()
	cmd.BalanceCost, usage.ActualCost, usage.TotalCost = 0, 0, 0
	mock.ExpectBegin().WillReturnError(errors.New("database outage"))
	_, err := repo.ApplyWithUsageLog(context.Background(), cmd, usage)
	require.Error(t, err)

	expectRecoveryDebit(mock, cmd)
	expectRecoveryLog(mock)
	mock.ExpectCommit()
	worker.recoverPending(context.Background())
	require.False(t, repo.PendingUsageBilling(cmd.UserID))
	require.NoError(t, mock.ExpectationsWereMet())
}
