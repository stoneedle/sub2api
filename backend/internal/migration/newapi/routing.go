package newapi

import (
	"encoding/json"
	"errors"
	"fmt"
	"net/url"
	"sort"
	"strings"

	"github.com/Wei-Shaw/sub2api/internal/pkg/openai_compat"
	"github.com/Wei-Shaw/sub2api/internal/service"
	"github.com/shopspring/decimal"
)

type sourceChannel struct {
	ID                int64   `json:"id"`
	Name              string  `json:"name"`
	Type              int     `json:"type"`
	Key               string  `json:"key"`
	Status            int     `json:"status"`
	BaseURL           *string `json:"base_url"`
	Models            string  `json:"models"`
	Group             string  `json:"group"`
	ModelMapping      *string `json:"model_mapping"`
	Priority          *int64  `json:"priority"`
	Weight            *int64  `json:"weight"`
	Setting           *string `json:"setting"`
	Settings          string  `json:"settings"`
	ParamOverride     *string `json:"param_override"`
	HeaderOverride    *string `json:"header_override"`
	StatusCodeMapping *string `json:"status_code_mapping"`
	Organization      *string `json:"open_ai_organization"`
	Remark            *string `json:"remark"`
	Other             string  `json:"other"`
	ChannelInfo       struct {
		MultiKey bool `json:"is_multi_key"`
	} `json:"channel_info"`
}

type RoutingMapping struct {
	BundleSHA256                  string                      `json:"bundle_sha256"`
	Policy                        string                      `json:"policy"` // native scheduling/request behavior, not the old gateway pipeline
	Concurrency                   int                         `json:"account_concurrency"`
	ArchiveChannels               map[int64]string            `json:"archive_channels"`
	RetirePolicies                map[int64]map[string]string `json:"retire_source_policies"`
	RouteOverrides                []RoutingRoute              `json:"route_overrides"`
	OpenAIResponsesModes          map[int64]string            `json:"openai_responses_modes"`
	ExpectedCurrentDefaultsSHA256 string                      `json:"expected_current_defaults_sha256,omitempty"`
}

type RoutingRoute struct {
	Group    string `json:"source_group"`
	Model    string `json:"public_model"`
	Platform string `json:"target_platform"`
}

type PlannedAccount struct {
	SourceID            int64           `json:"source_id"`
	SourceName          string          `json:"source_name"`
	SourceStatus        int             `json:"source_status"`
	SourcePriority      int64           `json:"source_priority"`
	SourceWeight        int64           `json:"source_weight"`
	Platform            string          `json:"native_platform"`
	Groups              []string        `json:"source_groups"`
	Models              []string        `json:"public_models"`
	OpenAIResponsesMode string          `json:"openai_responses_mode,omitempty"`
	Native              service.Account `json:"-"` // secret-bearing, never serialize a routing plan
}

type PlannedGroup struct {
	SourceGroup       string        `json:"source_group"`
	RateMultiplier    float64       `json:"rate_multiplier"`
	DefaultUserPublic bool          `json:"default_user_public"`
	RPMLimit          int           `json:"native_rpm_limit"`
	Models            []string      `json:"public_models"`
	Native            service.Group `json:"-"`
}

type RoutingPlan struct {
	BundleSHA256   string           `json:"bundle_sha256"`
	Policy         string           `json:"policy"`
	SignupRPMLimit int              `json:"native_signup_user_rpm_limit"`
	Accounts       []PlannedAccount `json:"accounts"`
	Groups         []PlannedGroup   `json:"groups"`
	Routes         []RoutingRoute   `json:"routes"`
	Archived       map[int64]string `json:"archived_source_channels"`
	Differences    []Finding        `json:"native_behavior_changes"`
	Findings       []Finding        `json:"requires_resolution"`
	Ready          bool             `json:"ready_for_disabled_routing_import"`
}

var sourcePlatforms = map[int]string{1: service.PlatformOpenAI, 14: service.PlatformAnthropic, 24: service.PlatformGemini, 25: service.PlatformKimi, 43: service.PlatformDeepseek, 48: service.PlatformGrok}

