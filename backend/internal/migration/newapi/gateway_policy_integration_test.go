//go:build integration

package newapi

import (
	"context"
	"encoding/json"
	"fmt"
	"maps"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/Wei-Shaw/sub2api/internal/pkg/openai_compat"
	"github.com/Wei-Shaw/sub2api/internal/service"
	"github.com/gin-gonic/gin"
	"github.com/shopspring/decimal"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"github.com/tidwall/gjson"
)

// Native sticky/cache/header owners, not a source rule interpreter. All HTTP
// requests terminate at migrationMemoryUpstream; PG and Redis remain real.
func TestNativeMigrationStickyAndHeaderPolicies(t *testing.T) {
	for _, scenario := range []string{"force-cc", "force-cc-body", "responses", "responses-body", "claude"} {
		t.Run(scenario, func(t *testing.T) {
			protocol, bodyOnly := strings.TrimSuffix(scenario, "-body"), strings.HasSuffix(scenario, "-body")
			h := newNativeMigrationHTTPFixture(t, nil)
			ctx := h.ctx
			account := h.account
			path := "/v1/responses"
			charge := decimal.RequireFromString("0.00007813")
			if protocol == "responses" {
				account.Extra[openai_compat.ExtraKeyResponsesMode] = string(openai_compat.ResponsesSupportModeForceResponses)
			}
			if protocol == "claude" {
				account, path = h.claudeAccount, "/v1/messages"
				charge = decimal.RequireFromString("0.00010438")
			}
			require.NoError(t, h.accountRepo.Update(ctx, account))
			metadataID := service.FormatMetadataUserID(strings.Repeat("a", 64), "", "123e4567-e89b-12d3-a456-426614174000", "2.1.78")
			bodyFor := func(turn string) string {
				if protocol == "claude" {
					data, err := json.Marshal(map[string]any{"model": "migration-settlement-token", "max_tokens": 16, "metadata": map[string]string{"user_id": metadataID}, "messages": []map[string]string{{"role": "user", "content": turn}}})
					require.NoError(t, err)
					return string(data)
				}
				return fmt.Sprintf(`{"model":"migration-settlement-token","input":%q,"prompt_cache_key":"body-cache-identity"}`, turn)
			}
			requestFor := func(body string) *http.Request {
				req := httptest.NewRequest("POST", path, strings.NewReader(body))
				req.Header.Set("Content-Type", "application/json")
				req.Header.Set("Authorization", "Bearer "+h.key.Key)
				if !bodyOnly {
					req.Header.Set("Session_id", "header-session-identity")
				}
				req.Header.Set("Originator", "codex_cli_rs")
				req.Header.Set("X-Codex-Turn-State", "fictional-turn-state")
				req.Header.Set("X-Stainless-Arch", "x64")
				req.Header.Set("Anthropic-Version", "2023-06-01")
				req.Header.Set("User-Agent", "migration-client/1.0")
				req.Header.Set("Cookie", "do-not-forward=fictional")
				req.Header.Set("X-Unreviewed-Header", "do-not-forward")
				req.RemoteAddr = "192.0.2.8:3210"
				return req
			}
			body := bodyFor("first turn")
			var hash string
			if protocol == "claude" {
				hash = "123e4567-e89b-12d3-a456-426614174000"
			} else {
				c, _ := gin.CreateTestContext(httptest.NewRecorder())
				c.Request = requestFor(body)
				hash = "openai:" + h.openai.GenerateSessionHash(c, []byte(body))
				withoutHeader, _ := gin.CreateTestContext(httptest.NewRecorder())
				withoutHeader.Request = requestFor(body)
				withoutHeader.Request.Header.Del("Session_id")
				bodyHash := "openai:" + h.openai.GenerateSessionHash(withoutHeader, []byte(body))
				require.NotEmpty(t, hash)
				if bodyOnly {
					require.Equal(t, bodyHash, hash, "prompt_cache_key alone drives native sticky scheduling")
				} else {
					require.NotEqual(t, hash, bodyHash, "native explicit session headers outrank prompt_cache_key")
				}
			}
			h.upstream.inspect = func(req *http.Request, body []byte, _ int64) {
				// Native Anthropic builders preserve wire casing, whereas Header.Get
				// only canonicalizes the lookup key. Observe HTTP case-insensitively.
				headers := http.Header{}
				for name, values := range req.Header {
					for _, value := range values {
						headers.Add(name, value)
					}
				}
				assert.Empty(t, req.Header.Get("Cookie"))
				assert.Empty(t, req.Header.Get("X-Unreviewed-Header"))
				assert.Equal(t, "migration-client/1.0", req.Header.Get("User-Agent"))
				if protocol == "claude" {
					assert.Equal(t, "/v1/messages", req.URL.Path)
					assert.Equal(t, "synthetic-not-real", req.Header.Get("X-Api-Key"))
					assert.Empty(t, req.Header.Get("Authorization"))
					assert.Equal(t, "x64", req.Header.Get("X-Stainless-Arch"))
					assert.Equal(t, "2023-06-01", headers.Get("Anthropic-Version"))
					assert.Equal(t, metadataID, gjson.GetBytes(body, "metadata.user_id").String())
				} else {
					assert.Equal(t, "Bearer synthetic-not-real", req.Header.Get("Authorization"))
					assert.Equal(t, "body-cache-identity", gjson.GetBytes(body, "prompt_cache_key").String(), "standard prompt-cache field must survive native protocol conversion")
					if protocol == "force-cc" {
						assert.Equal(t, "/v1/chat/completions", req.URL.Path)
						assert.Empty(t, req.Header.Get("Session_id"), "CC trust domain deliberately excludes Codex session headers")
						assert.Empty(t, req.Header.Get("Originator"))
						assert.Empty(t, req.Header.Get("X-Codex-Turn-State"))
					} else {
						assert.Equal(t, "/v1/responses", req.URL.Path)
						wantSession := "header-session-identity"
						if bodyOnly {
							wantSession = ""
						}
						assert.Equal(t, wantSession, req.Header.Get("Session_id"))
						assert.Equal(t, "codex_cli_rs", req.Header.Get("Originator"))
						assert.Equal(t, "fictional-turn-state", req.Header.Get("X-Codex-Turn-State"))
					}
				}
			}
			forward := func(turn string, expectedAccount int64) {
				before := h.upstream.calls
				w := httptest.NewRecorder()
				h.router.ServeHTTP(w, requestFor(bodyFor(turn)))
				require.Equal(t, http.StatusOK, w.Code, w.Body.String())
				require.Equal(t, before+1, h.upstream.calls)
				selected := h.upstream.accountIDs[before]
				if expectedAccount != 0 {
					assert.Equal(t, expectedAccount, selected)
				}
				bound, err := h.gatewayCache.GetSessionAccountID(ctx, h.group.ID, hash)
				require.NoError(t, err)
				assert.Equal(t, selected, bound, "successful request owns the next native binding")
			}
			forward("first turn", account.ID)
			ttl, err := h.rdb.PTTL(ctx, fmt.Sprintf("sticky_session:%d:%s", h.group.ID, hash)).Result()
			require.NoError(t, err)
			assert.Greater(t, ttl, 59*time.Minute)
			assert.LessOrEqual(t, ttl, time.Hour)
			_, err = h.gatewayCache.GetSessionAccountID(ctx, 0, hash)
			assert.ErrorIs(t, err, service.ErrStickySessionNotFound, "same conversation does not escape its native group")
			// Reuse a synthetic fixture-owned account as an alternate of the same
			// platform. No existing imported account or extra resource is touched.
			backup := h.otherAccounts[service.PlatformGemini]
			backup.Platform = account.Platform
			backup.Credentials = maps.Clone(account.Credentials)
			backup.Extra = maps.Clone(account.Extra)
			require.NoError(t, h.accountRepo.Update(ctx, backup))
			forward("changed content, same session", account.ID)
			account.Status, account.Schedulable = service.StatusDisabled, false
			require.NoError(t, h.accountRepo.Update(ctx, account))
			forward("disabled binding must not dispatch", backup.ID)
			account.Status, account.Schedulable = service.StatusActive, true
			require.NoError(t, h.accountRepo.Update(ctx, account))
			forward("old account recovered, retain new binding", backup.ID)
			// Expire both native hash versions: expiring only the primary would
			// legitimately read the native short-lived legacy-hash binding.
			iter := h.rdb.Scan(ctx, 0, fmt.Sprintf("sticky_session:%d:*", h.group.ID), 100).Iterator()
			for iter.Next(ctx) {
				require.NoError(t, h.rdb.PExpire(ctx, iter.Val(), 0).Err())
			}
			require.NoError(t, iter.Err())
			_, err = h.gatewayCache.GetSessionAccountID(ctx, h.group.ID, hash)
			assert.ErrorIs(t, err, service.ErrStickySessionNotFound)
			forward("expired binding can select afresh", 0)
			beforeDenied := h.upstream.calls
			denied := httptest.NewRecorder()
			h.router.ServeHTTP(denied, requestFor(strings.Replace(bodyFor("same session, ungranted model"), "migration-settlement-token", "not-granted", 1)))
			assert.Equal(t, http.StatusNotFound, denied.Code, denied.Body.String())
			assert.Equal(t, beforeDenied, h.upstream.calls, "a bound account cannot bypass model permissions")
			h.assertNativeHTTPSettlement(t, charge.Mul(decimal.NewFromInt(5)), 5)
		})
	}
}

