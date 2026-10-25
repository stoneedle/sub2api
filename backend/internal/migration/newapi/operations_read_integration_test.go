//go:build integration

package newapi

import (
	"context"
	"fmt"
	"net/http/httptest"
	"net/url"
	"strings"
	"testing"
	"time"

	nativehandler "github.com/Wei-Shaw/sub2api/internal/handler"
	"github.com/Wei-Shaw/sub2api/internal/pkg/timezone"
	"github.com/Wei-Shaw/sub2api/internal/repository"
	"github.com/Wei-Shaw/sub2api/internal/server/middleware"
	"github.com/Wei-Shaw/sub2api/internal/server/routes"
	"github.com/Wei-Shaw/sub2api/internal/service"
	"github.com/gin-gonic/gin"
	"github.com/shopspring/decimal"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"github.com/tidwall/gjson"
)

// Invoked only after the configuration transaction contract has passed. Uses
// real native forwarding/settlement, aggregation repositories, JWT and routes;
// does not start the scheduler, a provider probe or an application listener.
func verifyNativePassiveOperationsReadPath(t *testing.T) {
	t.Helper()
	h := newNativeMigrationHTTPFixture(t, nil)
	previousZone := timezone.Location().String()
	require.NoError(t, timezone.Init(h.cfg.Timezone), "native InitEnt normally initializes the application timezone")
	t.Cleanup(func() { require.NoError(t, timezone.Init(previousZone)) })
	tables := []string{"channel_monitor_v2_metrics_1m", "channel_monitor_v2_user_metrics_1m", "channel_monitor_v2_error_metrics_1m", "channel_monitor_v2_latency_histograms_1m", "channel_monitor_v2_metrics_rollup", "channel_monitor_v2_user_metrics_rollup", "channel_monitor_v2_error_metrics_rollup", "channel_monitor_v2_latency_histograms_rollup", "usage_dashboard_hourly", "usage_dashboard_daily", "usage_dashboard_hourly_users", "usage_dashboard_daily_users"}
	for _, table := range tables {
		var n int
		require.NoError(t, h.db.QueryRowContext(h.ctx, "SELECT count(*) FROM "+table).Scan(&n))
		require.Zero(t, n, "do not replace existing native aggregate history: %s", table)
	}
	watermarks := map[string]string{}
	for _, table := range []string{"channel_monitor_v2_watermarks", "usage_dashboard_aggregation_watermark"} {
		var row string
		require.NoError(t, h.db.QueryRowContext(h.ctx, "SELECT to_jsonb(w)::text FROM "+table+" w WHERE id=1").Scan(&row))
		watermarks[table] = row
	}
	t.Cleanup(func() {
		ctx := context.Background()
		// These tables were empty and there are no other users/active accounts;
		// every derived row comes from the fixture-owned native facts above.
		for _, table := range tables {
			_, err := h.db.ExecContext(ctx, "DELETE FROM "+table)
			require.NoError(t, err)
		}
		for table, row := range watermarks {
			_, err := h.db.ExecContext(ctx, "DELETE FROM "+table+" WHERE id=1")
			require.NoError(t, err)
			_, err = h.db.ExecContext(ctx, "INSERT INTO "+table+" SELECT * FROM jsonb_populate_record(NULL::"+table+",$1::jsonb)", row)
			require.NoError(t, err)
		}
		require.NoError(t, h.rdb.Del(ctx, fmt.Sprintf("rate_limit:panel:global:user:%d", h.owner.ID), fmt.Sprintf("rate_limit:panel:heavy:user:%d", h.owner.ID)).Err())
	})
	for range 2 {
		req := httptest.NewRequest("POST", "/v1/responses", strings.NewReader(`{"model":"migration-settlement-token","input":"controlled passive metric"}`))
		req.Header.Set("Authorization", "Bearer "+h.key.Key)
		req.Header.Set("Content-Type", "application/json")
		w := httptest.NewRecorder()
		h.router.ServeHTTP(w, req)
		require.Equal(t, 200, w.Code, w.Body.String())
	}
	require.Equal(t, 2, h.upstream.calls)
	now := time.Now().UTC().Truncate(time.Minute)
	start, end := now.Add(-2*time.Minute), now.Add(2*time.Minute)
	monitor := repository.NewChannelMonitorV2Repository(h.db)
	dashboard := repository.NewDashboardAggregationRepository(h.db)
	for range 2 {
		require.NoError(t, monitor.RecomputeRange(h.ctx, start, end))
		require.NoError(t, dashboard.AggregateRange(h.ctx, start, end))
		var success, requests int
		var cost string
		require.NoError(t, h.db.QueryRowContext(h.ctx, "SELECT COALESCE(sum(success_requests),0) FROM channel_monitor_v2_metrics_1m WHERE group_id=$1", h.group.ID).Scan(&success))
		require.NoError(t, h.db.QueryRowContext(h.ctx, "SELECT COALESCE(sum(total_requests),0),COALESCE(sum(actual_cost),0)::text FROM usage_dashboard_hourly").Scan(&requests, &cost))
		assert.Equal(t, 2, success)
		assert.Equal(t, 2, requests, "reaggregation recomputes facts, not an additive source-quota replay")
		assert.True(t, decimal.RequireFromString(cost).Equal(decimal.RequireFromString("0.00015626")))
	}
	settingsRepo := repository.NewSettingRepository(h.client)
	settings := service.NewSettingService(settingsRepo, h.cfg)
	users := repository.NewUserRepository(h.client, h.db)
	// The shared wallet fixture starts from a synthetic source root. This
	// status contract deliberately exercises an ordinary closed native user.
	h.owner.Role = service.RoleUser
	require.NoError(t, users.Update(h.ctx, h.owner, service.UserUpdateFields{Role: true}))
	keys := repository.NewAPIKeyRepository(h.client, h.db)
	groups := repository.NewGroupRepository(h.client, h.db)
	keysService := service.NewAPIKeyService(keys, users, groups, repository.NewUserSubscriptionRepository(h.client), repository.NewUserGroupRateRepository(h.db), nil, h.cfg)
	freshUser, err := users.GetByID(h.ctx, h.owner.ID)
	require.NoError(t, err)
	require.Contains(t, freshUser.AllowedGroups, h.group.ID, "explicit fixture grant must persist before the user-facing route")
	available, err := keysService.GetAvailableGroups(h.ctx, h.owner.ID)
	require.NoError(t, err)
	found := false
	for _, g := range available {
		if g.ID == h.group.ID {
			found = true
		}
	}
	require.True(t, found, "native available groups must include the fixture grant: %+v", available)
	svc := service.NewChannelMonitorV2Service(monitor)
	svc.SetRuntimeReader(settings)
	userService := service.NewUserService(users, settingsRepo, nil, nil)
	auth := service.NewAuthService(h.client, users, nil, nil, h.cfg, settings, nil, nil, nil, nil, nil, nil, nil)
	token, err := auth.GenerateToken(h.ctx, h.owner)
	require.NoError(t, err)
	panel := gin.New()
	routes.RegisterUserRoutes(panel.Group("/api/v1"), &nativehandler.Handlers{ChannelMonitorV2: nativehandler.NewChannelMonitorV2Handler(svc, keysService)}, middleware.NewJWTAuthMiddleware(auth, userService, settings, nil), middleware.NewAuditLogMiddleware(nil), settings, middleware.NewPanelRateLimiter(h.rdb, settings))
	get := func(path, bearer string, want int) gjson.Result {
		req := httptest.NewRequest("GET", "/api/v1/channel-monitor-v2/"+path, nil)
		if bearer != "" {
			req.Header.Set("Authorization", "Bearer "+bearer)
		}
		w := httptest.NewRecorder()
		panel.ServeHTTP(w, req)
		require.Equal(t, want, w.Code, w.Body.String())
		return gjson.ParseBytes(w.Body.Bytes()).Get("data")
	}
	get("snapshot?range=24h", "", 401)
	snapshot := get("snapshot?range=24h", token, 200)
	assert.Equal(t, float64(1), snapshot.Get("metrics.success_rate").Float())
	assert.Zero(t, snapshot.Get("metrics.request_count").Int(), "ordinary users receive health/rates, not fleet absolute volumes")
	assert.Equal(t, "unknown", snapshot.Get("health.overall").String(), "two successful samples must not become a fabricated healthy score")
	dimensions := get("dimensions?range=24h", token, 200)
	assert.Contains(t, dimensions.Get("models").Raw, "migration-settlement-token", "empty native model selections retain actual eligible aliases")
	modelChoices := dimensions.Get("models").Array()
	require.NotEmpty(t, modelChoices)
	selectedModel := modelChoices[0].Get("value").String()
	filtered := get("snapshot?range=24h&model="+url.QueryEscape(selectedModel), token, 200)
	assert.Equal(t, float64(1), filtered.Get("metrics.success_rate").Float(), "a model advertised by the native picker must round-trip as an actual model filter")
	ranking := get("users?range=24h", token, 200)
	assert.Empty(t, ranking.Get("items").Array(), "source aggregate status did not grant a user ranking")
	assert.NotContains(t, ranking.Raw, h.owner.Email)
	h.owner.AllowedGroups = []int64{}
	require.NoError(t, users.Update(h.ctx, h.owner, service.UserUpdateFields{AllowedGroups: true}))
	closed := get("dimensions?range=24h", token, 200)
	assert.Empty(t, closed.Get("groups").Array())
	assert.Empty(t, closed.Get("models").Array(), "closed user does not inherit public group or model-catalog visibility")
	assert.Equal(t, 2, h.upstream.calls, "reading native operations never invokes a provider")
	h.assertNativeHTTPSettlement(t, decimal.RequireFromString("0.00015626"), 2)
}
