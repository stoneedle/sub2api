//go:build integration

package newapi

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"entgo.io/ent/dialect"
	entsql "entgo.io/ent/dialect/sql"
	"github.com/Wei-Shaw/sub2api/ent"
	"github.com/Wei-Shaw/sub2api/internal/handler"
	"github.com/Wei-Shaw/sub2api/internal/handler/dto"
	"github.com/Wei-Shaw/sub2api/internal/repository"
	"github.com/Wei-Shaw/sub2api/internal/server/middleware"
	"github.com/Wei-Shaw/sub2api/internal/service"
	"github.com/gin-gonic/gin"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestNativePublicAnnouncementsPreserveContentTimeAndPrivateAudience(t *testing.T) {
	ctx, db := nativeMigrationTarget(t)
	c := ent.NewClient(ent.Driver(entsql.OpenDB(dialect.Postgres, db)))
	count, err := c.Announcement.Query().Count(ctx)
	require.NoError(t, err)
	require.Zero(t, count, "this fixture requires the still-empty preactivation announcement domain")
	t.Cleanup(func() {
		ctx := context.Background()
		rows, err := c.Announcement.Query().All(ctx)
		require.NoError(t, err)
		for _, row := range rows {
			require.Contains(t, row.Content, announcementFixtureMarker, "never remove unrelated target content")
			require.NoError(t, c.Announcement.DeleteOneID(row.ID).Exec(ctx))
		}
	})
	b, m := announcementBundleFixture(t, false)
	archived, err := ImportAnnouncements(ctx, db, b, m, false)
	require.NoError(t, err)
	assert.Zero(t, archived.PublicCount)
	assert.False(t, archived.Committed)
	b, m = announcementBundleFixture(t, true)
	checked, err := ImportAnnouncements(ctx, db, b, m, false)
	require.NoError(t, err)
	assert.Equal(t, 4, checked.PublicCount)
	assert.False(t, checked.Committed)
	count, err = c.Announcement.Query().Count(ctx)
	require.NoError(t, err)
	assert.Zero(t, count, "native creates and original dates roll back together")
	committed, err := ImportAnnouncements(ctx, db, b, m, true)
	require.NoError(t, err)
	assert.True(t, committed.Committed)
	verified, err := VerifyAnnouncements(ctx, db, b, m)
	require.NoError(t, err)
	assert.Equal(t, committed.AnnouncementIDs, verified.AnnouncementIDs)
	_, err = ImportAnnouncements(ctx, db, b, m, true)
	require.ErrorContains(t, err, "not empty")

	repo := repository.NewAnnouncementRepository(c)
	svc := service.NewAnnouncementService(repo, nil, nil, nil)
	h := handler.NewAnnouncementHandler(svc)
	router := gin.New()
	router.GET("/api/v1/announcements/public", h.ListPublic)
	jwt := gin.HandlerFunc(middleware.NewJWTAuthMiddleware(nil, nil, nil, nil))
	router.GET("/api/v1/announcements", jwt, h.List)
	router.POST("/api/v1/announcements/:id/read", jwt, h.MarkRead)
	getPublic := func() []dto.PublicAnnouncement {
		r := httptest.NewRecorder()
		router.ServeHTTP(r, httptest.NewRequest(http.MethodGet, "/api/v1/announcements/public", nil))
		require.Equal(t, http.StatusOK, r.Code)
		var envelope struct {
			Data []dto.PublicAnnouncement `json:"data"`
		}
		require.NoError(t, json.Unmarshal(r.Body.Bytes(), &envelope))
		for _, field := range []string{"targeting", "created_by", "updated_by", "read_at", "notify_mode", "is_read"} {
			assert.NotContains(t, r.Body.String(), `"`+field+`":`)
		}
		return envelope.Data
	}
	public := getPublic()
	require.Len(t, public, 4)
	for i, index := range []int{3, 0, 1, 2} {
		assert.Equal(t, committed.AnnouncementIDs[index], public[i].ID)
	}
	assert.Equal(t, 2099, public[0].CreatedAt.Year(), "future source display date is not a future schedule")
	assert.Contains(t, public[1].Content, "联系管理员")
	for _, request := range []*http.Request{
		httptest.NewRequest(http.MethodGet, "/api/v1/announcements", nil),
		httptest.NewRequest(http.MethodPost, "/api/v1/announcements/1/read", nil),
	} {
		r := httptest.NewRecorder()
		router.ServeHTTP(r, request)
		assert.Equal(t, http.StatusUnauthorized, r.Code)
	}

	// More than the existing active-list limit of private notices cannot hide
	// older public notices. Empty targeting remains signed-in-only.
	bulk := make([]*ent.AnnouncementCreate, 201)
	for i := range bulk {
		bulk[i] = c.Announcement.Create().SetTitle("private").SetContent(announcementFixtureMarker + "private").SetStatus(service.AnnouncementStatusActive)
	}
	_, err = c.Announcement.CreateBulk(bulk...).Save(ctx)
	require.NoError(t, err)
	now := time.Now()
	future, past := now.Add(24*time.Hour), now.Add(-24*time.Hour)
	for _, input := range []service.CreateAnnouncementInput{
		{Title: "draft", Status: service.AnnouncementStatusDraft},
		{Title: "scheduled", Status: service.AnnouncementStatusActive, StartsAt: &future},
		{Title: "expired", Status: service.AnnouncementStatusActive, EndsAt: &past},
	} {
		input.Content, input.Targeting = announcementFixtureMarker+"not-public", service.AnnouncementTargeting{Public: true}
		_, err := svc.Create(ctx, &input)
		require.NoError(t, err)
	}
	targeted := service.AnnouncementTargeting{Public: true, AnyOf: []service.AnnouncementConditionGroup{{AllOf: []service.AnnouncementCondition{{Type: "balance", Operator: "gte", Value: 1}}}}}
	_, err = svc.Create(ctx, &service.CreateAnnouncementInput{Title: "targeted", Content: announcementFixtureMarker + "targeted", Targeting: targeted})
	require.ErrorIs(t, err, service.ErrAnnouncementInvalidTarget)
	// Even malformed data inserted outside the native service must not leak.
	_, err = c.Announcement.Create().SetTitle("targeted-secret").SetContent(announcementFixtureMarker + "targeted-secret").SetStatus(service.AnnouncementStatusActive).SetTargeting(targeted).Save(ctx)
	require.NoError(t, err)
	assert.Equal(t, public, getPublic(), "private/draft/scheduled/expired/targeted rows never enter the anonymous projection")
	reads, err := c.AnnouncementRead.Query().Count(ctx)
	require.NoError(t, err)
	assert.Zero(t, reads, "anonymous reading cannot manufacture per-user read receipts")
	_, err = ImportAnnouncements(ctx, db, b, m, true)
	require.ErrorContains(t, err, "not empty", "native private notices must never be adopted or made public by a reimport")

	private := service.AnnouncementTargeting{}
	_, err = svc.Update(ctx, committed.AnnouncementIDs[0], &service.UpdateAnnouncementInput{Targeting: &private})
	require.NoError(t, err)
	after := getPublic()
	require.Len(t, after, 3)
	for _, item := range after {
		assert.NotEqual(t, committed.AnnouncementIDs[0], item.ID)
		assert.False(t, strings.Contains(item.Content, "targeted-secret"))
	}
}
