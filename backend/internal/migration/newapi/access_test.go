package newapi

import (
	"encoding/json"
	"strings"
	"testing"

	"github.com/Wei-Shaw/sub2api/internal/service"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func accessBundleFixture(t *testing.T) (Bundle, UserMapping, AccessMapping) {
	t.Helper()
	b, _ := userBundleFixture(t)
	options := map[string]string{
		"UserUsableGroups": `{"default":"","vip":"","blocked":""}`,
		"group_ratio_setting.group_special_usable_group": `{"default":{"-:blocked":"","-:default":"","+:pro":""}}`,
		"GroupGroupRatio": `{"default":{"vip":0.08,"pro":0}}`,
	}
	for key, value := range options {
		raw, err := json.Marshal(map[string]string{"key": key, "value": value})
		require.NoError(t, err)
		b.Tables["options"].rows = append(b.Tables["options"].rows, raw)
	}
	ips := "127.0.0.1,\n192.0.2.0/24"
	keys := []sourceKey{
		{ID: 1, UserID: 1, Key: "contract-key-one", Name: "finite", Status: 1, Group: "", CreatedTime: 1700000000, ExpiredTime: -1, UsedQuota: 125000, RemainQuota: 875000, AllowIPs: &ips},
		{ID: 2, UserID: 1, Key: "contract-key-two", Name: "restricted", Status: 1, Group: "vip", CreatedTime: 1700000000, ExpiredTime: -1, UnlimitedQuota: true, ModelLimitsEnabled: true, ModelLimits: "gpt-5,gemini-2.5-flash-thinking-*"},
		{ID: 3, UserID: 1, Key: "contract-key-three", Name: "revoked-group", Status: 1, Group: "blocked", CreatedTime: 1700000000, ExpiredTime: -1, UnlimitedQuota: true},
		{ID: 4, UserID: 1, Key: "contract-key-four", Name: "expired", Status: 1, Group: "default", CreatedTime: 1700000000, ExpiredTime: 1700000001, UnlimitedQuota: true},
		{ID: 5, UserID: 1, Key: "contract-key-five", Name: "exhausted", Status: 1, Group: "default", CreatedTime: 1700000000, ExpiredTime: -1, UsedQuota: 1000000, RemainQuota: 0},
		{ID: 6, UserID: 1, Key: "contract-key-six", Name: "disabled", Status: 2, Group: "default", CreatedTime: 1700000000, ExpiredTime: -1, UnlimitedQuota: true},
		{ID: 7, UserID: 2, Key: "contract-key-seven", Name: "disabled-owner", Status: 1, Group: "default", CreatedTime: 1700000000, ExpiredTime: -1, UnlimitedQuota: true},
		{ID: 8, UserID: 1, Key: "contract-key-eight", Name: "empty-model-scope", Status: 1, Group: "vip", CreatedTime: 1700000000, ExpiredTime: -1, UnlimitedQuota: true, ModelLimitsEnabled: true, ModelLimits: ""},
		{ID: 9, UserID: 3, Key: "contract-key-nine", Name: "deleted-owner", Status: 1, Group: "default", CreatedTime: 1700000000, ExpiredTime: -1, UnlimitedQuota: true},
		{ID: 10, UserID: 1, Key: "contract-key-ten", Name: "free-rate", Status: 1, Group: "pro", CreatedTime: 1700000000, ExpiredTime: -1, UnlimitedQuota: true},
	}
	for _, k := range keys {
		raw, err := json.Marshal(k)
		require.NoError(t, err)
		b.Tables["tokens"].rows = append(b.Tables["tokens"].rows, raw)
	}
	b.Inventory.RowCounts["tokens"] = int64(len(keys))
	b.Inventory.RowCounts["options"] = int64(len(options))
	users, err := UserMappingTemplate(b)
	require.NoError(t, err)
	users.USDPerCNY = "0.14"
	users.LegacyRights = "archive-for-separate-settlement"
	m, err := AccessMappingTemplate(b)
	require.NoError(t, err)
	m.USDPerCNY = users.USDPerCNY
	m.UserIDs = map[int64]int64{1: 901, 2: 902}
	m.GroupIDs = map[string]int64{"default": 101, "vip": 102, "blocked": 103, "pro": 104}
	return b, users, m
}

func TestAccessPlanPreservesGrantsOverridesClientCredentialAndQuota(t *testing.T) {
	b, _, m := accessBundleFixture(t)
	p, err := PlanAccess(b, m)
	require.NoError(t, err)
	require.True(t, p.Ready, "%+v", p.Findings)
	assert.Equal(t, []string{"default", "pro", "vip"}, p.Users[0].Groups, "the own group is re-added; removal does not resurrect blocked groups")
	assert.Equal(t, map[string]float64{"vip": 0.08, "pro": 0}, p.Users[0].Rates, "user-class overrides are absolute rates, including free rates")
	assert.Equal(t, "sk-contract-key-one", p.Keys[0].Native.Key)
	assert.Equal(t, "default", p.Keys[0].Group)
	assert.Equal(t, "0.28000000", p.Keys[0].Quota, "native limit is used + remaining, not just remaining")
	assert.Equal(t, "0.03500000", p.Keys[0].QuotaUsed)
	assert.Equal(t, []string{"127.0.0.1", "192.0.2.0/24"}, p.Keys[0].Native.IPWhitelist)
	assert.True(t, p.Keys[3].Native.IsExpired())
	assert.Equal(t, service.StatusAPIKeyQuotaExhausted, p.Keys[4].Native.Status)
	assert.True(t, p.Keys[4].Native.IsQuotaExhausted())
	assert.Equal(t, "archive", p.Keys[8].Action)
	raw, err := json.Marshal(p)
	require.NoError(t, err)
	assert.NotContains(t, string(raw), "contract-key-one", "plans never serialize credentials")
	assert.NotContains(t, string(raw), p.Users[0].Source.Password)
}

func TestNativeScopesResolveSourceNormalizationWithoutExpandingKnownModels(t *testing.T) {
	b, _, m := accessBundleFixture(t)
	p, err := PlanAccess(b, m)
	require.NoError(t, err)
	base := &service.Group{Status: service.StatusActive, ModelAllowlist: service.GroupModelAllowlist{Enabled: true, Models: []string{"gpt-5", "gpt-5-pro", "gemini-2.5-flash-thinking-1024", "gemini-2.5-pro"}}}
	scope, err := accessScope(base, p.Keys[1])
	require.NoError(t, err)
	assert.ElementsMatch(t, []string{"gpt-5", "gemini-2.5-flash-thinking-1024"}, scope.ModelAllowlist.Models)
	assert.True(t, scope.IsExclusive, "a key's restricted derivative must not inherit a public base")
	scope.ID = 55
	newUser := service.User{}
	assert.False(t, newUser.CanBindGroup(scope.ID, scope.IsExclusive), "fresh users cannot bind another key's restricted scope")
	assert.True(t, scope.ModelAllowlist.Allows("gpt-5"))
	assert.False(t, scope.ModelAllowlist.Allows("gpt-5-pro"))
	empty, err := accessScope(base, p.Keys[7])
	require.NoError(t, err)
	assert.Equal(t, service.StatusDisabled, empty.Status)
	assert.False(t, empty.ModelAllowlist.Enabled, "disabled empty scope is valid native configuration")
	assert.Equal(t, "gpt-4-gizmo-*", sourceAdmissionModel("gpt-4-gizmo-private"))
	assert.Equal(t, "gpt-4o-gizmo-*", sourceAdmissionModel("gpt-4o-gizmo-private"))
	base.ModelAllowlist.Models = []string{"gpt-*"}
	p.Keys[1].Models = []string{"gpt-*"}
	_, err = accessScope(base, p.Keys[1])
	require.ErrorContains(t, err, "wildcard permission expansion")
}

func TestAccessRefusesAmbiguousPolicyUnmappedRightsAndUnlimitedConversion(t *testing.T) {
	for _, tc := range []struct {
		name      string
		change    func(*Bundle, *AccessMapping)
		wantError bool
	}{
		{"missing-user", func(b *Bundle, m *AccessMapping) { delete(m.UserIDs, 1) }, false},
		{"unmapped-group", func(b *Bundle, m *AccessMapping) { delete(m.GroupIDs, "pro") }, false},
		{"zero-finite", func(b *Bundle, m *AccessMapping) {
			var k sourceKey
			require.NoError(t, json.Unmarshal(b.Tables["tokens"].rows[0], &k))
			k.UsedQuota = 0
			k.RemainQuota = 0
			raw, err := json.Marshal(k)
			require.NoError(t, err)
			b.Tables["tokens"].rows[0] = raw
		}, false},
		{"unknown-disposition", func(b *Bundle, m *AccessMapping) { m.ArchiveKeys[999] = "not present" }, true},
		{"missing-fx", func(b *Bundle, m *AccessMapping) { m.USDPerCNY = "" }, false},
		{"ambiguous-prefix", func(b *Bundle, m *AccessMapping) { m.ClientKeyFormat = "both" }, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			b, _, m := accessBundleFixture(t)
			tc.change(&b, &m)
			var err error
			m.BundleSHA256, err = b.Fingerprint()
			require.NoError(t, err)
			p, err := PlanAccess(b, m)
			if tc.wantError {
				require.Error(t, err)
			} else {
				require.NoError(t, err)
				assert.False(t, p.Ready)
				assert.NotEmpty(t, p.Findings)
			}
		})
	}
}

func TestAccessPlansAreDeterministic(t *testing.T) {
	b, _, m := accessBundleFixture(t)
	a, err := PlanAccess(b, m)
	require.NoError(t, err)
	x, err := json.Marshal(a)
	require.NoError(t, err)
	c, err := PlanAccess(b, m)
	require.NoError(t, err)
	y, err := json.Marshal(c)
	require.NoError(t, err)
	assert.Equal(t, strings.TrimSpace(string(x)), strings.TrimSpace(string(y)))

	// Source UI prepends sk- even if manually stored data already contains it.
	var key sourceKey
	require.NoError(t, json.Unmarshal(b.Tables["tokens"].rows[0], &key))
	key.Key = "sk-manually-stored"
	raw, err := json.Marshal(key)
	require.NoError(t, err)
	b.Tables["tokens"].rows[0] = raw
	m.BundleSHA256, err = b.Fingerprint()
	require.NoError(t, err)
	p, err := PlanAccess(b, m)
	require.NoError(t, err)
	assert.Equal(t, "sk-sk-manually-stored", p.Keys[0].Native.Key, "preserve presented credential rather than normalize it")
}
