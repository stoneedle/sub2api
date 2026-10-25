//go:build integration

package newapi

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http/httptest"
	"strings"
	"testing"

	"entgo.io/ent/dialect"
	entsql "entgo.io/ent/dialect/sql"
	"github.com/Wei-Shaw/sub2api/ent"
	"github.com/Wei-Shaw/sub2api/internal/config"
	nativehandler "github.com/Wei-Shaw/sub2api/internal/handler"
	"github.com/Wei-Shaw/sub2api/internal/repository"
	"github.com/Wei-Shaw/sub2api/internal/server/middleware"
	"github.com/Wei-Shaw/sub2api/internal/service"
	"github.com/gin-gonic/gin"
	"github.com/lib/pq"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// Traverses the real native database/repositories and HTTP authentication chain
// in-process. It starts no server, makes no upstream requests and charges no
// quota. Only its explicitly synthetic owners, groups and accounts are cleaned.
func TestNativeAccessTransactionAndHTTPAuthentication(t *testing.T) {
	ctx, db := nativeMigrationTarget(t)
	tables := []string{"users", "auth_identities", "api_keys", "user_allowed_groups", "user_group_rate_multipliers", "groups", "accounts", "account_groups", "composite_model_routes", "scheduler_outbox"}
	baseline := map[string]int{}
	for _, table := range tables {
		var n int
		require.NoError(t, db.QueryRowContext(ctx, "SELECT count(*) FROM "+table).Scan(&n))
		baseline[table] = n
	}
	require.Zero(t, baseline["users"], "never erase a populated native user domain")
	require.Zero(t, baseline["api_keys"])
	b, _, m := accessBundleFixture(t)
	// Use distinct source group names to coexist with the REAL routing import.
	for _, table := range []string{"options", "tokens"} {
		for i, raw := range b.Tables[table].rows {
			s := string(raw)
			for _, name := range []string{"default", "vip", "blocked", "pro"} {
				s = strings.ReplaceAll(s, name, "contract-access-"+name)
			}
			b.Tables[table].rows[i] = json.RawMessage(s)
		}
	}
	owners, err := decodeRows[sourceUser](b, "users")
	require.NoError(t, err)
	for i, u := range owners {
		u.Group = "contract-access-" + u.Group
		raw, err := json.Marshal(u)
		require.NoError(t, err)
		b.Tables["users"].rows[i] = raw
	}
	b = withRequestLimitOptions(t, b, map[string]string{
		"ModelRequestRateLimitEnabled": "true", "ModelRequestRateLimitSuccessCount": "2",
		"ModelRequestRateLimitGroup": `{"contract-access-vip":[0,4]}`,
	})
	userMap, err := UserMappingTemplate(b)
	require.NoError(t, err)
	userMap.USDPerCNY = m.USDPerCNY
	userMap.LegacyRights = "archive-for-separate-settlement"
	m.BundleSHA256 = userMap.BundleSHA256
	client := ent.NewClient(ent.Driver(entsql.OpenDB(dialect.Postgres, db)))
	groupRepo := repository.NewGroupRepository(client, db)
	groupIDs := []int64{}
	accountIDs := []int64{}
	userIDs := []int64{}
	t.Cleanup(func() {
		cleanup := context.Background()
		// Child groups carry a reserved source-key name and their IDs are tracked
		// below. No real source rows or imported routing rows are selected here.
		_, err := db.ExecContext(cleanup, `DELETE FROM users WHERE id=ANY($1) AND email=ANY($2)`, pq.Array(userIDs), pq.Array([]string{"migration-owner@example.test", "migration-disabled@example.test"}))
		require.NoError(t, err)
		_, err = db.ExecContext(cleanup, `DELETE FROM accounts WHERE id=ANY($1)`, pq.Array(accountIDs))
		require.NoError(t, err)
		_, err = db.ExecContext(cleanup, `DELETE FROM scheduler_outbox WHERE group_id=ANY($1) OR account_id=ANY($2)`, pq.Array(groupIDs), pq.Array(accountIDs))
		require.NoError(t, err)
		_, err = db.ExecContext(cleanup, `DELETE FROM groups WHERE id=ANY($1)`, pq.Array(groupIDs))
		require.NoError(t, err)
		for _, table := range tables {
			var after int
			require.NoError(t, db.QueryRowContext(cleanup, "SELECT count(*) FROM "+table).Scan(&after))
			assert.Equal(t, baseline[table], after, "fixture cleanup must preserve %s", table)
		}
	})
	m.GroupIDs = map[string]int64{}
	for _, name := range []string{"default", "vip", "blocked", "pro"} {
		source := "contract-access-" + name
		g := service.Group{Name: "New API / " + source, Platform: service.PlatformComposite, RateMultiplier: 1, IsExclusive: true, Status: service.StatusActive, SubscriptionType: service.SubscriptionTypeStandard, ImageRateMultiplier: 1, VideoRateMultiplier: 1, BatchImageDiscountMultiplier: 1, BatchImageHoldMultiplier: 1, PeakRateMultiplier: 1, ModelAllowlist: service.GroupModelAllowlist{Enabled: true, Models: []string{"gpt-5", "gpt-5-pro"}}}
		// A public base must not revive this imported user's revoked access;
		// restricted keys derived from a public base must remain exclusive.
		g.IsExclusive = name != "vip" && name != "blocked"
		g.RPMLimit = 2
		if name == "vip" {
			g.RPMLimit = 4
		}
		require.NoError(t, groupRepo.Create(ctx, &g))
		groupIDs = append(groupIDs, g.ID)
		m.GroupIDs[source] = g.ID
		for _, model := range g.ModelAllowlist.Models {
			route := service.CompositeModelRoute{GroupID: g.ID, PublicModel: model, MatchType: "exact", TargetPlatform: service.PlatformOpenAI, Endpoint: "any", Priority: 100, Enabled: true}
			require.NoError(t, repository.NewCompositeModelRouteRepository(client).Create(ctx, &route))
		}
	}
	one := 1.0
	account := service.Account{Name: "contract-access-upstream-not-called", Platform: service.PlatformOpenAI, Type: service.AccountTypeAPIKey, Status: service.StatusDisabled, Schedulable: false, Concurrency: 1, RateMultiplier: &one, Credentials: map[string]any{"api_key": "synthetic-not-a-real-credential", "base_url": "https://example.test", "model_mapping": map[string]any{"gpt-5": "gpt-5", "gpt-5-pro": "gpt-5-pro"}}}
	bindings := []service.AccountGroup{}
	for _, id := range m.GroupIDs {
		bindings = append(bindings, service.AccountGroup{GroupID: id, Priority: 7})
	}
	require.NoError(t, repository.NewAdminAccountRepository(client, db, nil).CreateWithAccountGroups(ctx, &account, bindings))
	accountIDs = append(accountIDs, account.ID)
	userReceipt, err := ImportUsers(ctx, db, b, userMap, true)
	require.NoError(t, err)
	m.UserIDs = userReceipt.UserIDs
	for _, id := range m.UserIDs {
		userIDs = append(userIDs, id)
	}
	fixtureCounts := map[string]int{}
	for _, table := range tables {
		var n int
		require.NoError(t, db.QueryRowContext(ctx, "SELECT count(*) FROM "+table).Scan(&n))
		fixtureCounts[table] = n
	}
	// A native RPM-only override must not be invisible to the existing price
	// override check, especially zero which bypasses the group's request cap.
	rateRepo := repository.NewUserGroupRateRepository(db)
	zero := 0
	require.NoError(t, rateRepo.SyncGroupRPMOverrides(ctx, m.GroupIDs["contract-access-vip"], []service.GroupRPMOverrideInput{{UserID: m.UserIDs[1], RPMOverride: &zero}}))
	_, err = ImportAccess(ctx, db, b, m, true)
	require.ErrorContains(t, err, "group request overrides")
	require.NoError(t, rateRepo.ClearGroupRPMOverrides(ctx, m.GroupIDs["contract-access-vip"]))
	receipt, err := ImportAccess(ctx, db, b, m, false)
	require.NoError(t, err)
	assert.True(t, receipt.Verified)
	assert.False(t, receipt.Committed)
	assert.Len(t, receipt.KeyIDs, 9)
	for _, id := range m.UserIDs {
		var rpm int
		require.NoError(t, db.QueryRowContext(ctx, "SELECT rpm_limit FROM users WHERE id=$1", id).Scan(&rpm))
		assert.Zero(t, rpm, "dry-run rolls back the shared user ceiling too")
	}
	for _, table := range tables {
		var n int
		require.NoError(t, db.QueryRowContext(ctx, "SELECT count(*) FROM "+table).Scan(&n))
		assert.Equal(t, fixtureCounts[table], n, "successful dry-run must roll back %s", table)
	}
	// A later native scope-name collision fails AFTER earlier keys, a restricted
	// group, its routes and account bindings were written in this transaction.
	collision := service.Group{Name: "New API / key 8", Platform: service.PlatformComposite, RateMultiplier: 1, Status: service.StatusDisabled, SubscriptionType: service.SubscriptionTypeStandard}
	require.NoError(t, groupRepo.Create(ctx, &collision))
	groupIDs = append(groupIDs, collision.ID)
	_, err = ImportAccess(ctx, db, b, m, true)
	require.ErrorContains(t, err, "scoped migration group already exists")
	var count int
	require.NoError(t, db.QueryRowContext(ctx, "SELECT count(*) FROM api_keys").Scan(&count))
	assert.Zero(t, count)
	require.NoError(t, db.QueryRowContext(ctx, "SELECT count(*) FROM user_allowed_groups").Scan(&count))
	assert.Zero(t, count)
	require.NoError(t, db.QueryRowContext(ctx, "SELECT count(*) FROM user_group_rate_multipliers").Scan(&count))
	assert.Zero(t, count)
	require.NoError(t, db.QueryRowContext(ctx, "SELECT count(*) FROM groups WHERE name='New API / key 2'").Scan(&count))
	assert.Zero(t, count)
	_, err = db.ExecContext(ctx, "DELETE FROM scheduler_outbox WHERE group_id=$1", collision.ID)
	require.NoError(t, err)
	_, err = db.ExecContext(ctx, "DELETE FROM groups WHERE id=$1", collision.ID)
	require.NoError(t, err)
	receipt, err = ImportAccess(ctx, db, b, m, true)
	require.NoError(t, err)
	assert.True(t, receipt.Committed)
	assert.Equal(t, map[int64]int{1: 4, 2: 4}, receipt.UserRPMLimits)
	for _, id := range receipt.ScopeGroupIDs {
		groupIDs = append(groupIDs, id)
	}
	independent, err := VerifyAccess(ctx, db, b, m)
	require.NoError(t, err)
	assert.Equal(t, receipt.KeyIDs, independent.KeyIDs)
	_, err = ImportAccess(ctx, db, b, m, true)
	require.ErrorContains(t, err, "refusing duplicate import")
	_, err = VerifyUsers(ctx, db, b, userMap)
	require.NoError(t, err, "wallet/identity verifier remains valid after the access owner adds grants")
	cfg := &config.Config{RunMode: config.RunModeStandard}
	keyService := service.NewAPIKeyService(repository.NewAPIKeyRepository(client, db), repository.NewUserRepository(client, db), groupRepo, nil, repository.NewUserGroupRateRepository(db), nil, cfg)
	auth := middleware.NewAPIKeyAuthMiddleware(keyService, nil, cfg)
	gin.SetMode(gin.TestMode)
	engine := gin.New()
	handler := func(c *gin.Context) {
		key, ok := middleware.GetAPIKeyFromContext(c)
		if !ok || key.User == nil || key.Group == nil {
			c.Status(500)
			return
		}
		c.Status(204)
	}
	engine.POST("/v1/chat/completions", gin.HandlerFunc(auth), middleware.GroupModelAllowlist(), handler)
	engine.GET("/v1/usage", gin.HandlerFunc(auth), handler)
	// Native billing introspection uses the SAME rate resolver as settlement.
	gateway := service.NewGatewayService(nil, nil, nil, nil, nil, nil, repository.NewUserGroupRateRepository(db), nil, nil, nil, nil, nil, nil, nil, nil, nil, nil, nil, nil, nil, nil, nil, nil, nil, nil, nil, nil, nil)
	billing := nativehandler.NewGatewayHandler(gateway, nil, nil, nil, nil, nil, nil, nil, keyService, nil, nil, nil, nil, cfg, nil)
	engine.GET("/v1/sub2api/billing", gin.HandlerFunc(auth), billing.KeyBillingInfo)
	for _, tc := range []struct {
		name, key, model, remote, path string
		want                           int
	}{
		{"finite-success", "sk-contract-key-one", "gpt-5", "192.0.2.8:3210", "/v1/chat/completions", 204},
		{"stored-body-not-an-alias", "contract-key-one", "gpt-5", "192.0.2.8:3210", "/v1/chat/completions", 401},
		{"ip-denied", "sk-contract-key-one", "gpt-5", "198.51.100.8:3210", "/v1/chat/completions", 403},
		{"scope-allowed", "sk-contract-key-two", "gpt-5", "192.0.2.8:3210", "/v1/chat/completions", 204},
		{"scope-model-denied", "sk-contract-key-two", "gpt-5-pro", "192.0.2.8:3210", "/v1/chat/completions", 404},
		{"revoked-group-stays-denied", "sk-contract-key-three", "gpt-5", "192.0.2.8:3210", "/v1/chat/completions", 403},
		{"expired", "sk-contract-key-four", "gpt-5", "192.0.2.8:3210", "/v1/chat/completions", 403},
		{"exhausted", "sk-contract-key-five", "gpt-5", "192.0.2.8:3210", "/v1/chat/completions", 429},
		{"exhausted-usage-readable", "sk-contract-key-five", "", "192.0.2.8:3210", "/v1/usage", 204},
		{"disabled-key", "sk-contract-key-six", "gpt-5", "192.0.2.8:3210", "/v1/chat/completions", 401},
		{"disabled-owner", "sk-contract-key-seven", "gpt-5", "192.0.2.8:3210", "/v1/chat/completions", 401},
		{"empty-model-scope", "sk-contract-key-eight", "gpt-5", "192.0.2.8:3210", "/v1/chat/completions", 403},
	} {
		t.Run(tc.name, func(t *testing.T) {
			method := "POST"
			if tc.path == "/v1/usage" {
				method = "GET"
			}
			req := httptest.NewRequest(method, tc.path, strings.NewReader(fmt.Sprintf(`{"model":%q}`, tc.model)))
			req.RemoteAddr = tc.remote
			req.Header.Set("Authorization", "Bearer "+tc.key)
			req.Header.Set("Content-Type", "application/json")
			w := httptest.NewRecorder()
			engine.ServeHTTP(w, req)
			assert.Equal(t, tc.want, w.Code, w.Body.String())
		})
	}
	for _, tc := range []struct {
		key  string
		want float64
	}{{"sk-contract-key-one", 1}, {"sk-contract-key-two", 0.08}, {"sk-contract-key-ten", 0}} {
		req := httptest.NewRequest("GET", "/v1/sub2api/billing", nil)
		req.RemoteAddr = "192.0.2.8:3210"
		req.Header.Set("Authorization", "Bearer "+tc.key)
		w := httptest.NewRecorder()
		engine.ServeHTTP(w, req)
		require.Equal(t, 200, w.Code, w.Body.String())
		var response struct {
			Resolved  float64 `json:"resolved_rate_multiplier"`
			Effective float64 `json:"effective_rate_multiplier"`
		}
		require.NoError(t, json.Unmarshal(w.Body.Bytes(), &response))
		assert.Equal(t, tc.want, response.Resolved)
		assert.Equal(t, tc.want, response.Effective, "group overrides, including zero, must reach native billing rather than multiplying the group rate twice")
	}
	_, err = VerifyAccess(ctx, db, b, m)
	require.NoError(t, err, "authentication and billing introspection must not consume wallets or key quota")
	verifyNativeAccessRequestRPM(t, ctx, db, m)
	_, err = VerifyAccess(ctx, db, b, m)
	require.NoError(t, err, "RPM admission changes counters, not balances, key quotas or migrated rights")
	userRepo := repository.NewUserRepository(client, db)
	require.NoError(t, userRepo.Update(ctx, &service.User{ID: m.UserIDs[1], RPMLimit: 0}, service.UserUpdateFields{RPMLimit: true}))
	_, err = VerifyAccess(ctx, db, b, m)
	require.ErrorContains(t, err, "shared request ceiling")
	require.NoError(t, userRepo.Update(ctx, &service.User{ID: m.UserIDs[1], RPMLimit: 4}, service.UserUpdateFields{RPMLimit: true}))
	scope, err := groupRepo.GetByIDLite(ctx, receipt.ScopeGroupIDs[2])
	require.NoError(t, err)
	scope.RPMLimit = 0
	require.NoError(t, groupRepo.Update(ctx, scope))
	_, err = VerifyAccess(ctx, db, b, m)
	require.ErrorContains(t, err, "scoped model permission or rate")
	scope.RPMLimit = 4
	require.NoError(t, groupRepo.Update(ctx, scope))
	_, err = VerifyAccess(ctx, db, b, m)
	require.NoError(t, err)
}