func TestNativeMigrationFailoverSettlesOnlyCompletedAttempt(t *testing.T) {
	for _, tc := range []struct {
		name, protocol, charge string
		statuses               []int
		status, calls, entries int
		pool                   bool
	}{
		{"force-cc-switch", "force-cc", "0.00007813", []int{401, 200}, 200, 2, 1, false},
		{"responses-switch", "responses", "0.00007813", []int{401, 200}, 200, 2, 1, false},
		// Account switching preserves actual upstream usage, not synthetic cache hits.
		{"claude-bound-switch", "claude", "0.00010438", []int{401, 200}, 200, 2, 1, false},
		{"force-cc-candidates-exhausted", "force-cc", "0", []int{500, 500}, 502, 2, 0, false},
		{"force-cc-invalid-request-no-retry", "force-cc", "0", []int{400, 200}, 400, 1, 0, false},
		{"native-pool-same-account-retry", "force-cc", "0.00007813", []int{401, 200}, 200, 2, 1, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			h := newNativeMigrationHTTPFixture(t, nil)
			t.Logf("native config: switches=%d, gemini_switches=%d, openai_sticky_ttl_seconds=%d; not a source RetryTimes conversion", h.cfg.Gateway.MaxAccountSwitches, h.cfg.Gateway.MaxAccountSwitchesGemini, h.cfg.Gateway.OpenAIWS.StickySessionTTLSeconds)
			account, path := h.account, "/v1/responses"
			body := `{"model":"migration-settlement-token","input":"controlled","prompt_cache_key":"migration-failover"}`
			hash := service.DeriveSessionHashFromSeed("migration-failover")
			cacheHash := "openai:" + hash
			if tc.protocol == "responses" {
				account.Extra[openai_compat.ExtraKeyResponsesMode] = string(openai_compat.ResponsesSupportModeForceResponses)
			}
			if tc.protocol == "claude" {
				account, path, hash = h.claudeAccount, "/v1/messages", "123e4567-e89b-12d3-a456-426614174001"
				metadata := service.FormatMetadataUserID(strings.Repeat("b", 64), "", hash, "2.1.78")
				body = fmt.Sprintf(`{"model":"migration-settlement-token","messages":[{"role":"user","content":"controlled"}],"max_tokens":16,"metadata":{"user_id":%q}}`, metadata)
				cacheHash = hash
			}
			if tc.pool {
				account.Credentials["pool_mode"] = true
				account.Credentials["pool_mode_retry_count"] = 1
			}
			require.NoError(t, h.accountRepo.Update(h.ctx, account))
			backup := h.otherAccounts[service.PlatformGemini]
			backup.Platform, backup.Credentials, backup.Extra = account.Platform, maps.Clone(account.Credentials), maps.Clone(account.Extra)
			require.NoError(t, h.accountRepo.Update(h.ctx, backup))
			if tc.protocol == "claude" {
				require.NoError(t, h.claude.BindStickySession(h.ctx, &h.group.ID, hash, account.ID))
			} else {
				require.NoError(t, h.openai.BindStickySession(h.ctx, &h.group.ID, hash, account.ID))
			}
			h.upstream.statuses = append([]int(nil), tc.statuses...)
			req := httptest.NewRequest("POST", path, strings.NewReader(body))
			req.Header.Set("Authorization", "Bearer "+h.key.Key)
			req.Header.Set("Content-Type", "application/json")
			req.RemoteAddr = "192.0.2.8:3210"
			w := httptest.NewRecorder()
			h.router.ServeHTTP(w, req)
			require.Equal(t, tc.status, w.Code, w.Body.String())
			require.Len(t, h.upstream.accountIDs, tc.calls)
			assert.Equal(t, account.ID, h.upstream.accountIDs[0])
			if tc.calls > 1 {
				want := backup.ID
				if tc.pool {
					want = account.ID
				}
				assert.Equal(t, want, h.upstream.accountIDs[1], "same-account retries and account switches have different budgets")
			}
			if tc.entries > 0 {
				bound, err := h.gatewayCache.GetSessionAccountID(h.ctx, h.group.ID, cacheHash)
				require.NoError(t, err)
				assert.Equal(t, h.upstream.accountIDs[len(h.upstream.accountIDs)-1], bound)
				var chargedAccount int64
				require.NoError(t, h.db.QueryRowContext(h.ctx, "SELECT account_id FROM usage_logs WHERE api_key_id=$1", h.key.ID).Scan(&chargedAccount))
				assert.Equal(t, bound, chargedAccount, "failed attempts never acquire a paid usage row")
				if tc.protocol == "claude" {
					var inputTokens, cacheReadTokens int
					require.NoError(t, h.db.QueryRowContext(h.ctx, "SELECT input_tokens,cache_read_tokens FROM usage_logs WHERE api_key_id=$1", h.key.ID).Scan(&inputTokens, &cacheReadTokens))
					assert.Equal(t, 10, inputTokens)
					assert.Equal(t, 20, cacheReadTokens)
				}
			}
			h.assertNativeHTTPSettlement(t, decimal.RequireFromString(tc.charge), tc.entries)
		})
	}
}