func RoutingMappingTemplate(b Bundle) (RoutingMapping, error) {
	if err := b.Validate(); err != nil {
		return RoutingMapping{}, err
	}
	channels, err := decodeRows[sourceChannel](b, "channels")
	if err != nil {
		return RoutingMapping{}, err
	}
	hash, err := b.Fingerprint()
	if err != nil {
		return RoutingMapping{}, err
	}
	m := RoutingMapping{BundleSHA256: hash, Policy: "native", Concurrency: 5, ArchiveChannels: map[int64]string{}, RetirePolicies: map[int64]map[string]string{}, RouteOverrides: []RoutingRoute{}, OpenAIResponsesModes: map[int64]string{}}
	for _, c := range channels {
		switch c.Type {
		case 1:
			// Preserve the ordinary CC entry rather than assuming an unprobed
			// provider has Responses. Other inbound formats use native bridges.
			m.OpenAIResponsesModes[c.ID] = string(openai_compat.ResponsesSupportModeForceChatCompletions)
		case 60:
			m.ArchiveChannels[c.ID] = "retire chained New API gateway; original record remains in the private bundle"
		case 61:
			m.ArchiveChannels[c.ID] = "retire legacy task-plugin runtime; historical tasks/media remain separately archived"
		}
	}
	return m, nil
}

