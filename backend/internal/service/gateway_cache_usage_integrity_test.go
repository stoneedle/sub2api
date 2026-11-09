//go:build unit

package service

import (
	"context"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/Wei-Shaw/sub2api/internal/config"
	"github.com/gin-gonic/gin"
	"github.com/stretchr/testify/require"
)

func cacheUsageIntegrityCases() []struct {
	name  string
	extra map[string]any
} {
	return []struct {
		name  string
		extra map[string]any
	}{
		{"global request TTL injection", nil},
		{"legacy account 5m override", map[string]any{"cache_ttl_override_enabled": true, "cache_ttl_override_target": "5m"}},
		{"legacy account 1h override", map[string]any{"cache_ttl_override_enabled": true, "cache_ttl_override_target": "1h"}},
	}
}

func configureCacheUsageIntegritySettings(t *testing.T, svc *GatewayService) {
	t.Helper()
	gatewayForwardingCache.Store(&cachedGatewayForwardingSettings{})
	t.Cleanup(func() { gatewayForwardingCache.Store(&cachedGatewayForwardingSettings{}) })
	svc.settingService = NewSettingService(&gatewayTTLSettingRepo{data: map[string]string{
		SettingKeyEnableAnthropicCacheTTL1hInjection: "true",
	}}, &config.Config{})
}

func TestAnthropicResponsesPreserveReportedCacheTTLBuckets(t *testing.T) {
	gin.SetMode(gin.TestMode)
	for _, tc := range cacheUsageIntegrityCases() {
		for _, stream := range []bool{false, true} {
			name := tc.name + "/nonstream"
			if stream {
				name = tc.name + "/stream"
			}
			t.Run(name, func(t *testing.T) {
				svc := newMinimalGatewayService()
				configureCacheUsageIntegritySettings(t, svc)
				account := &Account{ID: 1, Platform: PlatformAnthropic, Type: AccountTypeOAuth, Extra: tc.extra}
				usageJSON := `{"input_tokens":0,"output_tokens":1,"cache_creation_input_tokens":7,"cache_creation":{"ephemeral_5m_input_tokens":2,"ephemeral_1h_input_tokens":5}}`
				body := `{"type":"message","usage":` + usageJSON + `}`
				if stream {
					body = "data: {\"type\":\"message_start\",\"message\":{\"usage\":" + usageJSON + "}}\n\n" +
						"data: {\"type\":\"message_delta\",\"usage\":{\"output_tokens\":1}}\n\n" +
						"data: [DONE]\n\n"
				}
				rec := httptest.NewRecorder()
				c, _ := gin.CreateTestContext(rec)
				c.Request = httptest.NewRequest(http.MethodPost, "/v1/messages", nil)
				resp := &http.Response{StatusCode: http.StatusOK, Header: http.Header{}, Body: io.NopCloser(strings.NewReader(body))}
				var usage *ClaudeUsage
				if stream {
					result, err := svc.handleStreamingResponse(context.Background(), resp, c, account, time.Now(), "model", "model", false)
					require.NoError(t, err)
					usage = result.usage
					require.Contains(t, rec.Body.String(), `"ephemeral_5m_input_tokens":2`)
					require.Contains(t, rec.Body.String(), `"ephemeral_1h_input_tokens":5`)
				} else {
					var err error
					usage, err = svc.handleNonStreamingResponse(context.Background(), resp, c, account, "model", "model")
					require.NoError(t, err)
					require.JSONEq(t, body, rec.Body.String())
				}
				require.Equal(t, 7, usage.CacheCreationInputTokens)
				require.Equal(t, 2, usage.CacheCreation5mTokens)
				require.Equal(t, 5, usage.CacheCreation1hTokens)
			})
		}
	}
}

func TestAnthropicBillingPreservesReportedCacheTTLBuckets(t *testing.T) {
	for _, tc := range cacheUsageIntegrityCases() {
		t.Run(tc.name, func(t *testing.T) {
			usageRepo := &openAIRecordUsageLogRepoStub{}
			billingRepo := &openAIRecordUsageBillingRepoStub{result: &UsageBillingApplyResult{Applied: true, CacheUpdatesHandled: true}}
			svc := newGatewayRecordUsageServiceWithBillingRepoForTest(usageRepo, billingRepo, &openAIRecordUsageUserRepoStub{}, &openAIRecordUsageSubRepoStub{})
			configureCacheUsageIntegritySettings(t, svc)
			svc.billingService, svc.resolver = newTokenCostTestEnv(t, PlatformAnthropic, []ChannelModelPricing{{
				Platform: PlatformAnthropic, Models: []string{"ttl-meter"}, BillingMode: BillingModeToken,
				InputPrice: testPtrFloat64(0), OutputPrice: testPtrFloat64(0), CacheReadPrice: testPtrFloat64(0),
				CacheWritePrice: testPtrFloat64(1), CacheWrite1hPrice: testPtrFloat64(2),
			}}, nil)
			groupID := int64(100)
			err := svc.RecordUsage(context.Background(), &RecordUsageInput{
				Result: &ForwardResult{RequestID: "ttl-integrity", Model: "ttl-meter", Usage: ClaudeUsage{
					CacheCreationInputTokens: 7, CacheCreation5mTokens: 2, CacheCreation1hTokens: 5,
				}},
				APIKey: &APIKey{ID: 3, GroupID: &groupID, Group: &Group{ID: groupID, Platform: PlatformAnthropic, RateMultiplier: 1}},
				User:   &User{ID: 4}, Account: &Account{ID: 5, Platform: PlatformAnthropic, Type: AccountTypeOAuth, Extra: tc.extra},
			})
			require.NoError(t, err)
			require.Equal(t, 2, usageRepo.lastLog.CacheCreation5mTokens)
			require.Equal(t, 5, usageRepo.lastLog.CacheCreation1hTokens)
			require.False(t, usageRepo.lastLog.CacheTTLOverridden)
			require.Equal(t, 12.0, usageRepo.lastLog.CacheCreationCost, "2 five-minute tokens at 1 + 5 one-hour tokens at 2")
			require.Equal(t, 12.0, billingRepo.lastCmd.BalanceCost)
		})
	}
}
