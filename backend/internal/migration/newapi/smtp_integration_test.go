//go:build integration

package newapi

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"testing"

	"entgo.io/ent/dialect"
	entsql "entgo.io/ent/dialect/sql"
	"github.com/Wei-Shaw/sub2api/ent"
	"github.com/Wei-Shaw/sub2api/internal/handler"
	"github.com/Wei-Shaw/sub2api/internal/repository"
	"github.com/Wei-Shaw/sub2api/internal/service"
	"github.com/gin-gonic/gin"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestNativeSMTPSettingsTransactionPreservesSecretsAndDoesNotActivateRegistration(t *testing.T) {
	ctx, db := nativeMigrationTarget(t)
	client := ent.NewClient(ent.Driver(entsql.OpenDB(dialect.Postgres, db)))
	repo := repository.NewSettingRepository(client)
	before, err := repo.GetAll(ctx)
	require.NoError(t, err)
	require.Empty(t, before[service.SettingKeySMTPHost], "fixture requires the documented development target without an active mail service")
	original := map[string]*service.Setting{}
	for _, key := range smtpSettingKeys() {
		row, err := repo.Get(ctx, key)
		if !errors.Is(err, service.ErrSettingNotFound) {
			require.NoError(t, err)
		}
		original[key] = row
	}
	t.Cleanup(func() {
		ctx := context.Background()
		for key, row := range original {
			if row == nil {
				require.NoError(t, repo.Delete(ctx, key))
			} else {
				_, err := db.ExecContext(ctx, "UPDATE settings SET value=$1, updated_at=$2 WHERE id=$3 AND key=$4", row.Value, row.UpdatedAt, row.ID, key)
				require.NoError(t, err)
			}
		}
		after, err := repo.GetAll(ctx)
		require.NoError(t, err)
		assert.Equal(t, before, after, "restore all original settings; no fixture credentials remain")
	})
	inactive, inactiveMapping := smtpBundleFixture(t, map[string]string{"SMTPServer": "", "SMTPAccount": "", "SMTPToken": "inactive-secret-not-to-copy"})
	inactiveMapping.AuthenticationPolicy = ""
	prepared, err := PrepareSMTPMapping(ctx, db, inactive)
	require.NoError(t, err)
	inactiveMapping.ExpectedCurrentSMTPSHA256 = prepared.ExpectedCurrentSMTPSHA256
	noop, err := ImportSMTP(ctx, db, inactive, inactiveMapping, true)
	require.NoError(t, err)
	assert.True(t, noop.Verified)
	assert.False(t, noop.Configured)
	assert.False(t, noop.Committed, "an absent source SMTP service must not create/reset any native setting")
	after, err := repo.GetAll(ctx)
	require.NoError(t, err)
	assert.Equal(t, before, after)

	b, m := smtpBundleFixture(t, nil)
	prepared, err = PrepareSMTPMapping(ctx, db, b)
	require.NoError(t, err)
	assert.Empty(t, prepared.AuthenticationPolicy, "baseline preparation must not manufacture protocol approval")
	m.ExpectedCurrentSMTPSHA256 = prepared.ExpectedCurrentSMTPSHA256
	checked, err := ImportSMTP(ctx, db, b, m, false)
	require.NoError(t, err)
	assert.True(t, checked.Verified)
	assert.False(t, checked.Committed)
	after, err = repo.GetAll(ctx)
	require.NoError(t, err)
	assert.Equal(t, before, after, "rollback all seven settings, including the password")

	require.NoError(t, repo.Set(ctx, service.SettingKeySMTPHost, "native-operator.example.test"))
	_, err = ImportSMTP(ctx, db, b, m, true)
	require.ErrorContains(t, err, "changed after mapping preparation")
	value, err := repo.GetValue(ctx, service.SettingKeySMTPHost)
	require.NoError(t, err)
	assert.Equal(t, "native-operator.example.test", value)
	if value, ok := before[service.SettingKeySMTPHost]; ok {
		require.NoError(t, repo.Set(ctx, service.SettingKeySMTPHost, value))
	} else {
		require.NoError(t, repo.Delete(ctx, service.SettingKeySMTPHost))
	}
	committed, err := ImportSMTP(ctx, db, b, m, true)
	require.NoError(t, err)
	assert.True(t, committed.Committed)
	assert.False(t, committed.DeliveryTested, "configuration verification is never delivery evidence")
	verified, err := VerifySMTP(ctx, db, b, m)
	require.NoError(t, err)
	assert.Equal(t, committed.SMTPSHA256, verified.SMTPSHA256)
	repeated, err := ImportSMTP(ctx, db, b, m, true)
	require.NoError(t, err)
	assert.False(t, repeated.Committed)
	p, err := PlanSMTP(b, m)
	require.NoError(t, err)
	native, err := service.NewEmailService(repo, nil).GetSMTPConfig(ctx)
	require.NoError(t, err)
	assert.Equal(t, p.Native, *native, "native mail reader must reconstruct exact sender, TLS and credentials")
	after, err = repo.GetAll(ctx)
	require.NoError(t, err)
	expected := map[string]string{}
	for key, value := range before {
		expected[key] = value
	}
	for key, value := range smtpValues(p) {
		expected[key] = value
	}
	assert.Equal(t, expected, after, "only seven SMTP fields may change, never registration, grants, brand or payments")

	h := handler.NewSettingHandler(service.NewSettingService(repo, nil), "migration-fixture")
	router := gin.New()
	router.GET("/api/v1/settings/public", h.GetPublicSettings)
	response := httptest.NewRecorder()
	router.ServeHTTP(response, httptest.NewRequest(http.MethodGet, "/api/v1/settings/public", nil))
	require.Equal(t, http.StatusOK, response.Code)
	for _, value := range []string{p.Native.Host, p.Native.Password, p.Native.Username, p.Native.FromName} {
		assert.NotContains(t, response.Body.String(), value)
	}
	prepared, err = PrepareSMTPMapping(ctx, db, inactive)
	require.NoError(t, err)
	inactiveMapping.ExpectedCurrentSMTPSHA256 = prepared.ExpectedCurrentSMTPSHA256
	_, err = ImportSMTP(ctx, db, inactive, inactiveMapping, true)
	require.ErrorContains(t, err, "source SMTP is unconfigured")
	after, err = repo.GetAll(ctx)
	require.NoError(t, err)
	assert.Equal(t, expected, after, "an empty source is not authority to erase an independently configured native service")

	require.NoError(t, repo.Set(ctx, service.SettingKeySMTPPassword, "drift-secret"))
	_, err = VerifySMTP(ctx, db, b, m)
	require.ErrorContains(t, err, "differ from the reviewed source")
	assert.NotContains(t, err.Error(), "drift-secret")
	assert.NotContains(t, err.Error(), p.Native.Password)
}