func PlanRouting(b Bundle, m RoutingMapping) (*RoutingPlan, error) {
	if err := b.Validate(); err != nil {
		return nil, err
	}
	hash, err := b.Fingerprint()
	if err != nil {
		return nil, err
	}
	if hash != m.BundleSHA256 {
		return nil, errors.New("routing mapping fingerprint does not match this source bundle")
	}
	p := &RoutingPlan{BundleSHA256: hash, Policy: m.Policy, Accounts: []PlannedAccount{}, Groups: []PlannedGroup{}, Routes: []RoutingRoute{}, Archived: map[int64]string{}, Differences: []Finding{}, Findings: []Finding{}}
	if m.Policy != "native" || m.Concurrency <= 0 {
		return nil, errors.New("choose explicit native routing policy and positive account concurrency")
	}
	// The existing policy owns this cutover: no copied affinity rules, header
	// templates, retry settings or Redis counter/cache state become a runtime.
	p.Differences = append(p.Differences,
		Finding{Code: "NATIVE_SESSION_AFFINITY", Detail: "native group-isolated sticky scheduling rechecks platform/model/account eligibility. OpenAI explicit session headers outrank prompt_cache_key; Claude metadata must contain a recognized session identity, otherwise native content fallback applies. Native scheduling bindings, TTL/config and fallbacks replace source regex/gjson/rule/success-only-switch behavior; source affinity caches and observations are not imported"},
		Finding{Code: "NATIVE_UPSTREAM_HEADERS", Detail: "native protocol whitelists and account-owned static overrides replace conditional pass_headers/keep_origin templates. Force-CC deliberately excludes Codex-only headers; Responses and Anthropic use their existing protocol-specific whitelists. Standard prompt_cache_key survives OpenAI protocol conversion; client credentials/cookies and arbitrary headers are not forwarded"},
		Finding{Code: "NATIVE_FAILOVER_POLICY", Detail: "native status/error eligibility, same-account pool retries and configured account-switch budgets replace source RetryTimes/skip/status/constraint rules, not a numerical retry-count conversion. Composite routes do not fail over across platforms. Candidate exhaustion and rejected requests create no paid usage; completed failover attempts settle once. Native config remains the only retry/TTL configuration owner"},
		Finding{Code: "NATIVE_STICKY_SWITCH_BILLING_REVIEW", Detail: "existing native Anthropic bound-session account switches can reclassify ordinary input as cache-read billing. This disabled-routing plan is not approval of that financial difference; include it in the pending settlement-policy decision before price bindings or traffic activation"},
	)
	channels, err := decodeRows[sourceChannel](b, "channels")
	if err != nil {
		return nil, err
	}
	sort.Slice(channels, func(i, j int) bool { return channels[i].ID < channels[j].ID })
	seen := map[int64]bool{}
	// Graph records only declared source group/model edges. Native public
	// defaults must not accidentally make additional models or groups bindable.
	graph := map[string]map[string]map[string]int64{}
	for _, c := range channels {
		if c.ID <= 0 || seen[c.ID] {
			return nil, errors.New("invalid/duplicate source channel")
		}
		seen[c.ID] = true
		if reason, ok := m.ArchiveChannels[c.ID]; ok {
			if strings.TrimSpace(reason) == "" {
				return nil, errors.New("archiving a channel requires an explicit disposition")
			}
			p.Archived[c.ID] = reason
			continue
		}
		platform, ok := sourcePlatforms[c.Type]
		if !ok {
			p.Findings = append(p.Findings, Finding{Code: "CHANNEL_PROTOCOL_MAPPING_REQUIRED", Detail: fmt.Sprintf("channel %d type %d has no verified native converter", c.ID, c.Type)})
			continue
		}
		account, changes, err := convertAccount(c, platform, m.Concurrency, m.RetirePolicies[c.ID])
		if err != nil {
			p.Findings = append(p.Findings, Finding{Code: "CHANNEL_POLICY_MAPPING_REQUIRED", Detail: fmt.Sprintf("channel %d: %s", c.ID, err)})
			continue
		}
		if platform == service.PlatformOpenAI {
			mode := m.OpenAIResponsesModes[c.ID]
			if mode != string(openai_compat.ResponsesSupportModeForceChatCompletions) && mode != string(openai_compat.ResponsesSupportModeForceResponses) {
				p.Findings = append(p.Findings, Finding{Code: "OPENAI_UPSTREAM_PROTOCOL_REQUIRED", Detail: fmt.Sprintf("channel %d requires explicit force_chat_completions or force_responses; native unprobed auto assumes Responses, not source endpoint passthrough", c.ID)})
				continue
			}
			account.OpenAIResponsesMode = mode
			account.Native.Extra[openai_compat.ExtraKeyResponsesMode] = mode
			changes = append(changes, Finding{Code: "NATIVE_UPSTREAM_PROTOCOL", Detail: fmt.Sprintf("channel %d explicitly selects native %s; other text formats use native bridges, not source endpoint passthrough or proof of upstream capabilities", c.ID, mode)})
		}
		p.Differences = append(p.Differences, changes...)
		p.Accounts = append(p.Accounts, account)
		for _, g := range account.Groups {
			if graph[g] == nil {
				graph[g] = map[string]map[string]int64{}
			}
			for _, model := range account.Models {
				if graph[g][model] == nil {
					graph[g][model] = map[string]int64{}
				}
				if old, ok := graph[g][model][platform]; !ok || account.SourcePriority > old {
					graph[g][model][platform] = account.SourcePriority
				}
			}
		}
	}
	for id := range m.OpenAIResponsesModes {
		valid := false
		for _, c := range channels {
			if c.ID == id && c.Type == 1 {
				valid = true
				break
			}
		}
		if !valid {
			return nil, fmt.Errorf("OpenAI protocol choice references unknown/non-OpenAI channel %d", id)
		}
	}
	for id := range m.ArchiveChannels {
		if !seen[id] {
			return nil, fmt.Errorf("archive disposition references unknown channel %d", id)
		}
	}
	for id := range m.RetirePolicies {
		if !seen[id] {
			return nil, fmt.Errorf("policy retirement references unknown channel %d", id)
		}
		if _, archived := m.ArchiveChannels[id]; archived {
			return nil, errors.New("cannot retire policies on a channel already explicitly archived")
		}
	}
	accessPolicy, err := readSourceAccessPolicy(b)
	if err != nil {
		return nil, err
	}
	requestLimits, err := readSourceRequestLimits(b)
	if err != nil {
		return nil, err
	}
	if requestLimits.enabled {
		p.Differences = append(p.Differences, nativeRequestRateDifference())
	}
	defaultGroups := accessPolicy.eligible("default")
	publicGroups := []string{}
	configuredRates, err := accessPolicy.baseRateValues()
	if err != nil {
		return nil, err
	}
	groups := sortedKeys(graph)
	overrides := map[string]map[string]string{}
	for _, r := range m.RouteOverrides {
		if graph[r.Group] == nil || graph[r.Group][r.Model] == nil {
			return nil, errors.New("route override is not an existing source group/model edge")
		}
		if _, ok := graph[r.Group][r.Model][r.Platform]; !ok {
			return nil, errors.New("route override platform has no declared source account for this model")
		}
		if overrides[r.Group] == nil {
			overrides[r.Group] = map[string]string{}
		}
		if _, ok := overrides[r.Group][r.Model]; ok {
			return nil, errors.New("duplicate route override")
		}
		overrides[r.Group][r.Model] = r.Platform
	}
	for _, g := range groups {
		rate, err := accessPolicy.baseRate(g)
		if err != nil {
			return nil, fmt.Errorf("group %q ratio is malformed: %w", g, err)
		}
		if _, selectable := configuredRates[g]; defaultGroups[g] && !selectable {
			p.Findings = append(p.Findings, Finding{Code: "DEFAULT_SIGNUP_SELECTABLE_GROUP_MAPPING_REQUIRED", Detail: fmt.Sprintf("source default eligibility includes group %q without a selectable GroupRatio entry; explicit signup/key policy is required", g)})
		}
		if override, exists := accessPolicy.overrides["default"][g]; defaultGroups[g] && exists && !override.Equal(rate) {
			p.Findings = append(p.Findings, Finding{Code: "DEFAULT_SIGNUP_RATE_MAPPING_REQUIRED", Detail: fmt.Sprintf("source default user has a distinct absolute rate for group %q; do not expose a differently priced native public group or silently change existing base rates", g)})
		}
		if rate.IsNegative() || !rate.Equal(rate.Round(4)) || !rate.LessThan(decimal.New(1, 6)) {
			return nil, fmt.Errorf("group %q ratio cannot be represented in native numeric(10,4)", g)
		}
		rpm, err := requestLimits.rpm(g)
		if err != nil {
			return nil, fmt.Errorf("group %q: %w", g, err)
		}
		if defaultGroups[g] {
			publicGroups = append(publicGroups, g)
		}
		models := sortedKeys(graph[g])
		f, _ := rate.Float64()
		native := service.Group{Name: "New API / " + g, Description: "New API migration: native Composite routing and scheduling", Platform: service.PlatformComposite, RateMultiplier: f, IsExclusive: !defaultGroups[g], Status: service.StatusActive, SubscriptionType: service.SubscriptionTypeStandard, LongContextPricingEnabled: true, AllowImageGeneration: true, ImageRateMultiplier: 1, VideoRateMultiplier: 1, BatchImageDiscountMultiplier: 1, BatchImageHoldMultiplier: 1, PeakRateMultiplier: 1, ModelAllowlist: service.GroupModelAllowlist{Enabled: true, Models: models}, SupportedModelScopes: []string{}}
		native.RPMLimit = rpm
		p.Groups = append(p.Groups, PlannedGroup{SourceGroup: g, RateMultiplier: f, DefaultUserPublic: defaultGroups[g], RPMLimit: rpm, Models: models, Native: native})
		for _, model := range models {
			candidates := graph[g][model]
			platform := overrides[g][model]
			if platform == "" {
				detected, known := service.DetectModelPlatform(model)
				if _, ok := candidates[detected]; known && ok {
					platform = detected
				} else {
					for _, candidate := range sortedKeys(candidates) {
						if platform == "" || candidates[candidate] > candidates[platform] {
							platform = candidate
						}
					}
				}
			}
			if len(candidates) > 1 {
				p.Differences = append(p.Differences, Finding{Code: "NATIVE_SINGLE_PLATFORM_ROUTE", Detail: fmt.Sprintf("group=%q model=%q chooses %s from %v; cross-protocol failover is not ported", g, model, platform, sortedKeys(candidates))})
			}
			p.Routes = append(p.Routes, RoutingRoute{Group: g, Model: model, Platform: platform})
		}
	}
	p.SignupRPMLimit, err = requestLimits.ceiling(publicGroups)
	if err != nil {
		return nil, err
	}
	sort.Slice(p.Differences, func(i, j int) bool {
		a, b := p.Differences[i], p.Differences[j]
		if a.Code != b.Code {
			return a.Code < b.Code
		}
		return a.Detail < b.Detail
	})
	p.Ready = len(p.Findings) == 0
	return p, nil
}

