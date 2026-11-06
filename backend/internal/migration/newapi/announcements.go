package newapi

import (
	"encoding/json"
	"errors"
	"fmt"
	"sort"
	"strconv"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/Wei-Shaw/sub2api/internal/service"
)

type AnnouncementMapping struct {
	BundleSHA256   string `json:"bundle_sha256"`
	AudiencePolicy string `json:"audience_policy"`
}

type PlannedAnnouncement struct {
	SourceIndex int                             `json:"source_array_index"`
	PublishedAt time.Time                       `json:"published_at"`
	Native      service.CreateAnnouncementInput `json:"native"`
}

type AnnouncementPlan struct {
	BundleSHA256  string                `json:"bundle_sha256"`
	SourceEnabled bool                  `json:"source_enabled"`
	Announcements []PlannedAnnouncement `json:"announcements"`
	Findings      []Finding             `json:"requires_resolution"`
	Ready         bool                  `json:"ready_for_native_announcement_import"`
}

func AnnouncementMappingTemplate(b Bundle) (AnnouncementMapping, error) {
	if err := b.Validate(); err != nil {
		return AnnouncementMapping{}, err
	}
	hash, err := b.Fingerprint()
	return AnnouncementMapping{BundleSHA256: hash}, err
}

func PlanAnnouncements(b Bundle, m AnnouncementMapping) (*AnnouncementPlan, error) {
	if err := b.Validate(); err != nil {
		return nil, err
	}
	hash, err := b.Fingerprint()
	if err != nil {
		return nil, err
	}
	if hash != m.BundleSHA256 {
		return nil, errors.New("announcement mapping must name the exact source bundle fingerprint")
	}
	p := &AnnouncementPlan{BundleSHA256: hash, SourceEnabled: true, Announcements: []PlannedAnnouncement{}, Findings: []Finding{}}
	if m.AudiencePolicy != "native-public-announcements" {
		p.Findings = append(p.Findings, Finding{Code: "NATIVE_PUBLIC_ANNOUNCEMENT_POLICY_REQUIRED", Detail: "review public reading through the native Announcement owner; empty existing targeting must never become public"})
	}
	rows, err := decodeRows[struct{ Key, Value string }](b, "options")
	if err != nil {
		return nil, err
	}
	seen := map[string]bool{}
	raw := "[]"
	for _, row := range rows {
		if row.Key != "console_setting.announcements" && row.Key != "console_setting.announcements_enabled" {
			continue
		}
		if seen[row.Key] {
			return nil, errors.New("duplicate source announcement option; refusing ambiguous effective configuration")
		}
		seen[row.Key] = true
		if row.Key == "console_setting.announcements" {
			raw = row.Value
		} else {
			// Console settings use the registry's ParseBool, not option-map equality.
			p.SourceEnabled, err = strconv.ParseBool(row.Value)
			if err != nil {
				return nil, errors.New("invalid source announcement enablement")
			}
		}
	}
	// The source empty string is an empty list, not malformed persisted content.
	if strings.TrimSpace(raw) == "" {
		raw = "[]"
	}
	var notices []struct {
		Content     string `json:"content"`
		Extra       string `json:"extra"`
		Type        string `json:"type"`
		PublishDate string `json:"publishDate"`
	}
	if err := json.Unmarshal([]byte(raw), &notices); err != nil {
		return nil, errors.New("invalid source announcements; content suppressed")
	}
	if len(notices) > 100 {
		return nil, errors.New("source announcements exceed the source contract")
	}
	for i, row := range notices {
		published, err := time.Parse(time.RFC3339Nano, row.PublishDate)
		valid := err == nil && !published.IsZero() && published.Year() >= 1 && published.Year() <= 9999 && published.Nanosecond()%1000 == 0 && strings.TrimSpace(row.Content) != "" && utf8.ValidString(row.Content) && utf8.ValidString(row.Extra) && utf8.RuneCountInString(row.Content) <= 500 && utf8.RuneCountInString(row.Extra) <= 100
		switch row.Type {
		case "", "default", "ongoing", "success", "warning", "error":
		default:
			valid = false
		}
		if !valid {
			p.Findings = append(p.Findings, Finding{Code: "SOURCE_ANNOUNCEMENT_MAPPING_REQUIRED", Detail: fmt.Sprintf("source array index %d has invalid content/display type or a publication time not exactly representable by the native owner", i)})
			continue
		}
		content := strings.TrimSpace(row.Content)
		if strings.TrimSpace(row.Extra) != "" {
			content += "\n\n" + strings.TrimSpace(row.Extra)
		}
		title := strings.TrimSpace(strings.SplitN(row.Content, "\n", 2)[0])
		if title == "" {
			title = content
		}
		if row.Type != "" && row.Type != "default" {
			title = "[" + row.Type + "] " + title
		}
		// Native titles are byte bounded; the complete content stays in the body.
		for len(title) > 200 {
			_, n := utf8.DecodeLastRuneInString(title)
			title = title[:len(title)-n]
		}
		status := service.AnnouncementStatusArchived
		if p.SourceEnabled {
			status = service.AnnouncementStatusActive
		}
		p.Announcements = append(p.Announcements, PlannedAnnouncement{SourceIndex: i, PublishedAt: published, Native: service.CreateAnnouncementInput{
			Title: title, Content: content, Status: status, NotifyMode: service.AnnouncementNotifyModeSilent,
			Targeting: service.AnnouncementTargeting{Public: true}, CreatedAt: published,
			// publishDate is display metadata, never StartsAt. No invented actor.
		}})
	}
	// Native public order is publication DESC, ID DESC. Reverse stable source
	// order when creating tied timestamps to preserve the source's stable sort.
	sort.Slice(p.Announcements, func(i, j int) bool {
		a, b := p.Announcements[i], p.Announcements[j]
		if a.PublishedAt.Equal(b.PublishedAt) {
			return a.SourceIndex > b.SourceIndex
		}
		return a.PublishedAt.Before(b.PublishedAt)
	})
	p.Ready = len(p.Findings) == 0
	return p, nil
}
