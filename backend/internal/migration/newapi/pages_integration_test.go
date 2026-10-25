//go:build integration

package newapi

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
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

func TestNativePagesPreserveMenusRollbackFilesAndServeExactMarkdown(t *testing.T) {
	root := os.Getenv("NEWAPI_MIGRATION_FILE_TEST_ROOT")
	if root == "" {
		t.Skip("provide a repository-local private file fixture directory")
	}
	ctx, db := nativeMigrationTarget(t)
	dir, err := os.MkdirTemp(root, "native-page-contract-")
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, os.RemoveAll(dir)) })
	client := ent.NewClient(ent.Driver(entsql.OpenDB(dialect.Postgres, db)))
	repo := repository.NewSettingRepository(client)
	before, err := repo.GetValue(ctx, service.SettingKeyCustomMenuItems)
	missing := errors.Is(err, service.ErrSettingNotFound)
	if !missing {
		require.NoError(t, err)
	} else {
		before = "[]"
	}
	t.Cleanup(func() {
		cleanup := context.Background()
		if missing {
			require.NoError(t, repo.Delete(cleanup, service.SettingKeyCustomMenuItems))
		} else {
			require.NoError(t, repo.Set(cleanup, service.SettingKeyCustomMenuItems, before))
		}
	})
	var entries []json.RawMessage
	require.NoError(t, json.Unmarshal([]byte(before), &entries))
	// Unknown fields of unrelated menu entries must survive the migration too.
	untouched := json.RawMessage(`{"id":"migration-fixture-existing","label":"Existing","url":"https://example.test","visibility":"user","sort_order":5,"future_native_field":{"keep":true}}`)
	entries = append(entries, untouched)
	initial, err := json.Marshal(entries)
	require.NoError(t, err)
	require.NoError(t, repo.Set(ctx, service.SettingKeyCustomMenuItems, string(initial)))
	b, m := pagesBundleFixture(t)
	p, err := PlanPages(b, m)
	require.NoError(t, err)
	require.True(t, p.Ready)
	// Exercise the target owner with fixture IDs, without replacing real guide
	// entries/files or creating a second database/schema/service topology.
	for i := range p.Pages {
		p.Pages[i].Menu.ID = "migration-fixture-" + p.Pages[i].Menu.ID
		p.Pages[i].Menu.PageSlug = p.Pages[i].Menu.ID
	}
	receipt, err := importNativePages(ctx, db, dir, p, false)
	require.NoError(t, err)
	assert.True(t, receipt.Verified)
	assert.False(t, receipt.Committed)
	after, err := repo.GetValue(ctx, service.SettingKeyCustomMenuItems)
	require.NoError(t, err)
	assert.JSONEq(t, string(initial), after)
	for _, page := range p.Pages {
		_, err = os.Stat(filepath.Join(dir, "pages", page.Menu.PageSlug+".md"))
		assert.True(t, os.IsNotExist(err))
	}
	// Fail on the SECOND real file reservation after the first was written.
	collision := filepath.Join(dir, "pages", p.Pages[1].Menu.PageSlug+".md")
	require.NoError(t, os.WriteFile(collision, []byte("existing owned content"), 0644))
	_, err = importNativePages(ctx, db, dir, p, true)
	require.ErrorContains(t, err, "without overwrite")
	_, err = os.Stat(filepath.Join(dir, "pages", p.Pages[0].Menu.PageSlug+".md"))
	assert.True(t, os.IsNotExist(err))
	preserved, err := os.ReadFile(collision)
	require.NoError(t, err)
	assert.Equal(t, "existing owned content", string(preserved))
	require.NoError(t, os.Remove(collision))
	after, err = repo.GetValue(ctx, service.SettingKeyCustomMenuItems)
	require.NoError(t, err)
	assert.JSONEq(t, string(initial), after)
	receipt, err = importNativePages(ctx, db, dir, p, true)
	require.NoError(t, err)
	assert.True(t, receipt.Committed)
	receipt, err = importNativePages(ctx, db, dir, p, true)
	require.NoError(t, err)
	assert.False(t, receipt.Committed, "identical repeat only verifies")
	after, err = repo.GetValue(ctx, service.SettingKeyCustomMenuItems)
	require.NoError(t, err)
	require.NoError(t, json.Unmarshal([]byte(after), &entries))
	assert.JSONEq(t, string(untouched), string(entries[len(entries)-3]))
	h := handler.NewPageHandler(dir, service.NewSettingService(repo, nil))
	router := gin.New()
	router.GET("/api/v1/pages/:slug", h.GetPageContent)
	for _, page := range p.Pages {
		response := httptest.NewRecorder()
		router.ServeHTTP(response, httptest.NewRequest(http.MethodGet, "/api/v1/pages/"+page.Menu.PageSlug, nil))
		assert.Equal(t, http.StatusOK, response.Code)
		assert.Equal(t, page.Markdown, response.Body.String())
		assert.Contains(t, response.Header().Get("Content-Type"), "text/markdown")
	}
	response := httptest.NewRecorder()
	router.ServeHTTP(response, httptest.NewRequest(http.MethodGet, "/api/v1/pages/unconfigured", nil))
	assert.Equal(t, http.StatusNotFound, response.Code)
	require.NoError(t, os.WriteFile(filepath.Join(dir, "pages", p.Pages[0].Menu.PageSlug+".md"), []byte("modified"), 0644))
	_, err = verifyPages(ctx, repo, dir, p)
	require.ErrorContains(t, err, "differs from reviewed content")
}
