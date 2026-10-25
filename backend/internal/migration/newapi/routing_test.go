package newapi

import (
	"encoding/json"
	"fmt"
	"strings"
	"testing"

	"github.com/Wei-Shaw/sub2api/internal/service"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func routingBundleFixture(t *testing.T) (Bundle, RoutingMapping) {
	t.Helper()
	b, _ := userBundleFixture(t)
	obligationRows(t, &b, "options",
		map[string]string{"key": "UserUsableGroups", "value": `{"default":""}`},
		map[string]string{"key": "group_ratio_setting.group_special_usable_group", "value": `{}`},
		map[string]string{"key": "GroupGroupRatio", "value": `{}`},
	)
	for i, kind := range []int{1, 14, 24, 25, 43, 48} {
		priority := int64(100 - i)
		weight := int64(50)
		base := "https://provider.example.test"
		c := sourceChannel{ID: int64(i + 1), Name: fmt.Sprintf("migration-fixture-%d", kind), Type: kind, Key: fmt.Sprintf("synthetic-key-%d", kind), Status: 1, BaseURL: &base, Models: fmt.Sprintf("public-%d", kind), Group: "default", Priority: &priority, Weight: &weight}
		if kind == 1 || kind == 14 {
			c.Models += ",claude-migration-check"
		}
		if kind == 14 {
			mapped := `{"public-14":"upstream-private-alias"}`
			c.ModelMapping = &mapped
		}
		raw, err := json.Marshal(c)
		require.NoError(t, err)
		b.Tables["channels"].rows = append(b.Tables["channels"].rows, raw)
		b.Inventory.Channels = append(b.Inventory.Channels, Channel{ID: c.ID, Type: kind, Status: 1})
	}
	b.Inventory.RowCounts["channels"] = 6
	m, err := RoutingMappingTemplate(b)
	require.NoError(t, err)
	return b, m
}

func TestRoutingPlanUsesNativeProviderOwnerAndExplicitModelGraph(t *testing.T) {
	b, m := routingBundleFixture(t)
	p, err := PlanRouting(b, m)
	require.NoError(t, err)
	require.True(t, p.Ready, "%+v", p.Findings)
	require.Len(t, p.Accounts, 6)
	require.Len(t, p.Groups, 1)
	assert.Len(t, p.Routes, 7)
	for i, a := range p.Accounts {
		assert.Equal(t, sourcePlatforms[[]int{1, 14, 24, 25, 43, 48}[i]], a.Platform)
		assert.Equal(t, -int(a.SourcePriority), a.Native.Priority, "source higher-priority-first becomes native lower-priority-first")
		assert.Equal(t, service.StatusDisabled, a.Native.Status)
		assert.False(t, a.Native.Schedulable)
		assert.Nil(t, a.Native.LoadFactor, "source roulette weight is not a native load-factor setting")
		for _, model := range a.Models {
			assert.True(t, a.Native.IsModelSupported(model))
		}
		assert.False(t, a.Native.IsModelSupported("undeclared-premium"))
	}
	assert.Equal(t, "upstream-private-alias", p.Accounts[1].Native.GetMappedModel("public-14"))
	assert.False(t, p.Groups[0].Native.IsExclusive, "the source default signup class can bind its own group through native public semantics")
	assert.False(t, p.Groups[0].Native.ModelAllowlist.Allows("undeclared-premium"))
	for _, r := range p.Routes {
		if r.Model == "claude-migration-check" {
			assert.Equal(t, service.PlatformAnthropic, r.Platform, "use the native provider owner, not the old cross-protocol gateway priority")
		}
	}
	m.RouteOverrides = []RoutingRoute{{Group: "default", Model: "claude-migration-check", Platform: service.PlatformOpenAI}}
	p, err = PlanRouting(b, m)
	require.NoError(t, err)
	for _, r := range p.Routes {
		if r.Model == "claude-migration-check" {
			assert.Equal(t, service.PlatformOpenAI, r.Platform)
		}
	}
	raw, err := json.Marshal(p)
	require.NoError(t, err)
	assert.NotContains(t, string(raw), "synthetic-key-")
}

func TestRoutingPlanRequiresExplicitNativeOpenAIProtocolWithoutFabricatedProbe(t *testing.T) {
	b, m := routingBundleFixture(t)
	delete(m.OpenAIResponsesModes, 1)
	p, err := PlanRouting(b, m)
	require.NoError(t, err)
	assert.False(t, p.Ready)
	assert.Contains(t, fmt.Sprint(p.Findings), "OPENAI_UPSTREAM_PROTOCOL_REQUIRED")
	for _, mode := range []string{"force_chat_completions", "force_responses"} {
		m.OpenAIResponsesModes[1] = mode
		p, err = PlanRouting(b, m)
		require.NoError(t, err)
		require.True(t, p.Ready, "%+v", p.Findings)
		assert.Equal(t, mode, p.Accounts[0].OpenAIResponsesMode)
		assert.Equal(t, mode, p.Accounts[0].Native.Extra["openai_responses_mode"])
		assert.NotContains(t, p.Accounts[0].Native.Extra, "openai_responses_supported", "explicit policy is not probe evidence")
		assert.False(t, p.Accounts[0].Native.IsOpenAIPassthroughEnabled())
		assert.False(t, p.Accounts[0].Native.IsModelSupported("undeclared-premium"))
	}
	m.OpenAIResponsesModes[1] = "auto"
	p, err = PlanRouting(b, m)
	require.NoError(t, err)
	assert.False(t, p.Ready, "unprobed native auto is not an approved source protocol policy")
	m.OpenAIResponsesModes[2] = "force_responses"
	_, err = PlanRouting(b, m)
	require.ErrorContains(t, err, "unknown/non-OpenAI channel")
}

func TestRoutingPlanDoesNotSilentlyDropUnsupportedChannelBehavior(t *testing.T) {
	for _, tc := range []struct {
		name   string
		change func(*sourceChannel)
	}{
		{"unknown protocol", func(c *sourceChannel) { c.Type = 999 }},
		{"multiple credentials", func(c *sourceChannel) { c.ChannelInfo.MultiKey = true }},
		{"custom prompt", func(c *sourceChannel) { s := `{"system_prompt":"business instruction"}`; c.Setting = &s }},
		{"request mutation", func(c *sourceChannel) { s := `{"temperature":0}`; c.ParamOverride = &s }},
		{"privacy filter", func(c *sourceChannel) { c.Settings = `{"disable_store":true}` }},
		{"dynamic headers", func(c *sourceChannel) { s := `{"x-token":"${api_key}"}`; c.HeaderOverride = &s }},
		{"custom full endpoint", func(c *sourceChannel) { s := "https://provider.example.test/custom#"; c.BaseURL = &s }},
	} {
		t.Run(tc.name, func(t *testing.T) {
			b, _ := routingBundleFixture(t)
			var c sourceChannel
			require.NoError(t, json.Unmarshal(b.Tables["channels"].rows[0], &c))
			tc.change(&c)
			raw, err := json.Marshal(c)
			require.NoError(t, err)
			b.Tables["channels"].rows[0] = raw
			m, err := RoutingMappingTemplate(b)
			require.NoError(t, err)
			p, err := PlanRouting(b, m)
			require.NoError(t, err)
			assert.False(t, p.Ready)
			assert.NotEmpty(t, p.Findings)
			m.ArchiveChannels[c.ID] = "explicitly retired in this synthetic contract fixture"
			p, err = PlanRouting(b, m)
			require.NoError(t, err)
			assert.True(t, p.Ready)
			assert.Len(t, p.Accounts, 5)
		})
	}
}

func TestExplicitPolicyRetirementKeepsProviderDataAndOriginalArchive(t *testing.T) {
	b, _ := routingBundleFixture(t)
	var c sourceChannel
	require.NoError(t, json.Unmarshal(b.Tables["channels"].rows[0], &c))
	params, headers := `{"temperature":0}`, `{"*":["User-Agent"]}`
	c.ParamOverride, c.HeaderOverride = &params, &headers
	raw, err := json.Marshal(c)
	require.NoError(t, err)
	b.Tables["channels"].rows[0] = raw
	m, err := RoutingMappingTemplate(b)
	require.NoError(t, err)
	m.RetirePolicies[c.ID] = map[string]string{"param_override": "adopt native request policy", "header_override": "adopt native protocol header handling"}
	p, err := PlanRouting(b, m)
	require.NoError(t, err)
	require.True(t, p.Ready)
	assert.Len(t, p.Accounts, 6, "retire an obsolete policy, not the valid provider credential/model/group data")
	assert.Equal(t, c.Key, p.Accounts[0].Native.GetCredential("api_key"))
	assert.False(t, p.Accounts[0].Native.IsHeaderOverrideEnabled())
	assert.Equal(t, raw, []byte(b.Tables["channels"].rows[0]), "source archival data is immutable")
	again, err := PlanRouting(b, m)
	require.NoError(t, err)
	a, err := json.Marshal(p)
	require.NoError(t, err)
	z, err := json.Marshal(again)
	require.NoError(t, err)
	assert.Equal(t, a, z, "same snapshot and decisions produce a deterministic native plan")
}

func TestRoutingConversionRecognizesEffectiveEmptySettings(t *testing.T) {
	b, _ := routingBundleFixture(t)
	var c sourceChannel
	require.NoError(t, json.Unmarshal(b.Tables["channels"].rows[0], &c))
	empty := "{ }"
	c.ParamOverride = &empty
	c.StatusCodeMapping = &empty
	settings := `{"force_format":false,"proxy":"","http2_connection_shards":0}`
	c.Setting = &settings
	c.Settings = `{"allow_service_tier":false,"upstream_model_update_last_detected_models":["not-a-routing-rule"]}`
	raw, err := json.Marshal(c)
	require.NoError(t, err)
	b.Tables["channels"].rows[0] = raw
	m, err := RoutingMappingTemplate(b)
	require.NoError(t, err)
	p, err := PlanRouting(b, m)
	require.NoError(t, err)
	assert.True(t, p.Ready, "serialized settings are not by themselves a behavior gap")
	assert.NotContains(t, strings.Join(p.Accounts[0].Models, ","), "not-a-routing-rule")
}
