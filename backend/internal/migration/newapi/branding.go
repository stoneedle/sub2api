package newapi

import (
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"errors"
	"net/url"
	"strings"
	"unicode/utf8"

	"github.com/Wei-Shaw/sub2api/internal/service"
)

// BrandingMapping names both the source snapshot and the native settings being
// replaced. It grants no authority over authentication, menus or payment settings.
type BrandingMapping struct {
	BundleSHA256                  string `json:"bundle_sha256"`
	ExpectedCurrentBrandingSHA256 string `json:"expected_current_branding_sha256"`
}

type BrandingPlan struct {
	BundleSHA256 string    `json:"bundle_sha256"`
	SiteName     string    `json:"native_site_name"`
	LogoKind     string    `json:"logo_disposition"`
	LogoSHA256   string    `json:"native_logo_value_sha256"`
	AssetSHA256  string    `json:"source_logo_asset_sha256,omitempty"`
	Findings     []Finding `json:"requires_resolution"`
	Ready        bool      `json:"ready_for_native_branding_import"`
	// Native public settings publish the image. Plans/receipts need only its hash.
	Logo string `json:"-"`
}

type sourceBrandingOption struct {
	Key          string `json:"key"`
	Value        string `json:"value"`
	LogoData     string `json:"logo_data"`
	LogoMimeType string `json:"logo_mime_type"`
}

func PlanBranding(b Bundle, m BrandingMapping) (*BrandingPlan, error) {
	if err := b.Validate(); err != nil {
		return nil, err
	}
	hash, err := b.Fingerprint()
	if err != nil {
		return nil, err
	}
	if hash != m.BundleSHA256 {
		return nil, errors.New("branding mapping must name the exact source bundle fingerprint")
	}
	p := &BrandingPlan{BundleSHA256: hash, SiteName: "New API", LogoKind: "source-builtin-logo-replaced-by-native-default", Findings: []Finding{}}
	baseline, err := hex.DecodeString(m.ExpectedCurrentBrandingSHA256)
	if err != nil || len(baseline) != sha256.Size {
		p.Findings = append(p.Findings, Finding{Code: "NATIVE_BRANDING_BASELINE_REQUIRED", Detail: "prepare a mapping against the actual native brand settings before replacing them"})
	}
	rows, err := decodeRows[sourceBrandingOption](b, "options")
	if err != nil {
		return nil, err
	}
	seen := map[string]bool{}
	for _, row := range rows {
		if row.Key != "SystemName" && row.Key != "Logo" {
			continue
		}
		if seen[row.Key] {
			return nil, errors.New("duplicate source branding option; refusing ambiguous effective configuration")
		}
		seen[row.Key] = true
		if row.Key == "SystemName" {
			// The source browser uses New API when its stored name is empty.
			if row.Value != "" {
				p.SiteName = row.Value
			}
			continue
		}
		if row.LogoData != "" && row.LogoData != `\x` {
			// PostgreSQL to_json(bytea) emits hex, not Go's []byte base64 JSON.
			asset, err := hex.DecodeString(strings.TrimPrefix(row.LogoData, `\x`))
			if !strings.HasPrefix(row.LogoData, `\x`) || err != nil || len(asset) == 0 || len(asset) > 100*1024 {
				p.Findings = append(p.Findings, Finding{Code: "SOURCE_LOGO_ASSET_INVALID", Detail: "source uploaded logo must retain its valid PostgreSQL bytea bytes within the source 100 KiB contract"})
				continue
			}
			switch row.LogoMimeType {
			case "image/png", "image/jpeg", "image/gif", "image/webp", "image/svg+xml":
				// The source upload owner already validates these images. Preserve
				// bytes, do not re-encode them or depend on the old logo endpoint.
				p.Logo = "data:" + row.LogoMimeType + ";base64," + base64.StdEncoding.EncodeToString(asset)
				p.AssetSHA256 = brandingDigest(asset)
				p.LogoKind = "uploaded-source-bytes-in-native-site-logo"
			default:
				p.Findings = append(p.Findings, Finding{Code: "SOURCE_LOGO_MIME_REQUIRED", Detail: "source logo MIME type is not supported by the source upload contract"})
			}
		} else if row.Value != "" {
			u, err := url.Parse(row.Value)
			if err != nil || u.Hostname() == "" || (u.Scheme != "http" && u.Scheme != "https") || u.User != nil || strings.ContainsAny(row.Value, "\r\n") {
				p.Findings = append(p.Findings, Finding{Code: "RELATIVE_SOURCE_LOGO_REQUIRES_ASSET", Detail: "a legacy relative logo URL is not a native asset; preserve/upload its bytes through the native brand owner before cutover"})
			} else {
				p.Logo, p.LogoKind = row.Value, "absolute-source-image-url"
			}
		}
	}
	if !utf8.ValidString(p.SiteName) || strings.TrimSpace(p.SiteName) == "" {
		p.Findings = append(p.Findings, Finding{Code: "SOURCE_SITE_NAME_INVALID", Detail: "native public site name must preserve a nonblank UTF-8 source title"})
	}
	p.LogoSHA256 = brandingDigest([]byte(p.Logo))
	p.Ready = len(p.Findings) == 0
	return p, nil
}

func brandingValues(p *BrandingPlan) map[string]string {
	return map[string]string{service.SettingKeySiteName: p.SiteName, service.SettingKeySiteLogo: p.Logo}
}

func brandingDigest(data []byte) string {
	sum := sha256.Sum256(data)
	return hex.EncodeToString(sum[:])
}

func brandingSettingsSHA256(values map[string]string) string {
	// Presence is significant: an absent native setting is not an empty row.
	raw, _ := json.Marshal(values)
	return brandingDigest(raw)
}
