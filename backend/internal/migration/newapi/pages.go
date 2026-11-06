package newapi

import (
	"crypto/sha256"
	"embed"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"net/url"
	"sort"
	"strings"

	"github.com/Wei-Shaw/sub2api/internal/handler/dto"
)

//go:embed pages/*.md
var nativeGuides embed.FS

// PagesMapping approves a rewritten native guide, not a lossless dump of old
// UI instructions. The original source text remains in its private bundle.
type PagesMapping struct {
	BundleSHA256 string `json:"bundle_sha256"`
	APIBaseURL   string `json:"api_base_url"`
}

type NativePage struct {
	Menu     dto.CustomMenuItem `json:"native_menu"`
	Markdown string             `json:"markdown"`
	SHA256   string             `json:"sha256"`
}

type PageDisposition struct {
	DocumentID    int64  `json:"source_document_id"`
	Slug          string `json:"source_slug"`
	Locale        string `json:"locale"`
	SourceSHA256  string `json:"source_translation_sha256"`
	TargetMenuID  string `json:"native_menu_id"`
	TargetSection string `json:"native_section"`
}

type PagesPlan struct {
	BundleSHA256 string            `json:"bundle_sha256"`
	Pages        []NativePage      `json:"pages"`
	Dispositions []PageDisposition `json:"source_dispositions"`
	Changes      []string          `json:"native_behavior_changes"`
	Findings     []Finding         `json:"findings"`
	Ready        bool              `json:"ready_for_native_page_import"`
}

func PagesMappingTemplate(b Bundle) (PagesMapping, error) {
	if err := b.Validate(); err != nil {
		return PagesMapping{}, err
	}
	digest, err := b.Fingerprint()
	return PagesMapping{BundleSHA256: digest}, err
}

