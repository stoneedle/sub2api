package newapi

import (
	"encoding/json"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

const announcementFixtureMarker = "migration-announcement-fixture-"

func announcementBundleFixture(t *testing.T, enabled bool) (Bundle, AnnouncementMapping) {
	t.Helper()
	b, _ := userBundleFixture(t)
	notices := []map[string]any{
		{"content": announcementFixtureMarker + "支持 / Support\n**Native Markdown**\nhttps://example.test/" + strings.Repeat("x", 220), "extra": "联系管理员 / Contact the administrator", "type": "ongoing", "publishDate": "2026-10-24T12:00:00+08:00"},
		{"content": announcementFixtureMarker + "规则 / Rules\n<script>window.announcementLeak=true</script>\n禁止滥用 / No abuse", "type": "warning", "publishDate": "2026-10-24T12:00:00+08:00"},
		{"content": announcementFixtureMarker + "充值说明 / Billing\nThis is fictional test content, not a payment request.", "type": "default", "publishDate": "2025-01-01T00:00:00Z"},
		{"content": announcementFixtureMarker + strings.Repeat("发布", 100) + "\nFuture display date remains visible, as on the source.", "type": "success", "publishDate": "2099-01-01T00:00:00Z"},
	}
	raw, err := json.Marshal(notices)
	require.NoError(t, err)
	flag := "false"
	if enabled {
		flag = "true"
	}
	obligationRows(t, &b, "options", map[string]any{"key": "console_setting.announcements", "value": string(raw)}, map[string]any{"key": "console_setting.announcements_enabled", "value": flag})
	m, err := AnnouncementMappingTemplate(b)
	require.NoError(t, err)
	m.AudiencePolicy = "native-public-announcements"
	return b, m
}

func TestAnnouncementPlanPreservesPublicationWithoutInventingSchedulesOrActors(t *testing.T) {
	b, m := announcementBundleFixture(t, true)
	p, err := PlanAnnouncements(b, m)
	require.NoError(t, err)
	require.True(t, p.Ready)
	require.Len(t, p.Announcements, 4)
	assert.Equal(t, []int{2, 1, 0, 3}, []int{p.Announcements[0].SourceIndex, p.Announcements[1].SourceIndex, p.Announcements[2].SourceIndex, p.Announcements[3].SourceIndex})
	for _, a := range p.Announcements {
		assert.Nil(t, a.Native.StartsAt)
		assert.Nil(t, a.Native.EndsAt)
		assert.Nil(t, a.Native.ActorID)
		assert.True(t, a.Native.Targeting.Public)
		assert.Equal(t, a.PublishedAt, a.Native.CreatedAt)
		assert.LessOrEqual(t, len(a.Native.Title), 200)
	}
	assert.Contains(t, p.Announcements[2].Native.Content, "联系管理员 / Contact the administrator")
	assert.Contains(t, p.Announcements[3].Native.Content, strings.Repeat("发布", 100))
	m.AudiencePolicy = ""
	p, err = PlanAnnouncements(b, m)
	require.NoError(t, err)
	assert.False(t, p.Ready)
}

func TestAnnouncementPlanKeepsDisabledSourceNoticesUnpublished(t *testing.T) {
	b, m := announcementBundleFixture(t, false)
	p, err := PlanAnnouncements(b, m)
	require.NoError(t, err)
	require.True(t, p.Ready)
	for _, a := range p.Announcements {
		assert.Equal(t, "archived", a.Native.Status)
	}
	m.BundleSHA256 = strings.Repeat("a", 64)
	_, err = PlanAnnouncements(b, m)
	require.ErrorContains(t, err, "exact source bundle")
}
