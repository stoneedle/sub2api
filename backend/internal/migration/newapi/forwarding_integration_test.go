//go:build integration

package newapi

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"strconv"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/Wei-Shaw/sub2api/internal/config"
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
	"github.com/tidwall/gjson"
)

// Shared egress guard for native collaborators outside the sealed upstream port.
// Install before constructing those clients; it never opens a listener.
type migrationNoNetworkTransport struct{ calls atomic.Int32 }

func (g *migrationNoNetworkTransport) RoundTrip(*http.Request) (*http.Response, error) {
	g.calls.Add(1)
	return nil, errors.New("migration test HTTP transport is sealed")
}

// Both upstream methods terminate here: no HTTP client, listener, DNS lookup or
// real provider credential. Everything before/after this port is native code.
type migrationMemoryUpstream struct {
	t           *testing.T
	f           nativeSettlementFixture
	concurrency service.ConcurrencyCache
	redis       *redis.Client
	calls       int
	statuses    []int
	variant     string
	accountIDs  []int64
	inspect     func(*http.Request, []byte, int64)
}

func (u *migrationMemoryUpstream) DoWithTLS(req *http.Request, proxy string, accountID int64, concurrency int, _ *tlsfingerprint.Profile) (*http.Response, error) {
	return u.Do(req, proxy, accountID, concurrency)
}