func PlanPages(b Bundle, m PagesMapping) (*PagesPlan, error) {
	if err := b.Validate(); err != nil {
		return nil, err
	}
	digest, err := b.Fingerprint()
	if err != nil {
		return nil, err
	}
	if m.BundleSHA256 != digest {
		return nil, errors.New("page mapping must name the exact original source bundle fingerprint")
	}
	p := &PagesPlan{BundleSHA256: digest, Pages: []NativePage{}, Dispositions: []PageDisposition{}, Changes: []string{
		"Two explicitly selectable Chinese/English native custom pages replace the six-page bilingual source tree; no locale engine or legacy URL aliases.",
		"Native JWT-protected page visibility is retained: guides require login, unlike the old public documentation.",
		"Old online-creation, task-plugin, auto-group and source wallet UI instructions are retired; native routes and controls are documented instead.",
		"The guides do not alter historical payment-currency metadata, establish a new referral contract or authorize old-order replay/historical-file access.",
	}}
	root, err := url.Parse(m.APIBaseURL)
	if err != nil || root.Hostname() == "" || (root.Scheme != "http" && root.Scheme != "https") || root.User != nil || root.RawQuery != "" || root.Fragment != "" || (root.Path != "" && root.Path != "/") {
		p.Findings = append(p.Findings, Finding{Code: "API_ROOT_REQUIRED", Detail: "explicit absolute HTTP(S) API root without credentials, path, query or fragment is required"})
	}
	docs, err := decodeRows[struct {
		ID       int64  `json:"id"`
		Slug     string `json:"slug"`
		ParentID *int64 `json:"parent_id"`
	}](b, "documents")
	if err != nil {
		return nil, err
	}
	translations, err := decodeRows[struct {
		DocumentID int64  `json:"document_id"`
		Locale     string `json:"locale"`
		Title      string `json:"title"`
		Markdown   string `json:"markdown"`
		HTML       string `json:"html"`
	}](b, "document_translations")
	if err != nil {
		return nil, err
	}
	sections := map[string][2]string{
		"overview": {"平台概览", "Overview"}, "quick-start": {"快速开始", "Quick start"}, "api-connection": {"应用接入", "Connect an application"}, "models-groups": {"模型与分组", "Models and groups"}, "billing": {"余额与计费", "Balance and billing"}, "troubleshooting": {"常见问题", "Troubleshooting"},
	}
	byID := map[int64]string{}
	slugs := map[string]bool{}
	for _, d := range docs {
		_, known := sections[d.Slug]
		if !known || d.ParentID != nil || d.ID <= 0 || byID[d.ID] != "" || slugs[d.Slug] {
			p.Findings = append(p.Findings, Finding{Code: "DOCUMENT_DISPOSITION_REQUIRED", Detail: fmt.Sprintf("source document %d is not a unique reviewed root section", d.ID)})
			continue
		}
		byID[d.ID] = d.Slug
		slugs[d.Slug] = true
	}
	for _, slug := range sortedKeys(sections) {
		if !slugs[slug] {
			p.Findings = append(p.Findings, Finding{Code: "SOURCE_DOCUMENT_MISSING", Detail: "reviewed source section is missing: " + slug})
		}
	}
	seen := map[string]bool{}
	for _, tr := range translations {
		slug, known := byID[tr.DocumentID]
		key := slug + ":" + tr.Locale
		if !known || (tr.Locale != "zh" && tr.Locale != "en") || seen[key] || strings.TrimSpace(tr.Markdown) == "" || strings.TrimSpace(tr.HTML) != "" {
			p.Findings = append(p.Findings, Finding{Code: "TRANSLATION_DISPOSITION_REQUIRED", Detail: fmt.Sprintf("document %d translation needs explicit review for locale, duplication, empty content or HTML", tr.DocumentID)})
			continue
		}
		seen[key] = true
		index := 0
		if tr.Locale == "en" {
			index = 1
		}
		original, err := json.Marshal(tr)
		if err != nil {
			return nil, err
		}
		sum := sha256.Sum256(original)
		p.Dispositions = append(p.Dispositions, PageDisposition{DocumentID: tr.DocumentID, Slug: slug, Locale: tr.Locale, SourceSHA256: hex.EncodeToString(sum[:]), TargetMenuID: "newapi-guide-" + tr.Locale, TargetSection: sections[slug][index]})
	}
	for _, slug := range sortedKeys(sections) {
		for _, locale := range []string{"zh", "en"} {
			if !seen[slug+":"+locale] {
				p.Findings = append(p.Findings, Finding{Code: "SOURCE_TRANSLATION_MISSING", Detail: "source translation missing: " + slug + ":" + locale})
			}
		}
	}
	if len(p.Findings) > 0 {
		return p, nil
	}
	for i, locale := range []string{"zh", "en"} {
		data, err := nativeGuides.ReadFile("pages/guide-" + locale + ".md")
		if err != nil {
			return nil, err
		}
		// Git checkout line endings must not change the reviewed tariff-like
		// content fingerprint or break repeat verification across platforms.
		canonical := strings.ReplaceAll(string(data), "\r\n", "\n")
		content := strings.ReplaceAll(canonical, "{{API_BASE_URL}}", strings.TrimRight(root.String(), "/"))
		if len(content) > 1<<20 || strings.Contains(content, "{{") {
			return nil, errors.New("native guide exceeds page limit or contains unresolved template tokens")
		}
		label := "使用指南"
		if locale == "en" {
			label = "User guide"
		}
		sum := sha256.Sum256([]byte(content))
		id := "newapi-guide-" + locale
		p.Pages = append(p.Pages, NativePage{Menu: dto.CustomMenuItem{ID: id, Label: label, PageSlug: id, Visibility: "user", SortOrder: 1000 + i}, Markdown: content, SHA256: hex.EncodeToString(sum[:])})
	}
	sort.Slice(p.Dispositions, func(i, j int) bool {
		a, c := p.Dispositions[i], p.Dispositions[j]
		if a.DocumentID != c.DocumentID {
			return a.DocumentID < c.DocumentID
		}
		return a.Locale < c.Locale
	})
	p.Ready = true
	return p, nil
}
