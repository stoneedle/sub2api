package newapi

import (
	"encoding/json"
	"testing"

	"github.com/Wei-Shaw/sub2api/internal/service"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestRoutingPublicDefaultsUseSourceEligibilityWithoutOpeningRevokedGroups(t *testing.T) {
	b, m := routingBundleFixture(t)
	for i, raw := range b.Tables["channels"].rows {
		var c sourceChannel
		require.NoError(t, json.Unmarshal(raw, &c))
		c.Group = "default,vip,removed,extra"
		updated, err := json.Marshal(c)
		require.NoError(t, err)
		b.Tables["channels"].rows[i] = updated
	}
	obligationRows(t, &b, "options",
		map[string]string{"key": "UserUsableGroups", "value": `{"vip":"","removed":""}`},
		map[string]string{"key": "group_ratio_setting.group_special_usable_group", "value": `{"default":{"-:removed":"","-:default":"","+:extra":""}}`},
		map[string]string{"key": "GroupGroupRatio", "value": `{}`},
		map[string]string{"key": "GroupRatio", "value": `{"default":1,"vip":1,"removed":1,"extra":1}`},
	)
	var err error
	m.BundleSHA256, err = b.Fingerprint()
	require.NoError(t, err)
	p, err := PlanRouting(b, m)
	require.NoError(t, err)
	require.True(t, p.Ready)
	fresh := service.User{}
	revoked := service.User{RestrictPublicGroups: true}
	for i, g := range p.Groups {
		public := g.SourceGroup != "removed"
		assert.Equal(t, public, g.DefaultUserPublic)
		assert.Equal(t, !public, g.Native.IsExclusive)
		id := int64(i + 1)
		assert.Equal(t, public, fresh.CanBindGroup(id, g.Native.IsExclusive))
		assert.False(t, revoked.CanBindGroup(id, g.Native.IsExclusive), "new public defaults must not restore old explicit revocations")
	}
}

func TestRoutingPublicDefaultsRefuseEligibilityWithoutSelectableSourceRate(t *testing.T) {
	b, m := routingBundleFixture(t)
	obligationRows(t, &b, "options",
		map[string]string{"key": "UserUsableGroups", "value": `{"default":""}`},
		map[string]string{"key": "group_ratio_setting.group_special_usable_group", "value": `{}`},
		map[string]string{"key": "GroupGroupRatio", "value": `{}`},
		map[string]string{"key": "GroupRatio", "value": `{}`},
	)
	var err error
	m.BundleSHA256, err = b.Fingerprint()
	require.NoError(t, err)
	p, err := PlanRouting(b, m)
	require.NoError(t, err)
	assert.False(t, p.Ready)
	require.Len(t, p.Findings, 1)
	assert.Equal(t, "DEFAULT_SIGNUP_SELECTABLE_GROUP_MAPPING_REQUIRED", p.Findings[0].Code)
}

func TestRoutingDefaultRateCannotBeSilentlyChangedToUsePublicGroups(t *testing.T) {
	b, m := routingBundleFixture(t)
	obligationRows(t, &b, "options",
		map[string]string{"key": "UserUsableGroups", "value": `{"default":""}`},
		map[string]string{"key": "group_ratio_setting.group_special_usable_group", "value": `{}`},
		map[string]string{"key": "GroupGroupRatio", "value": `{"default":{"default":0.08}}`},
	)
	var err error
	m.BundleSHA256, err = b.Fingerprint()
	require.NoError(t, err)
	p, err := PlanRouting(b, m)
	require.NoError(t, err)
	assert.False(t, p.Ready)
	require.Len(t, p.Findings, 1)
	assert.Equal(t, "DEFAULT_SIGNUP_RATE_MAPPING_REQUIRED", p.Findings[0].Code)
	assert.Equal(t, float64(1), p.Groups[0].Native.RateMultiplier, "never rewrite existing base prices merely to make signup defaults fit")
}