// Reconciles the observable wallet/Key/window/ledger/dedup/cache and releases;
// this is a shared migration financial invariant, not a scheduler detail check.
func (h *nativeMigrationHTTPFixture) assertNativeHTTPSettlement(t *testing.T, debit decimal.Decimal, entries int) {
	t.Helper()
	h.billingCache.Stop()
	var balance, quota, window, logged string
	var logs, claims int
	require.NoError(t, h.db.QueryRowContext(h.ctx, "SELECT balance::text FROM users WHERE id=$1", h.owner.ID).Scan(&balance))
	require.NoError(t, h.db.QueryRowContext(h.ctx, "SELECT quota_used::text,usage_5h::text FROM api_keys WHERE id=$1", h.key.ID).Scan(&quota, &window))
	require.NoError(t, h.db.QueryRowContext(h.ctx, "SELECT COALESCE(sum(actual_cost),0)::text,count(*) FROM usage_logs WHERE api_key_id=$1", h.key.ID).Scan(&logged, &logs))
	require.NoError(t, h.db.QueryRowContext(h.ctx, "SELECT count(*) FROM usage_billing_dedup WHERE api_key_id=$1", h.key.ID).Scan(&claims))
	assert.True(t, decimal.RequireFromString("1.000002").Sub(decimal.RequireFromString(balance)).Equal(debit), "wallet=%s, debit=%s", balance, debit)
	assert.True(t, decimal.RequireFromString(quota).Sub(decimal.RequireFromString("0.00001")).Equal(debit))
	assert.True(t, decimal.RequireFromString(window).Equal(debit))
	assert.True(t, decimal.RequireFromString(logged).Equal(debit))
	assert.Equal(t, entries, logs)
	assert.Equal(t, entries, claims)
	h.assertNativeBalanceCache(t, decimal.RequireFromString(balance))
	userSlots, err := h.concurrencyCache.GetUserConcurrency(h.ctx, h.owner.ID)
	require.NoError(t, err)
	assert.Zero(t, userSlots)
	reserved, err := h.rdb.ZCard(h.ctx, fmt.Sprintf("billing:inflight:{%d}", h.owner.ID)).Result()
	require.NoError(t, err)
	assert.Zero(t, reserved)
	for _, account := range h.upstreamAccounts() {
		slots, err := h.concurrencyCache.GetAccountConcurrency(context.Background(), account.ID)
		require.NoError(t, err)
		assert.Zero(t, slots, "release account %d", account.ID)
	}
}
