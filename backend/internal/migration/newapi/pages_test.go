package newapi

import (
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func pagesBundleFixture(t *testing.T) (Bundle, PagesMapping) {
	t.Helper()
	b, _ := userBundleFixture(t)
	docs := []any{}
	translations := []any{}
	for i, slug := range []string{"overview", "quick-start", "api-connection", "models-groups", "billing", "troubleshooting"} {
		docs = append(docs, map[string]any{"id": i + 1, "slug": slug, "parent_id": nil})
		for _, locale := range []string{"zh", "en"} {
			translations = append(translations, map[string]any{"document_id": i + 1, "locale": locale, "title": "source title", "markdown": "source instructions preserved in private bundle", "html": ""})
		}
	}
	obligationRows(t, &b, "documents", docs...)
	obligationRows(t, &b, "document_translations", translations...)
	m, err := PagesMappingTemplate(b)
	require.NoError(t, err)
	m.APIBaseURL = "http://127.0.0.1:8080"
	return b, m
}

func TestPagesPlanCoversEverySourceTranslationAndUsesNativeRoutes(t *testing.T) {
	b, m := pagesBundleFixture(t)
	p, err := PlanPages(b, m)
	require.NoError(t, err)
	require.True(t, p.Ready)
	require.Len(t, p.Dispositions, 12)
	require.Len(t, p.Pages, 2)
	for _, page := range p.Pages {
		assert.Equal(t, "user", page.Menu.Visibility)
		assert.Contains(t, page.Markdown, "http://127.0.0.1:8080/v1/models")
		assert.Contains(t, page.Markdown, "/model-plaza")
		assert.Contains(t, page.Markdown, "/usage")
		assert.NotContains(t, page.Markdown, "{{")
		assert.NotContains(t, page.Markdown, "\r", "published page bytes stay canonical across Git checkout platforms")
		assert.NotContains(t, page.Markdown, "](/wallet)")
		assert.NotContains(t, page.Markdown, "](/online-creation)")
		for _, source := range p.Dispositions {
			if source.TargetMenuID == page.Menu.ID {
				assert.Contains(t, page.Markdown, "## "+source.TargetSection)
			}
		}
	}
	for _, bad := range []string{"", "http://user:secret@example.test", "https://example.test/v1", "https://example.test?key=secret"} {
		m.APIBaseURL = bad
		p, err = PlanPages(b, m)
		require.NoError(t, err)
		assert.False(t, p.Ready)
		assert.Equal(t, "API_ROOT_REQUIRED", p.Findings[0].Code)
	}
}

func TestPagesPlanRefusesUnreviewedSourceDocumentsInsteadOfDroppingThem(t *testing.T) {
	b, m := pagesBundleFixture(t)
	b.Tables["documents"].rows = append(b.Tables["documents"].rows, []byte(`{"id":7,"slug":"additional-contract"}`))
	b.Inventory.RowCounts["documents"]++
	m.BundleSHA256, _ = b.Fingerprint()
	p, err := PlanPages(b, m)
	require.NoError(t, err)
	assert.False(t, p.Ready)
	require.NotEmpty(t, p.Findings)
	assert.Equal(t, "DOCUMENT_DISPOSITION_REQUIRED", p.Findings[0].Code)
	m.BundleSHA256 = "wrong"
	_, err = PlanPages(b, m)
	require.ErrorContains(t, err, "exact original source bundle")
}
