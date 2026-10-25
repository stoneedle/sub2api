//go:build integration

package newapi

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	nativehandler "github.com/Wei-Shaw/sub2api/internal/handler"
	"github.com/Wei-Shaw/sub2api/internal/pkg/openai_compat"
	"github.com/Wei-Shaw/sub2api/internal/pkg/tlsfingerprint"
	"github.com/Wei-Shaw/sub2api/internal/repository"
	"github.com/Wei-Shaw/sub2api/internal/server/middleware"
	"github.com/Wei-Shaw/sub2api/internal/server/routes"
	"github.com/Wei-Shaw/sub2api/internal/service"
	"github.com/gin-gonic/gin"
	"github.com/redis/go-redis/v9"
	"github.com/shopspring/decimal"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// Both upstream methods terminate here: no HTTP client, listener, DNS lookup or
// real provider credential. Everything before/after this port is native code.
type migrationMemoryUpstream struct {
	t           *testing.T
	f           nativeSettlementFixture
	concurrency service.ConcurrencyCache
	redis       *redis.Client
	calls       int
	mode        string
	accountIDs  []int64
}

func (u *migrationMemoryUpstream) DoWithTLS(req *http.Request, proxy string, accountID int64, concurrency int, _ *tlsfingerprint.Profile) (*http.Response, error) {
	return u.Do(req, proxy, accountID, concurrency)
}

func (u *migrationMemoryUpstream) Do(req *http.Request, proxy string, accountID int64, _ int) (*http.Response, error) {
	u.t.Helper()
	require.Contains(u.t, []int64{u.f.account.ID, u.f.claudeAccount.ID}, accountID, "never select an existing imported upstream")
	require.Equal(u.t, "example.test", req.URL.Hostname())
	require.Empty(u.t, proxy)
	userSlots, err := u.concurrency.GetUserConcurrency(req.Context(), u.f.owner.ID)
	require.NoError(u.t, err)
	assert.Equal(u.t, 1, userSlots, "real Redis user slot must be held during forwarding")
	accountSlots, err := u.concurrency.GetAccountConcurrency(req.Context(), accountID)
	require.NoError(u.t, err)
	assert.Equal(u.t, 1, accountSlots, "real Redis account slot must be held during forwarding")
	reserved, err := u.redis.ZCard(req.Context(), fmt.Sprintf("billing:inflight:{%d}", u.f.owner.ID)).Result()
	require.NoError(u.t, err)
	assert.EqualValues(u.t, 1, reserved, "priced request must have a real in-flight monetary reservation")
	body, err := io.ReadAll(req.Body)
	require.NoError(u.t, err)
	var input map[string]any
	require.NoError(u.t, json.Unmarshal(body, &input))
	u.calls++
	u.accountIDs = append(u.accountIDs, accountID)
	response := &http.Response{StatusCode: 200, Header: http.Header{"Content-Type": []string{"application/json"}, "X-Request-Id": []string{fmt.Sprintf("migration-http-%d", u.calls)}}, Request: req}
	if u.mode == "reject" {
		response.StatusCode = 400
		response.Body = io.NopCloser(strings.NewReader(`{"error":{"type":"invalid_request_error","message":"synthetic upstream refusal"}}`))
		return response, nil
	}
	model := input["model"].(string)
	var output string
	switch req.URL.Path {
	case "/v1/chat/completions":
		require.Equal(u.t, u.f.account.ID, accountID)
		require.Equal(u.t, "Bearer synthetic-not-real", req.Header.Get("Authorization"))
		assert.Equal(u.t, "migration-settlement-token", model)
		output = `{"id":"chatcmpl-controlled","object":"chat.completion","model":"migration-settlement-token","choices":[{"index":0,"message":{"role":"assistant","content":"controlled reply"},"finish_reason":"stop"}],"usage":{"prompt_tokens":10,"completion_tokens":5,"total_tokens":15}}`
		if stream, _ := input["stream"].(bool); stream {
			response.Header.Set("Content-Type", "text/event-stream")
			output = "data: {\"id\":\"chatcmpl-controlled-stream\",\"object\":\"chat.completion.chunk\",\"model\":\"migration-settlement-token\",\"choices\":[{\"index\":0,\"delta\":{\"content\":\"controlled reply\"},\"finish_reason\":null}]}\n\ndata: {\"id\":\"chatcmpl-controlled-stream\",\"object\":\"chat.completion.chunk\",\"choices\":[],\"usage\":{\"prompt_tokens\":10,\"completion_tokens\":5,\"total_tokens\":15}}\n\ndata: [DONE]\n\n"
		}
	case "/v1/responses":
		require.Equal(u.t, u.f.account.ID, accountID)
		require.Equal(u.t, "Bearer synthetic-not-real", req.Header.Get("Authorization"))
		output = `{"id":"resp-controlled","object":"response","status":"completed","model":"migration-settlement-token","output":[{"type":"message","role":"assistant","content":[{"type":"output_text","text":"controlled reply"}]}],"usage":{"input_tokens":10,"output_tokens":5,"total_tokens":15}}`
		if stream, _ := input["stream"].(bool); stream {
			response.Header.Set("Content-Type", "text/event-stream")
			output = "event: response.output_text.delta\ndata: {\"type\":\"response.output_text.delta\",\"delta\":\"controlled reply\",\"output_index\":0,\"content_index\":0}\n\nevent: response.completed\ndata: {\"type\":\"response.completed\",\"response\":" + output + "}\n\n"
		}
	case "/v1/messages":
		require.Equal(u.t, u.f.claudeAccount.ID, accountID)
		require.Equal(u.t, "synthetic-not-real", req.Header.Get("X-Api-Key"))
		output = `{"id":"msg-controlled","type":"message","role":"assistant","model":"migration-settlement-token","content":[{"type":"text","text":"controlled reply"}],"stop_reason":"end_turn","usage":{"input_tokens":10,"output_tokens":5,"cache_read_input_tokens":20,"cache_creation_input_tokens":10,"cache_creation":{"ephemeral_5m_input_tokens":6,"ephemeral_1h_input_tokens":4}}}`
	case "/v1/images/generations":
		require.Equal(u.t, u.f.account.ID, accountID)
		assert.Equal(u.t, "gpt-image-1", model)
		assert.Equal(u.t, float64(3), input["n"])
		output = `{"created":1792900000,"data":[{"b64_json":"AA=="},{"b64_json":"AA=="},{"b64_json":"AA=="}]}`
	default:
		u.t.Fatalf("unexpected upstream path %s", req.URL.Path)
	}
	response.Body = io.NopCloser(strings.NewReader(output))
	return response, nil
}

