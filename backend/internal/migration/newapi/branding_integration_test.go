//go:build integration

package newapi

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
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

func TestNativeBrandingTransactionAndPublicSettingsPreserveUploadedImage(t *testing.T) {
	ctx, db := nativeMigrationTarget(t)
	client := ent.NewClient(ent.Driver(entsql.OpenDB(dialect.Postgres, db)))
	repo := repository.NewSettingRepository(client)
	before, err := repo.GetAll(ctx)
	require.NoError(t, err)
	original := map[string]*service.Setting{}
	for _, key := range []string{service.SettingKeySiteName, service.SettingKeySiteLogo} {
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
		assert.Equal(t, before, after, "restore original settings; no synthetic brand remains")
	})
	b, _ := brandingBundleFixture(t)
	m, err := PrepareBrandingMapping(ctx, db, b)
	require.NoError(t, err)
	checked, err := ImportBranding(ctx, db, b, *m, false)
	require.NoError(t, err)
	assert.True(t, checked.Verified)
	assert.False(t, checked.Committed)
	after, err := repo.GetAll(ctx)
	require.NoError(t, err)
	assert.Equal(t, before, after, "dry-run must roll back both settings")

	// A later native operator edit invalidates the captured replacement baseline.
	require.NoError(t, repo.Set(ctx, service.SettingKeySiteName, "native-operator-edit"))
	_, err = ImportBranding(ctx, db, b, *m, true)
	require.ErrorContains(t, err, "changed after mapping preparation")
	name, err := repo.GetValue(ctx, service.SettingKeySiteName)
	require.NoError(t, err)
	assert.Equal(t, "native-operator-edit", name)
	if value, ok := before[service.SettingKeySiteName]; ok {
		require.NoError(t, repo.Set(ctx, service.SettingKeySiteName, value))
	} else {
		require.NoError(t, repo.Delete(ctx, service.SettingKeySiteName))
	}
	committed, err := ImportBranding(ctx, db, b, *m, true)
	require.NoError(t, err)
	assert.True(t, committed.Committed)
	verified, err := VerifyBranding(ctx, db, b, *m)
	require.NoError(t, err)
	assert.Equal(t, committed.BrandingSHA256, verified.BrandingSHA256)
	repeated, err := ImportBranding(ctx, db, b, *m, true)
	require.NoError(t, err)
	assert.False(t, repeated.Committed, "identical repeated import only verifies")
	settings := service.NewSettingService(repo, nil)
	h := handler.NewSettingHandler(settings, "migration-fixture")
	router := gin.New()
	router.GET("/api/v1/settings/public", h.GetPublicSettings)
	response := httptest.NewRecorder()
	router.ServeHTTP(response, httptest.NewRequest(http.MethodGet, "/api/v1/settings/public", nil))
	require.Equal(t, http.StatusOK, response.Code)
	var payload struct {
		Data struct {
			SiteName string `json:"site_name"`
			SiteLogo string `json:"site_logo"`
		} `json:"data"`
	}
	require.NoError(t, json.Unmarshal(response.Body.Bytes(), &payload))
	assert.Equal(t, "迁移品牌 / Brand", payload.Data.SiteName)
	logo, err := base64.StdEncoding.DecodeString(strings.TrimPrefix(payload.Data.SiteLogo, "data:image/svg+xml;base64,"))
	require.NoError(t, err)
	assert.Equal(t, brandingFixtureSVG, string(logo))
	assert.NotContains(t, payload.Data.SiteLogo, "/old-api-logo")
	injection, err := settings.GetPublicSettingsForInjection(ctx)
	require.NoError(t, err)
	raw, err := json.Marshal(injection)
	require.NoError(t, err)
	assert.Contains(t, string(raw), `"site_name":"迁移品牌 / Brand"`)
	assert.Contains(t, string(raw), `"site_logo":"data:image/svg+xml;base64,`)
	assert.NotContains(t, response.Body.String(), "not-part-of-branding")
	after, err = repo.GetAll(ctx)
	require.NoError(t, err)
	expected := map[string]string{}
	for key, value := range before {
		expected[key] = value
	}
	expected[service.SettingKeySiteName] = payload.Data.SiteName
	expected[service.SettingKeySiteLogo] = payload.Data.SiteLogo
	assert.Equal(t, expected, after, "only the two native branding settings may change")
	// Independent verification detects logo loss even when the title survives.
	require.NoError(t, repo.Set(ctx, service.SettingKeySiteLogo, ""))
	_, err = VerifyBranding(ctx, db, b, *m)
	require.ErrorContains(t, err, "differs from the reviewed source")
}
