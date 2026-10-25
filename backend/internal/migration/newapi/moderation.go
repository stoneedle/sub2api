package newapi

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"reflect"
	"strings"
	"unicode/utf8"

	"github.com/Wei-Shaw/sub2api/internal/service"
)

const nativeModerationPolicy = "native-current-user-keywords-no-api-ban-or-email"

type ModerationMapping struct {
	BundleSHA256               string `json:"bundle_sha256"`
	Policy                     string `json:"policy"`
	ExpectedSettingsSHA256     string `json:"expected_native_moderation_sha256"`
	PreservedPolicySHA256      string `json:"preserved_native_moderation_policy_sha256"`
	NativeEnabledAtPreparation bool   `json:"native_enabled_at_preparation"`
}

type ModerationPlan struct {
	BundleSHA256       string    `json:"bundle_sha256"`
	CheckEnabled       bool      `json:"source_sensitive_check_enabled"`
	PromptCheckEnabled bool      `json:"source_prompt_check_enabled"`
	Active             bool      `json:"source_keyword_blocking_active"`
	SourceWordCount    int       `json:"source_nonempty_word_count"`
	EffectiveWordCount int       `json:"source_effective_case_insensitive_word_count"`
	NativeWordCount    int       `json:"native_word_count"`
	Keywords           []string  `json:"-"`
	Differences        []string  `json:"native_behavior_changes"`
	Findings           []Finding `json:"requires_resolution"`
	Ready              bool      `json:"ready_for_preactivation_native_moderation"`
}

func moderationKeywordSet(words []string) []string {
	set := map[string]bool{}
	for _, word := range words {
		if value := strings.ToLower(strings.TrimSpace(word)); value != "" {
			set[value] = true
		}
	}
	return sortedKeys(set)
}

func PlanModeration(b Bundle, m ModerationMapping) (*ModerationPlan, error) {
	if err := b.Validate(); err != nil {
		return nil, err
	}
	hash, err := b.Fingerprint()
	if err != nil {
		return nil, err
	}
	if hash != m.BundleSHA256 {
		return nil, errors.New("moderation mapping must name the exact source bundle fingerprint")
	}
	p := &ModerationPlan{BundleSHA256: hash, Findings: []Finding{}, Differences: []string{
		"source checks GetTokenCountMeta.CombineText before pricing: conversation roles/history/tool definitions can participate. Native keyword extraction checks current-user input. An active source policy requires explicit acceptance of this scope difference, not a silent reduction",
		"native keyword_only/pre_block/all-groups/all-models/100% replaces source lexical blocking; its shared risk-control gate must be enabled, with Prompt Audit disabled and no user exemptions. No API moderation, hit email, automatic ban, pre-hash ban or new paid violation policy is enabled. Native response/log retention remain native-owned",
		"case-insensitive duplicates are equivalent source rules. Native keyword normalization/limits are checked using its own parser; truncation or omission is refused, not silently accepted",
		"disabled or effectively empty source checks do not clear inactive native words, credentials or drafts; an already enabled native policy is not silently disabled. Source StopOnSensitiveEnabled has no observed relay consumer and is not converted into output filtering",
	}}
	validHash := func(s string) bool { v, e := hex.DecodeString(s); return e == nil && len(v) == sha256.Size }
	if !validHash(m.ExpectedSettingsSHA256) || !validHash(m.PreservedPolicySHA256) {
		p.Findings = append(p.Findings, Finding{Code: "NATIVE_MODERATION_BASELINE_REQUIRED", Detail: "capture native configuration and preserved policy with the native reader before replacement"})
	}
	values := map[string]string{"CheckSensitiveEnabled": "true", "CheckSensitiveOnPromptEnabled": "true", "SensitiveWords": "test_sensitive"}
	seen := map[string]bool{}
	rows, err := decodeRows[struct{ Key, Value string }](b, "options")
	if err != nil {
		return nil, err
	}
	for _, row := range rows {
		if _, ok := values[row.Key]; !ok {
			continue
		}
		if seen[row.Key] {
			return nil, errors.New("duplicate source moderation option; refusing ambiguous input policy")
		}
		seen[row.Key] = true
		values[row.Key] = row.Value
	}
	if !utf8.ValidString(values["SensitiveWords"]) {
		return nil, errors.New("invalid source keyword encoding; values suppressed")
	}
	p.CheckEnabled = values["CheckSensitiveEnabled"] == "true"
	p.PromptCheckEnabled = values["CheckSensitiveOnPromptEnabled"] == "true"
	words := []string{}
	for _, word := range strings.Split(values["SensitiveWords"], "\n") {
		if word = strings.TrimSpace(word); word != "" {
			words = append(words, word)
		}
	}
	p.SourceWordCount = len(words)
	p.EffectiveWordCount = len(moderationKeywordSet(words))
	p.Active = p.CheckEnabled && p.PromptCheckEnabled && p.EffectiveWordCount > 0
	if m.Policy != nativeModerationPolicy {
		code := "NATIVE_MODERATION_POLICY_REQUIRED"
		if p.Active {
			code = "SOURCE_MODERATION_SCOPE_REVIEW_REQUIRED"
		}
		p.Findings = append(p.Findings, Finding{Code: code, Detail: "explicit native-current-user-keywords-no-api-ban-or-email policy required; preparation is not scope acceptance"})
	}
	if p.Active {
		raw, err := json.Marshal(struct {
			Words []string `json:"blocked_keywords"`
		}{words})
		if err != nil {
			return nil, err
		}
		normalized, err := service.ParseContentModerationConfig(string(raw))
		if err != nil {
			return nil, errors.New("native keyword compilation failed; values suppressed")
		}
		p.Keywords = normalized.BlockedKeywords
		p.NativeWordCount = len(p.Keywords)
		if !reflect.DeepEqual(moderationKeywordSet(words), moderationKeywordSet(p.Keywords)) {
			p.Findings = append(p.Findings, Finding{Code: "SOURCE_KEYWORDS_NOT_EXACTLY_REPRESENTABLE", Detail: "native normalization would truncate or omit source rules; explicit source disposition required"})
		}
	}
	p.Ready = len(p.Findings) == 0
	return p, nil
}