func (u *migrationMemoryUpstream) Do(req *http.Request, proxy string, accountID int64, _ int) (*http.Response, error) {
	u.t.Helper()
	var selected *service.Account
	for _, a := range u.f.upstreamAccounts() {
		if a.ID == accountID {
			selected = a
			break
		}
	}
	require.NotNil(u.t, selected, "never select an existing imported upstream")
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
	if u.inspect != nil {
		u.inspect(req, body, accountID)
	}
	response := &http.Response{StatusCode: 200, Header: http.Header{"Content-Type": []string{"application/json"}, "X-Request-Id": []string{fmt.Sprintf("migration-http-%d", u.calls)}}, Request: req}
	if len(u.statuses) > 0 {
		response.StatusCode, u.statuses = u.statuses[0], u.statuses[1:]
	}
	if response.StatusCode >= 400 {
		response.Body = io.NopCloser(strings.NewReader(`{"error":{"type":"invalid_request_error","message":"synthetic upstream refusal"}}`))
		return response, nil
	}
	model, _ := input["model"].(string)
	var output string
	switch req.URL.Path {
	case "/v1/chat/completions":
		require.NotEqual(u.t, service.PlatformGemini, selected.Platform)
		require.NotEqual(u.t, service.PlatformAnthropic, selected.Platform)
		require.Equal(u.t, "Bearer synthetic-not-real", req.Header.Get("Authorization"))
		if selected.Platform == service.PlatformOpenAI {
			assert.Equal(u.t, "migration-settlement-token", model)
		} else {
			assert.Equal(u.t, migrationAdditionalModels[selected.Platform], model)
		}
		output = `{"id":"chatcmpl-controlled","object":"chat.completion","model":"migration-settlement-token","choices":[{"index":0,"message":{"role":"assistant","content":"controlled reply"},"finish_reason":"stop"}],"usage":{"prompt_tokens":10,"completion_tokens":5,"total_tokens":15}}`

		if selected.Platform == service.PlatformDeepseek {
			// Real DeepSeek field shape: total prompt includes cache-hit tokens.
			output = `{"id":"deepseek-controlled","object":"chat.completion","model":"deepseek-v4.1-flash","choices":[{"index":0,"message":{"role":"assistant","content":"controlled reply"},"finish_reason":"stop"}],"usage":{"prompt_tokens":30,"completion_tokens":5,"total_tokens":35,"prompt_cache_hit_tokens":20,"prompt_cache_miss_tokens":10}}`
		}
		if selected.Platform == service.PlatformDeepseek && (u.variant == "deepseek-standard-precedence" || u.variant == "deepseek-standard-explicit-zero") {
			var deepseek map[string]any
			require.NoError(u.t, json.Unmarshal([]byte(output), &deepseek))
			usage := deepseek["usage"].(map[string]any)
			cached := 10
			if u.variant == "deepseek-standard-explicit-zero" {
				cached = 0
			}
			usage["prompt_tokens_details"] = map[string]any{"cached_tokens": cached}
			encoded, err := json.Marshal(deepseek)
			require.NoError(u.t, err)
			output = string(encoded)
		}
		if selected.Platform == service.PlatformKimi {
			output = `{"id":"kimi-controlled","object":"chat.completion","model":"kimi-k3","choices":[{"index":0,"message":{"role":"assistant","content":"controlled reply"},"finish_reason":"stop"}],"usage":{"prompt_tokens":30,"completion_tokens":5,"total_tokens":35,"prompt_tokens_details":{"cached_tokens":20}}}`
		}
		if selected.Platform == service.PlatformGrok {
			output = `{"id":"grok-controlled","object":"chat.completion","model":"grok-4.5","choices":[{"index":0,"message":{"role":"assistant","content":"controlled reply"},"finish_reason":"stop"}],"usage":{"prompt_tokens":10,"completion_tokens":5,"total_tokens":18,"completion_tokens_details":{"reasoning_tokens":3}}}`
		}
		if stream, _ := input["stream"].(bool); stream {
			response.Header.Set("Content-Type", "text/event-stream")
			var parsed map[string]any
			require.NoError(u.t, json.Unmarshal([]byte(output), &parsed))
			usage, err := json.Marshal(parsed["usage"])
			require.NoError(u.t, err)
			output = fmt.Sprintf("data: {\"id\":\"controlled-stream\",\"object\":\"chat.completion.chunk\",\"model\":%q,\"choices\":[{\"index\":0,\"delta\":{\"content\":\"controlled reply\"},\"finish_reason\":null}]}\n\ndata: {\"id\":\"controlled-stream\",\"object\":\"chat.completion.chunk\",\"choices\":[],\"usage\":%s}\n\ndata: [DONE]\n\n", model, usage)
		}
	case "/v1/responses":
		require.Equal(u.t, service.PlatformOpenAI, selected.Platform)
		require.Equal(u.t, "Bearer synthetic-not-real", req.Header.Get("Authorization"))
		output = `{"id":"resp-controlled","object":"response","status":"completed","model":"migration-settlement-token","output":[{"type":"message","role":"assistant","content":[{"type":"output_text","text":"controlled reply"}]}],"usage":{"input_tokens":10,"output_tokens":5,"total_tokens":15}}`
		if stream, _ := input["stream"].(bool); stream {
			response.Header.Set("Content-Type", "text/event-stream")
			output = "event: response.output_text.delta\ndata: {\"type\":\"response.output_text.delta\",\"delta\":\"controlled reply\",\"output_index\":0,\"content_index\":0}\n\nevent: response.completed\ndata: {\"type\":\"response.completed\",\"response\":" + output + "}\n\n"
		}
	case "/v1/messages":
		require.Equal(u.t, service.PlatformAnthropic, selected.Platform)
		require.Equal(u.t, "synthetic-not-real", req.Header.Get("X-Api-Key"))
		output = `{"id":"msg-controlled","type":"message","role":"assistant","model":"migration-settlement-token","content":[{"type":"text","text":"controlled reply"}],"stop_reason":"end_turn","usage":{"input_tokens":10,"output_tokens":5,"cache_read_input_tokens":20,"cache_creation_input_tokens":10,"cache_creation":{"ephemeral_5m_input_tokens":6,"ephemeral_1h_input_tokens":4}}}`
	case "/v1beta/models/gemini-3.6-flash:generateContent", "/v1beta/models/gemini-3.6-flash:streamGenerateContent":
		require.Equal(u.t, service.PlatformGemini, selected.Platform)
		require.Equal(u.t, "synthetic-not-real", req.Header.Get("X-Goog-Api-Key"))
		output = `{"candidates":[{"content":{"role":"model","parts":[{"text":"controlled reply"}]},"finishReason":"STOP"}],"usageMetadata":{"promptTokenCount":30,"candidatesTokenCount":5,"thoughtsTokenCount":3,"cachedContentTokenCount":20,"totalTokenCount":38}}`
		if strings.HasSuffix(req.URL.Path, ":streamGenerateContent") {
			response.Header.Set("Content-Type", "text/event-stream")
			output = "data: " + output + "\n\n"
		}
	case "/v1/images/generations":
		require.Equal(u.t, u.f.account.ID, accountID)
		switch u.variant {
		case "images-odd-size":
			assert.JSONEq(u.t, `{"model":"gpt-image-2","prompt":"  synthetic prompt / 图片\n  ","size":"1254x1254"}`, string(body), "preserve explicit size, prompt and omitted n; do not normalize the native API-key payload")
		case "images-aliased-4k":
			assert.JSONEq(u.t, `{"model":"gpt-image-2.5-sunburst-4k","prompt":"synthetic aliased image","size":"3840x1648"}`, string(body), "only the account's explicit alias changes; dimensions remain verbatim")
		default:
			assert.Equal(u.t, "gpt-image-1", model)
			assert.Equal(u.t, float64(3), input["n"])
		}
		output = `{"created":1792900000,"data":[{"b64_json":"AA=="}]}`
		if u.variant == "images" {
			output = `{"created":1792900000,"data":[{"b64_json":"AA=="},{"b64_json":"AA=="},{"b64_json":"AA=="}]}`
		}
	default:
		u.t.Fatalf("unexpected upstream path %s", req.URL.Path)
	}
	response.Body = io.NopCloser(strings.NewReader(output))
	return response, nil
}