func TestNativeMigrationHTTPForwardingAndPersistedSettlement(t *testing.T) {
	f := newNativeSettlementFixture(t)
	ctx, db, client := f.ctx, f.db, f.client
	cfg := nativeMigrationTargetConfig(t)
	// This controlled test exercises the native HTTP transport, not WebSockets.
	cfg.Gateway.OpenAIWS.ForceHTTP = true
	cfg.Billing.InflightReservation.Enabled = true
	require.Contains(t, []string{"localhost", "127.0.0.1"}, cfg.Redis.Host)
	require.Equal(t, 16379, cfg.Redis.Port)
	require.Equal(t, 2, cfg.Redis.DB, "only the existing native development Redis logical database")
	rdb := repository.InitRedis(cfg)
	require.NoError(t, rdb.Ping(ctx).Err())
	t.Cleanup(func() { require.NoError(t, rdb.Close()) })
	concurrencyCache := repository.NewConcurrencyCache(rdb, 1, 10)
	concurrency := service.NewConcurrencyService(concurrencyCache)
	cache := repository.NewBillingCache(rdb)
	t.Cleanup(func() {
		clean := context.Background()
		require.NoError(t, cache.InvalidateUserBalance(clean, f.owner.ID))
		require.NoError(t, cache.InvalidateAPIKeyRateLimit(clean, f.key.ID))
		// Remove only members owned by this fixture, not shared indices/cache data.
		for _, a := range []*service.Account{f.account, f.claudeAccount} {
			require.NoError(t, rdb.ZRem(clean, "concurrency:account:active_index", a.ID).Err())
		}
		require.NoError(t, rdb.ZRem(clean, "concurrency:user:active_index", f.owner.ID).Err())
	})
	users := repository.NewUserRepository(client, db)
	groups := repository.NewGroupRepository(client, db)
	keys := repository.NewAPIKeyRepository(client, db)
	rates := repository.NewUserGroupRateRepository(db)
	accountRepo := repository.NewAccountRepository(client, db, nil)
	f.owner.AllowedGroups = []int64{f.group.ID}
	require.NoError(t, users.Update(ctx, f.owner, service.UserUpdateFields{AllowedGroups: true}))
	for _, a := range []*service.Account{f.account, f.claudeAccount} {
		a.Status = service.StatusActive
		a.Schedulable = true
		// Explicit existing native CC mode: generic unprobed API-key accounts
		// otherwise default to Responses. No passthrough/model-filter bypass.
		a.Extra = map[string]any{openai_compat.ExtraKeyResponsesMode: string(openai_compat.ResponsesSupportModeForceChatCompletions)}
		a.Credentials["model_mapping"] = map[string]any{"migration-settlement-token": "migration-settlement-token", "gpt-image-1": "gpt-image-1"}
		require.NoError(t, accountRepo.Update(ctx, a))
	}
	billingCache := service.NewBillingCacheService(cache, users, nil, keys, nil, rates, cfg, nil)
	t.Cleanup(billingCache.Stop)
	billing := service.NewBillingService(cfg, nil)
	channels := service.NewChannelService(repository.NewChannelRepository(db), nil, nil, nil, nil)
	pricing := service.NewModelPricingResolver(channels, billing)
	composite := service.NewCompositeRouteResolver(repository.NewCompositeModelRouteRepository(client))
	usage := repository.NewUsageLogRepository(client, db)
	ledger := repository.NewUsageBillingRepository(client, db)
	keyService := service.NewAPIKeyService(keys, users, groups, nil, rates, nil, cfg)
	upstream := &migrationMemoryUpstream{t: t, f: f, concurrency: concurrencyCache, redis: rdb}
	openai := service.NewOpenAIGatewayService(accountRepo, usage, ledger, users, nil, rates, nil, cfg, nil, concurrency, billing, nil, billingCache, upstream, &service.DeferredService{}, nil, nil, pricing, channels, nil, nil, nil)
	claude := service.NewGatewayService(accountRepo, groups, usage, ledger, users, nil, rates, nil, cfg, nil, concurrency, billing, nil, billingCache, nil, upstream, &service.DeferredService{}, nil, nil, nil, nil, nil, nil, channels, pricing, composite, nil, nil)
	h := &nativehandler.Handlers{
		Gateway:       nativehandler.NewGatewayHandler(claude, openai, nil, nil, nil, concurrency, billingCache, nil, keyService, nil, nil, nil, nil, cfg, nil),
		OpenAIGateway: nativehandler.NewOpenAIGatewayHandler(openai, concurrency, billingCache, keyService, nil, nil, nil, nil, cfg),
		AsyncImage:    nativehandler.NewAsyncImageHandler(nil, nil),
	}
	gin.SetMode(gin.TestMode)
	router := gin.New()
	router.Use(gin.Recovery())
	routes.RegisterGatewayRoutes(router, h, middleware.NewAPIKeyAuthMiddleware(keyService, nil, cfg), keyService, nil, nil, nil, composite, cfg)
	initial := decimal.RequireFromString("1.000002")
	expectedTotal := decimal.Zero
	for _, tc := range []struct {
		name, path, body, charge string
		status                   int
		calls                    int
	}{
		{"chat", "/v1/chat/completions", `{"model":"migration-settlement-token","messages":[{"role":"user","content":"controlled"}],"stream":false}`, "0.00007813", 200, 1},
		{"responses", "/v1/responses", `{"model":"migration-settlement-token","input":"controlled","stream":false}`, "0.00007813", 200, 1},
		{"anthropic-cache", "/v1/messages", `{"model":"migration-settlement-token","messages":[{"role":"user","content":"controlled"}],"max_tokens":16,"stream":false}`, "0.00010438", 200, 1},
		{"chat-stream", "/v1/chat/completions", `{"model":"migration-settlement-token","messages":[{"role":"user","content":"controlled"}],"stream":true}`, "0.00007813", 200, 1},
		{"native-responses", "/v1/responses", `{"model":"migration-settlement-token","input":"controlled","stream":false}`, "0.00007813", 200, 1},
		{"chat-via-native-responses", "/v1/chat/completions", `{"model":"migration-settlement-token","messages":[{"role":"user","content":"controlled"}],"stream":false}`, "0.00007813", 200, 1},
		{"images", "/v1/images/generations", `{"model":"gpt-image-1","prompt":"synthetic no generation","n":3}`, "0.375", 200, 1},
		{"model-denied-before-forward", "/v1/chat/completions", `{"model":"not-granted","messages":[{"role":"user","content":"controlled"}]}`, "0", 404, 0},
		{"upstream-refusal-no-charge", "/v1/chat/completions", `{"model":"migration-settlement-token","messages":[{"role":"user","content":"controlled"}]}`, "0", 400, 1},
	} {
		t.Run(tc.name, func(t *testing.T) {
			upstream.t = t
			mode := openai_compat.ResponsesSupportModeForceChatCompletions
			if tc.name == "native-responses" || tc.name == "chat-via-native-responses" {
				mode = openai_compat.ResponsesSupportModeForceResponses
			}
			f.account.Extra[openai_compat.ExtraKeyResponsesMode] = string(mode)
			require.NoError(t, accountRepo.Update(ctx, f.account))
			if tc.name == "upstream-refusal-no-charge" {
				upstream.mode = "reject"
			}
			before := upstream.calls
			req := httptest.NewRequest("POST", tc.path, strings.NewReader(tc.body))
			req.Header.Set("Content-Type", "application/json")
			req.Header.Set("Authorization", "Bearer "+f.key.Key)
			req.RemoteAddr = "192.0.2.8:3210"
			w := httptest.NewRecorder()
			router.ServeHTTP(w, req)
			require.Equal(t, tc.status, w.Code, w.Body.String())
			assert.Equal(t, tc.calls, upstream.calls-before)
			if tc.status == 200 {
				if tc.name == "images" {
					assert.Contains(t, w.Body.String(), "AA==")
				} else {
					assert.Contains(t, w.Body.String(), "controlled reply")
				}
			}
			expectedTotal = expectedTotal.Add(decimal.RequireFromString(tc.charge))
			var balance, quota, window, logTotal string
			require.NoError(t, db.QueryRowContext(ctx, "SELECT balance::text FROM users WHERE id=$1", f.owner.ID).Scan(&balance))
			require.NoError(t, db.QueryRowContext(ctx, "SELECT quota_used::text,usage_5h::text FROM api_keys WHERE id=$1", f.key.ID).Scan(&quota, &window))
			require.NoError(t, db.QueryRowContext(ctx, "SELECT COALESCE(sum(actual_cost),0)::text FROM usage_logs WHERE api_key_id=$1", f.key.ID).Scan(&logTotal))
			assert.True(t, initial.Sub(decimal.RequireFromString(balance)).Equal(expectedTotal), "wallet: %s expected %s", balance, expectedTotal)
			assert.True(t, decimal.RequireFromString(quota).Sub(decimal.RequireFromString("0.00001")).Equal(expectedTotal), "key: %s", quota)
			assert.True(t, decimal.RequireFromString(window).Equal(expectedTotal), "rate window: %s", window)
			assert.True(t, decimal.RequireFromString(logTotal).Equal(expectedTotal), "usage ledger: %s", logTotal)
			userSlots, err := concurrencyCache.GetUserConcurrency(ctx, f.owner.ID)
			require.NoError(t, err)
			assert.Zero(t, userSlots, "release user slot after success/refusal")
			reserved, err := rdb.ZCard(ctx, fmt.Sprintf("billing:inflight:{%d}", f.owner.ID)).Result()
			require.NoError(t, err)
			assert.Zero(t, reserved, "release monetary reservation after success/refusal")
			for _, a := range []*service.Account{f.account, f.claudeAccount} {
				slots, err := concurrencyCache.GetAccountConcurrency(ctx, a.ID)
				require.NoError(t, err)
				assert.Zero(t, slots, "release account %d", a.ID)
			}
		})
	}
	billingCache.Stop() // deterministic barrier for native async cache writes
	cached, err := cache.GetUserBalance(ctx, f.owner.ID)
	require.NoError(t, err)
	assert.InDelta(t, initial.Sub(expectedTotal).InexactFloat64(), cached, 1e-10)
	var logCount, claims int
	require.NoError(t, db.QueryRowContext(ctx, "SELECT count(*) FROM usage_logs WHERE api_key_id=$1", f.key.ID).Scan(&logCount))
	require.NoError(t, db.QueryRowContext(ctx, "SELECT count(*) FROM usage_billing_dedup WHERE api_key_id=$1", f.key.ID).Scan(&claims))
	assert.Equal(t, 7, logCount)
	assert.Equal(t, 7, claims)
}
