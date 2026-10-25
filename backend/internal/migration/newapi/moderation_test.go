package newapi

import (
	"encoding/json"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"strings"
	"testing"
)

func moderationFixtureMapping(t *testing.T, b Bundle) ModerationMapping {
	t.Helper()
	hash, err := b.Fingerprint()
	require.NoError(t, err)
	return ModerationMapping{BundleSHA256: hash, Policy: nativeModerationPolicy, ExpectedSettingsSHA256: strings.Repeat("a", 64), PreservedPolicySHA256: strings.Repeat("b", 64)}
}

func TestModerationPlanPreservesEffectiveRulesAndRequiresActiveScopeReview(t *testing.T) {
	b, _ := routingBundleFixture(t)
	obligationRows(t, &b, "options", map[string]string{"key": "SensitiveWords", "value": "  Private-Needle词  \nprivate-needle词\n\n"})
	m := moderationFixtureMapping(t, b)
	p, err := PlanModeration(b, m)
	require.NoError(t, err)
	require.True(t, p.Ready, "%+v", p.Findings)
	assert.True(t, p.Active, "both source flags default true")
	assert.Equal(t, 2, p.SourceWordCount)
	assert.Equal(t, 1, p.EffectiveWordCount)
	assert.Equal(t, 1, p.NativeWordCount)
	raw, err := json.Marshal(p)
	require.NoError(t, err)
	assert.NotContains(t, strings.ToLower(string(raw)), "private-needle")
	m.Policy = ""
	p, err = PlanModeration(b, m)
	require.NoError(t, err)
	assert.False(t, p.Ready)
	require.NotEmpty(t, p.Findings)
	assert.Equal(t, "SOURCE_MODERATION_SCOPE_REVIEW_REQUIRED", p.Findings[0].Code)
}

func TestModerationPlanUsesSourceDefaultsAndRejectsNativeRuleTruncation(t *testing.T) {
	b, _ := routingBundleFixture(t)
	p, err := PlanModeration(b, moderationFixtureMapping(t, b))
	require.NoError(t, err)
	assert.True(t, p.Active)
	assert.Equal(t, []string{"test_sensitive"}, p.Keywords)
	obligationRows(t, &b, "options", map[string]string{"key": "SensitiveWords", "value": strings.Repeat("not-truncatable", 1000)})
	p, err = PlanModeration(b, moderationFixtureMapping(t, b))
	require.NoError(t, err)
	assert.False(t, p.Ready)
	require.NotEmpty(t, p.Findings)
	assert.Equal(t, "SOURCE_KEYWORDS_NOT_EXACTLY_REPRESENTABLE", p.Findings[0].Code)
}

func TestModerationPlanDoesNotActivateDisabledOrEmptySourceRules(t *testing.T) {
	for _, option := range []map[string]string{
		{"key": "CheckSensitiveEnabled", "value": "TRUE"},
		{"key": "CheckSensitiveOnPromptEnabled", "value": "false"},
		{"key": "SensitiveWords", "value": " \n\t "},
	} {
		b, _ := routingBundleFixture(t)
		obligationRows(t, &b, "options", option)
		p, err := PlanModeration(b, moderationFixtureMapping(t, b))
		require.NoError(t, err)
		assert.False(t, p.Active)
		assert.Empty(t, p.Keywords)
	}
	b, _ := routingBundleFixture(t)
	obligationRows(t, &b, "options", map[string]string{"key": "CheckSensitiveEnabled", "value": "false"}, map[string]string{"key": "CheckSensitiveEnabled", "value": "true"})
	_, err := PlanModeration(b, moderationFixtureMapping(t, b))
	require.ErrorContains(t, err, "duplicate source moderation")
}