type nativeMigrationHTTPFixture struct {
	nativeSettlementFixture
	cfg              *config.Config
	router           *gin.Engine
	upstream         *migrationMemoryUpstream
	accountRepo      service.AccountRepository
	billingCache     *service.BillingCacheService
	cache            service.BillingCache
	gatewayCache     service.GatewayCache
	openai           *service.OpenAIGatewayService
	claude           *service.GatewayService
	concurrencyCache service.ConcurrencyCache
	rdb              *redis.Client
}

func newNativeMigrationHTTPFixture(t *testing.T, moderation *service.ContentModerationService) *nativeMigrationHTTPFixture {
	t.Helper()
	f := newNativeSettlementFixture(t)
	ctx, db, client := f.ctx, f.db, f.client
	cfg := nativeMigrationTargetConfig(t)
	// This controlled test exercises the native HTTP transport, not WebSockets.
	cfg.Gateway.OpenAIWS.ForceHTTP = true
	cfg.Billing.InflightReservation.Enabled = true
	require.Contains(t, []string{"localhost", "127.0.0.1"}, cfg.Redis.Host)
	expectedRedisPort := 16379
	if port := os.Getenv("NEWAPI_MIGRATION_TEST_REDIS_PORT"); port != "" {
		parsed, err := strconv.Atoi(port)
		require.NoError(t, err)
		expectedRedisPort = parsed
	}
	require.Equal(t, expectedRedisPort, cfg.Redis.Port)
	require.Equal(t, 2, cfg.Redis.DB, "only the existing native development Redis logical database")
	rdb := repository.InitRedis(cfg)
	require.NoError(t, rdb.Ping(ctx).Err())
	t.Cleanup(func() { require.NoError(t, rdb.Close()) })
	concurrencyCache := repository.NewConcurrencyCache(rdb, 1, 10)
	concurrency := service.NewConcurrencyService(concurrencyCache)
	cache := repository.NewBillingCache(rdb)
	gatewayCache := repository.NewGatewayCache(rdb)
	tempUnsched := repository.NewTempUnschedCache(rdb)
	t.Cleanup(func() {
		clean := context.Background()
		require.NoError(t, cache.InvalidateUserBalance(clean, f.owner.ID))
		require.NoError(t, cache.InvalidateAPIKeyRateLimit(clean, f.key.ID))
		for _, prefix := range []string{"sticky_session:", "openai_responses_session_window:"} {
			iter := rdb.Scan(clean, 0, fmt.Sprintf("%s%d:*", prefix, f.group.ID), 100).Iterator()
			for iter.Next(clean) {
				require.NoError(t, rdb.Del(clean, iter.Val()).Err())
			}
			require.NoError(t, iter.Err())
		}
		// Remove only members owned by this fixture, not shared indices/cache data.
		for _, a := range f.upstreamAccounts() {
			require.NoError(t, tempUnsched.DeleteTempUnsched(clean, a.ID))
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
	for _, a := range f.upstreamAccounts() {
		a.Status = service.StatusActive
		a.Schedulable = true
		// Explicit existing native CC mode: generic unprobed API-key accounts
		// otherwise default to Responses. No passthrough/model-filter bypass.
		if a.Platform == service.PlatformOpenAI || a.Platform == service.PlatformAnthropic {
			a.Extra = map[string]any{openai_compat.ExtraKeyResponsesMode: string(openai_compat.ResponsesSupportModeForceChatCompletions)}
			a.Credentials["model_mapping"] = map[string]any{"migration-settlement-token": "migration-settlement-token", "gpt-image-1": "gpt-image-1", migrationSizedImage: migrationSizedImage, migrationAliasedImage: migrationImageAliasTarget}
		}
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
	rateLimit := service.NewRateLimitService(accountRepo, usage, cfg, nil, tempUnsched)
	keyService := service.NewAPIKeyService(keys, users, groups, nil, rates, nil, cfg)
	upstream := &migrationMemoryUpstream{t: t, f: f, concurrency: concurrencyCache, redis: rdb}
	openai := service.NewOpenAIGatewayService(accountRepo, usage, ledger, users, nil, rates, gatewayCache, cfg, nil, concurrency, billing, rateLimit, billingCache, upstream, &service.DeferredService{}, nil, nil, pricing, channels, nil, nil, nil)
	claude := service.NewGatewayService(accountRepo, groups, usage, ledger, users, nil, rates, gatewayCache, cfg, nil, concurrency, billing, rateLimit, billingCache, nil, upstream, &service.DeferredService{}, nil, nil, nil, nil, nil, nil, channels, pricing, composite, nil, nil)
	gemini := service.NewGeminiMessagesCompatService(accountRepo, groups, nil, nil, nil, nil, upstream, nil, cfg)
	h := &nativehandler.Handlers{
		Gateway:       nativehandler.NewGatewayHandler(claude, openai, gemini, nil, nil, concurrency, billingCache, nil, keyService, nil, nil, moderation, nil, cfg, nil),
		OpenAIGateway: nativehandler.NewOpenAIGatewayHandler(openai, concurrency, billingCache, keyService, nil, nil, moderation, nil, cfg),
		AsyncImage:    nativehandler.NewAsyncImageHandler(nil, nil),
	}
	gin.SetMode(gin.TestMode)
	router := gin.New()
	router.Use(gin.Recovery())
	routes.RegisterGatewayRoutes(router, h, middleware.NewAPIKeyAuthMiddleware(keyService, nil, cfg), keyService, nil, nil, nil, composite, cfg)
	return &nativeMigrationHTTPFixture{nativeSettlementFixture: f, cfg: cfg, router: router, upstream: upstream, accountRepo: accountRepo, billingCache: billingCache, cache: cache, gatewayCache: gatewayCache, openai: openai, claude: claude, concurrencyCache: concurrencyCache, rdb: rdb}
}

// An invalidated cache is valid; an existing snapshot must match the committed ledger.
func (f *nativeMigrationHTTPFixture) assertNativeBalanceCache(t *testing.T, balance decimal.Decimal) {
	t.Helper()
	cached, err := f.cache.GetUserBalance(f.ctx, f.owner.ID)
	if errors.Is(err, redis.Nil) {
		return
	}
	require.NoError(t, err)
	assert.InDelta(t, balance.InexactFloat64(), cached, 1e-10)
}

func TestNativeMigrationHTTPForwardingAndPersistedSettlement(t *testing.T) {
	h := newNativeMigrationHTTPFixture(t, nil)
	f := h.nativeSettlementFixture
	ctx, db := f.ctx, f.db
	accountRepo, upstream, router := h.accountRepo, h.upstream, h.router
	billingCache, concurrencyCache, rdb := h.billingCache, h.concurrencyCache, h.rdb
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
		{"gemini-native", "/v1beta/models/gemini-3.6-flash:generateContent", `{"contents":[{"role":"user","parts":[{"text":"controlled"}]}]}`, "0.00011813", 200, 1},
		{"gemini-native-stream", "/v1beta/models/gemini-3.6-flash:streamGenerateContent?alt=sse", `{"contents":[{"role":"user","parts":[{"text":"controlled"}]}]}`, "0.00011813", 200, 1},
		{"kimi-native-cache", "/v1/chat/completions", `{"model":"kimi-k3","messages":[{"role":"user","content":"controlled"}],"stream":false}`, "0.00008063", 200, 1},
		{"deepseek-native-cache", "/v1/chat/completions", `{"model":"deepseek-v4.1-flash","messages":[{"role":"user","content":"controlled"}],"stream":false}`, "0.00008063", 200, 1},
		{"deepseek-cache-stream", "/v1/chat/completions", `{"model":"deepseek-v4.1-flash","messages":[{"role":"user","content":"controlled"}],"stream":true}`, "0.00008063", 200, 1},
		{"deepseek-standard-precedence", "/v1/chat/completions", `{"model":"deepseek-v4.1-flash","messages":[{"role":"user","content":"controlled"}]}`, "0.000095", 200, 1},
		{"deepseek-standard-explicit-zero", "/v1/chat/completions", `{"model":"deepseek-v4.1-flash","messages":[{"role":"user","content":"controlled"}]}`, "0.00010938", 200, 1},
		{"deepseek-via-responses", "/v1/responses", `{"model":"deepseek-v4.1-flash","input":"controlled","stream":false}`, "0.00008063", 200, 1},
		{"deepseek-via-responses-stream", "/v1/responses", `{"model":"deepseek-v4.1-flash","input":"controlled","stream":true}`, "0.00008063", 200, 1},
		{"deepseek-via-messages", "/v1/messages", `{"model":"deepseek-v4.1-flash","messages":[{"role":"user","content":"controlled"}],"max_tokens":16,"stream":false}`, "0.00008063", 200, 1},
		{"grok-native-reasoning", "/v1/chat/completions", `{"model":"grok-4.5","messages":[{"role":"user","content":"controlled"}],"stream":false}`, "0.00011563", 200, 1},
		{"images", "/v1/images/generations", `{"model":"gpt-image-1","prompt":"synthetic no generation","n":3}`, "0.375", 200, 1},
		{"images-odd-size", "/v1/images/generations", `{"model":"gpt-image-2","prompt":"  synthetic prompt / 图片\n  ","size":"1254x1254"}`, "0.125", 200, 1},
		{"images-aliased-4k", "/v1/images/generations", `{"model":"gpt-image-2.5-sunburst","prompt":"synthetic aliased image","size":"3840x1648"}`, "0.125", 200, 1},
		{"model-denied-before-forward", "/v1/chat/completions", `{"model":"not-granted","messages":[{"role":"user","content":"controlled"}]}`, "0", 404, 0},
		{"upstream-refusal-no-charge", "/v1/chat/completions", `{"model":"migration-settlement-token","messages":[{"role":"user","content":"controlled"}]}`, "0", 400, 1},
	} {
		t.Run(tc.name, func(t *testing.T) {
			upstream.t = t
			upstream.variant = tc.name
			var beforeBalance string
			require.NoError(t, db.QueryRowContext(ctx, "SELECT balance::text FROM users WHERE id=$1", f.owner.ID).Scan(&beforeBalance))
			mode := openai_compat.ResponsesSupportModeForceChatCompletions
			if tc.name == "native-responses" || tc.name == "chat-via-native-responses" {
				mode = openai_compat.ResponsesSupportModeForceResponses
			}
			f.account.Extra[openai_compat.ExtraKeyResponsesMode] = string(mode)
			require.NoError(t, accountRepo.Update(ctx, f.account))
			if tc.name == "upstream-refusal-no-charge" {
				upstream.statuses = []int{400}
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
				if strings.HasPrefix(tc.name, "images") {
					assert.Contains(t, w.Body.String(), "AA==")
				} else {
					assert.Contains(t, w.Body.String(), "controlled reply")
				}
			}
			if tc.name == "deepseek-via-responses" {
				assert.EqualValues(t, 20, gjson.GetBytes(w.Body.Bytes(), "usage.input_tokens_details.cached_tokens").Int(), "translated client cache must match billed cache")
			}
			if tc.name == "deepseek-via-messages" {
				assert.EqualValues(t, 20, gjson.GetBytes(w.Body.Bytes(), "usage.cache_read_input_tokens").Int())
				assert.EqualValues(t, 10, gjson.GetBytes(w.Body.Bytes(), "usage.input_tokens").Int(), "Claude input excludes separately reported cache")
			}
			if tc.name == "deepseek-via-responses-stream" {
				var final gjson.Result
				for _, line := range strings.Split(w.Body.String(), "\n") {
					if strings.HasPrefix(line, "data: ") {
						event := gjson.Parse(strings.TrimPrefix(line, "data: "))
						if event.Get("type").String() == "response.completed" {
							final = event.Get("response")
						}
					}
				}
				require.True(t, final.Exists(), "terminal converted response")
				assert.EqualValues(t, 20, final.Get("usage.input_tokens_details.cached_tokens").Int())
			}
			expectedTotal = expectedTotal.Add(decimal.RequireFromString(tc.charge))
			var balance, quota, window, logTotal string
			require.NoError(t, db.QueryRowContext(ctx, "SELECT balance::text FROM users WHERE id=$1", f.owner.ID).Scan(&balance))
			require.NoError(t, db.QueryRowContext(ctx, "SELECT quota_used::text,usage_5h::text FROM api_keys WHERE id=$1", f.key.ID).Scan(&quota, &window))
			require.NoError(t, db.QueryRowContext(ctx, "SELECT COALESCE(sum(actual_cost),0)::text FROM usage_logs WHERE api_key_id=$1", f.key.ID).Scan(&logTotal))
			actualDebit := decimal.RequireFromString(beforeBalance).Sub(decimal.RequireFromString(balance))
			assert.True(t, actualDebit.Equal(decimal.RequireFromString(tc.charge)), "per-request debit %s expected %s", actualDebit, tc.charge)
			if strings.HasPrefix(tc.name, "deepseek-") {
				var cached int
				require.NoError(t, db.QueryRowContext(ctx, "SELECT cache_read_tokens FROM usage_logs WHERE api_key_id=$1 ORDER BY id DESC LIMIT 1", f.key.ID).Scan(&cached))
				expected := 20
				if tc.name == "deepseek-standard-precedence" {
					expected = 10
				}
				if tc.name == "deepseek-standard-explicit-zero" {
					expected = 0
				}
				assert.Equal(t, expected, cached)
			}
			if tc.name == "images-odd-size" || tc.name == "images-aliased-4k" {
				var billedModel, requestedModel, upstreamModel, dimensions, mode string
				var count int
				require.NoError(t, db.QueryRowContext(ctx, "SELECT model,COALESCE(requested_model,''),COALESCE(upstream_model,''),image_count,COALESCE(image_input_size,''),COALESCE(billing_mode,'') FROM usage_logs WHERE api_key_id=$1 ORDER BY id DESC LIMIT 1", f.key.ID).Scan(&billedModel, &requestedModel, &upstreamModel, &count, &dimensions, &mode))
				wantModel, wantUpstream, wantSize := migrationSizedImage, migrationSizedImage, "1254x1254"
				if tc.name == "images-aliased-4k" {
					wantModel, wantUpstream, wantSize = migrationAliasedImage, migrationImageAliasTarget, "3840x1648"
				}
				assert.Equal(t, wantModel, billedModel, "requested-model tariff, not the different upstream-name price")
				assert.Equal(t, wantModel, requestedModel)
				assert.Equal(t, wantUpstream, upstreamModel)
				assert.Equal(t, wantSize, dimensions)
				assert.Equal(t, 1, count)
				assert.Equal(t, string(service.BillingModeImage), mode)
			}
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
			for _, a := range f.upstreamAccounts() {
				slots, err := concurrencyCache.GetAccountConcurrency(ctx, a.ID)
				require.NoError(t, err)
				assert.Zero(t, slots, "release account %d", a.ID)
			}
		})
	}
	billingCache.Stop() // deterministic barrier for native async cache writes
	h.assertNativeBalanceCache(t, initial.Sub(expectedTotal))
	var logCount, claims int
	require.NoError(t, db.QueryRowContext(ctx, "SELECT count(*) FROM usage_logs WHERE api_key_id=$1", f.key.ID).Scan(&logCount))
	require.NoError(t, db.QueryRowContext(ctx, "SELECT count(*) FROM usage_billing_dedup WHERE api_key_id=$1", f.key.ID).Scan(&claims))
	assert.Equal(t, 20, logCount)
	assert.Equal(t, 20, claims)
}