func convertAccount(c sourceChannel, platform string, concurrency int, retired map[string]string) (PlannedAccount, []Finding, error) {
	p := PlannedAccount{SourceID: c.ID, SourceName: c.Name, SourceStatus: c.Status, Platform: platform, Groups: splitSourceList(c.Group), Models: splitSourceList(c.Models)}
	if c.Priority != nil {
		p.SourcePriority = *c.Priority
	}
	if c.Weight != nil {
		p.SourceWeight = *c.Weight
	}
	if len(p.Groups) == 0 || len(p.Models) == 0 {
		return p, nil, errors.New("source groups/models are empty; no broader defaults will be inferred")
	}
	for _, model := range p.Models {
		if strings.Contains(model, "*") {
			return p, nil, errors.New("wildcard source model requires an explicit native route conversion")
		}
	}
	if c.ChannelInfo.MultiKey || strings.ContainsAny(strings.TrimSpace(c.Key), "\r\n") || strings.TrimSpace(c.Key) == "" {
		return p, nil, errors.New("source credential is not one nonempty API key; multi-key pools require explicit account splitting")
	}
	if p.SourcePriority < -2147483647 || p.SourcePriority > 2147483647 {
		return p, nil, errors.New("priority cannot be inverted exactly into native int32")
	}
	changes := []Finding{}
	for _, field := range sortedKeys(retired) {
		reason := retired[field]
		if strings.TrimSpace(reason) == "" {
			return p, nil, errors.New("retiring a source policy requires an explicit reason")
		}
		switch field {
		case "param_override":
			if !nonemptyJSON(c.ParamOverride) {
				return p, nil, errors.New("there is no source parameter override to retire")
			}
			c.ParamOverride = nil
		case "header_override":
			if !nonemptyJSON(c.HeaderOverride) {
				return p, nil, errors.New("there is no source header override to retire")
			}
			c.HeaderOverride = nil
		default:
			return p, nil, fmt.Errorf("policy %q has no explicit retirement conversion", field)
		}
		changes = append(changes, Finding{Code: "RETIRED_SOURCE_POLICY", Detail: fmt.Sprintf("channel %d %s: %s; original policy remains in the private bundle", c.ID, field, reason)})
	}
	if nonemptyJSON(c.ParamOverride) || nonemptyJSON(c.StatusCodeMapping) {
		return p, nil, errors.New("source parameter/status-code mutation requires explicit native configuration or archival, not a hidden compatibility engine")
	}
	var settings map[string]any
	if c.Setting != nil && strings.TrimSpace(*c.Setting) != "" {
		if err := json.Unmarshal([]byte(*c.Setting), &settings); err != nil {
			return p, nil, errors.New("source channel setting is malformed")
		}
	}
	allowed := map[string]bool{"force_format": true, "pass_through_body_enabled": true, "proxy": true, "system_prompt": true, "system_prompt_override": true, "thinking_to_content": true, "http_protocol": true, "http2_connection_shards": true}
	for _, k := range sortedKeys(settings) {
		v := settings[k]
		if !nondefaultSetting(v) {
			continue
		}
		if !allowed[k] {
			return p, nil, fmt.Errorf("non-default setting %q needs a native owner", k)
		}
		if k != "force_format" && k != "pass_through_body_enabled" && !(k == "http_protocol" && v == "auto") {
			return p, nil, fmt.Errorf("non-default setting %q requires explicit translation", k)
		}
		changes = append(changes, Finding{Code: "NATIVE_REQUEST_POLICY", Detail: fmt.Sprintf("channel %d uses native protocol handling instead of source %s; native passthrough is not enabled because it bypasses account model filtering", c.ID, k)})
	}
	if strings.TrimSpace(c.Other) != "" {
		return p, nil, errors.New("source provider-specific other field needs explicit translation")
	}
	if strings.TrimSpace(c.Settings) != "" {
		var other map[string]any
		if err := json.Unmarshal([]byte(c.Settings), &other); err != nil {
			return p, nil, errors.New("source other settings are malformed")
		}
		for _, k := range sortedKeys(other) {
			v := other[k]
			if !nondefaultSetting(v) || strings.HasPrefix(k, "upstream_model_update_") {
				continue
			}
			switch k {
			case "allow_service_tier", "allow_speed", "allow_inference_geo", "allow_safety_identifier", "allow_include_obfuscation", "disable_task_polling_sleep":
				changes = append(changes, Finding{Code: "NATIVE_REQUEST_POLICY", Detail: fmt.Sprintf("channel %d adopts native handling instead of source %s", c.ID, k)})
			default:
				return p, nil, fmt.Errorf("non-default provider setting %q needs explicit native translation", k)
			}
		}
	}
	mapping := map[string]string{}
	if nonemptyJSON(c.ModelMapping) {
		if err := json.Unmarshal([]byte(*c.ModelMapping), &mapping); err != nil {
			return p, nil, errors.New("source model mapping is not a string map")
		}
	}
	nativeModels := map[string]any{}
	for _, model := range p.Models {
		upstream := model
		if value, ok := mapping[model]; ok {
			if strings.TrimSpace(value) == "" {
				return p, nil, errors.New("source model mapping contains an empty destination")
			}
			upstream = value
		}
		nativeModels[model] = upstream
	}
	credentials := map[string]any{"api_key": strings.TrimSpace(c.Key), "model_mapping": nativeModels}
	if platform == service.PlatformKimi || platform == service.PlatformDeepseek {
		credentials["account_mode"] = "payg"
		credentials["api_protocol"] = service.APIProtocolChatCompletions
	}
	if c.BaseURL != nil && strings.TrimSpace(*c.BaseURL) != "" {
		base := strings.TrimSpace(*c.BaseURL)
		u, err := url.Parse(base)
		if err != nil || u.Host == "" || (u.Scheme != "http" && u.Scheme != "https") || strings.ContainsAny(base, "?#") || u.User != nil {
			return p, nil, errors.New("base URL requires explicit native endpoint translation (URL suppressed)")
		}
		credentials["base_url"] = strings.TrimRight(base, "/")
	}
	headers := map[string]string{}
	if nonemptyJSON(c.HeaderOverride) {
		if err := json.Unmarshal([]byte(*c.HeaderOverride), &headers); err != nil {
			return p, nil, errors.New("source headers require native static string mapping")
		}
	}
	if c.Organization != nil && strings.TrimSpace(*c.Organization) != "" {
		headers["OpenAI-Organization"] = strings.TrimSpace(*c.Organization)
	}
	if len(headers) > 0 {
		for _, v := range headers {
			if strings.Contains(v, "${") || strings.Contains(v, "{{") {
				return p, nil, errors.New("dynamic source header templates have no verified native equivalent")
			}
		}
		credentials["header_override_enabled"] = true
		credentials["header_overrides"] = headers
		if err := service.NormalizeHeaderOverrideCredentials(credentials); err != nil {
			return p, nil, errors.New("source headers violate native header-override rules; values suppressed")
		}
	}
	one := float64(1)
	p.Native = service.Account{Name: c.Name, Notes: c.Remark, Platform: platform, Type: service.AccountTypeAPIKey, Credentials: credentials, Extra: map[string]any{"newapi_source_id": fmt.Sprint(c.ID)}, Concurrency: concurrency, Priority: -int(p.SourcePriority), RateMultiplier: &one, Status: service.StatusDisabled, Schedulable: false}
	if p.Native.Name == "" {
		p.Native.Name = fmt.Sprintf("New API channel %d", c.ID)
	}
	if len(headers) > 0 && !p.Native.IsHeaderOverrideEligible() {
		return p, nil, errors.New("native platform does not apply account header overrides")
	}
	return p, changes, nil
}

func nonemptyJSON(s *string) bool {
	if s == nil || strings.TrimSpace(*s) == "" || strings.TrimSpace(*s) == "null" {
		return false
	}
	var object map[string]json.RawMessage
	return json.Unmarshal([]byte(*s), &object) != nil || len(object) != 0
}
func nondefaultSetting(v any) bool {
	switch v := v.(type) {
	case nil:
		return false
	case bool:
		return v
	case string:
		return v != ""
	case float64:
		return v != 0
	case []any:
		return len(v) != 0
	case map[string]any:
		return len(v) != 0
	default:
		return true
	}
}
func splitSourceList(raw string) []string {
	seen := map[string]bool{}
	for _, s := range strings.Split(raw, ",") {
		if s = strings.TrimSpace(s); s != "" {
			seen[s] = true
		}
	}
	return sortedKeys(seen)
}
func sortedKeys[T any](m map[string]T) []string {
	out := make([]string, 0, len(m))
	for k := range m {
		out = append(out, k)
	}
	sort.Strings(out)
	return out
}
