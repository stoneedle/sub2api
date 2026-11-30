package main

import (
	"context"
	"time"

	"github.com/Wei-Shaw/sub2api/internal/migration/newapi"
)

func runAnnouncementsAction(action string, b newapi.Bundle, mappingPath string, options migrationTargetOptions) (any, error) {
	var mapping newapi.AnnouncementMapping
	if err := readDataJSON(mappingPath, &mapping); err != nil {
		return nil, err
	}
	if action == "plan-announcements" {
		return newapi.PlanAnnouncements(b, mapping)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Minute)
	defer cancel()
	access, err := dataActionAccess(action)
	if err != nil {
		return nil, err
	}
	target, err := openMigrationTarget(ctx, options, access)
	if err != nil {
		return nil, err
	}
	defer func() { _ = target.db.Close() }()
	if action == "verify-announcements" {
		return target.report(newapi.VerifyAnnouncements(ctx, target.db, b, mapping))
	}
	return target.report(newapi.ImportAnnouncements(ctx, target.db, b, mapping, action == "import-announcements"))
}
