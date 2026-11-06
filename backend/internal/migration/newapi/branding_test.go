package newapi

import (
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

const brandingFixtureSVG = `<svg xmlns="http://www.w3.org/2000/svg" width="2" height="2"><rect width="2" height="2" fill="red"/></svg>`

func brandingBundleFixture(t *testing.T) (Bundle, BrandingMapping) {
	t.Helper()
	b, _ := userBundleFixture(t)
	obligationRows(t, &b, "options",
		map[string]any{"key": "SystemName", "value": "迁移品牌 / Brand"},
		map[string]any{"key": "Logo", "value": "/old-api-logo", "logo_data": `\x` + hex.EncodeToString([]byte(brandingFixtureSVG)), "logo_mime_type": "image/svg+xml"},
		map[string]any{"key": "SMTPToken", "value": "not-part-of-branding"},
	)
	hash, err := b.Fingerprint()
	require.NoError(t, err)
	return b, BrandingMapping{BundleSHA256: hash, ExpectedCurrentBrandingSHA256: strings.Repeat("a", 64)}
}

func TestBrandingPlanPreservesUploadedBytesRatherThanLegacyEndpoint(t *testing.T) {
	b, m := brandingBundleFixture(t)
	p, err := PlanBranding(b, m)
	require.NoError(t, err)
	require.True(t, p.Ready)
	assert.Equal(t, "迁移品牌 / Brand", p.SiteName)
	assert.Equal(t, "uploaded-source-bytes-in-native-site-logo", p.LogoKind)
	assert.Equal(t, brandingDigest([]byte(brandingFixtureSVG)), p.AssetSHA256)
	assert.Equal(t, "data:image/svg+xml;base64,"+base64.StdEncoding.EncodeToString([]byte(brandingFixtureSVG)), p.Logo)
	assert.NotContains(t, p.Logo, "/old-api-logo")
	raw, err := json.Marshal(p)
	require.NoError(t, err)
	assert.NotContains(t, string(raw), "data:image")
	assert.NotContains(t, string(raw), "not-part-of-branding")
	m.ExpectedCurrentBrandingSHA256 = ""
	p, err = PlanBranding(b, m)
	require.NoError(t, err)
	assert.False(t, p.Ready)
	assert.Equal(t, "NATIVE_BRANDING_BASELINE_REQUIRED", p.Findings[0].Code)
	m.BundleSHA256 = "wrong-snapshot"
	_, err = PlanBranding(b, m)
	require.ErrorContains(t, err, "exact source bundle")
}

func TestBrandingPlanDistinguishesDefaultsExternalURLsAndUnpreservedAssets(t *testing.T) {
	for _, tc := range []struct {
		name, value, data, mime, kind string
		ready                         bool
	}{
		{name: "source builtin intentionally adopts native default", ready: true, kind: "source-builtin-logo-replaced-by-native-default"},
		{name: "external absolute URL", value: "https://images.example.test/brand.png?v=2", ready: true, kind: "absolute-source-image-url"},
		{name: "relative source URL is not a native asset", value: "/uploads/logo.png"},
		{name: "protocol-relative URL", value: "//example.test/logo.png"},
		{name: "credential URL", value: "https://secret:secret@example.test/logo.png"},
		{name: "corrupt bytea", data: `\xgarbled`, mime: "image/png"},
		{name: "wrong encoding", data: "aGVsbG8=", mime: "image/png"},
		{name: "unsupported MIME", data: `\x0102`, mime: "text/html"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			b, m := brandingBundleFixture(t)
			obligationRows(t, &b, "options", map[string]any{"key": "Logo", "value": tc.value, "logo_data": tc.data, "logo_mime_type": tc.mime})
			var err error
			m.BundleSHA256, err = b.Fingerprint()
			require.NoError(t, err)
			p, err := PlanBranding(b, m)
			require.NoError(t, err)
			assert.Equal(t, tc.ready, p.Ready)
			assert.Equal(t, "New API", p.SiteName)
			if tc.ready {
				assert.Equal(t, tc.kind, p.LogoKind)
			} else {
				assert.NotEmpty(t, p.Findings)
			}
		})
	}
}

func TestBrandingPlanRefusesDuplicateEffectiveSourceOptions(t *testing.T) {
	b, m := brandingBundleFixture(t)
	obligationRows(t, &b, "options", map[string]any{"key": "SystemName", "value": "first"}, map[string]any{"key": "SystemName", "value": "second"})
	var err error
	m.BundleSHA256, err = b.Fingerprint()
	require.NoError(t, err)
	_, err = PlanBranding(b, m)
	require.ErrorContains(t, err, "duplicate source branding")
}
