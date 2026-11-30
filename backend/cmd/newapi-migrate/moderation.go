package main

import (
	"context"
	"errors"
	"github.com/Wei-Shaw/sub2api/internal/migration/newapi"
	"time"
)

func runModerationAction(action string, b newapi.Bundle, mappingPath string, options migrationTargetOptions) (any, error) {
	var m newapi.ModerationMapping
	if action == "moderation-map" {
		if mappingPath != "" {
			return nil, errors.New("mapping generation does not read -mapping-file")
		}
	} else {
		if mappingPath == "" {
			return nil, errors.New("this data action requires -mapping-file")
		}
		if err := readDataJSON(mappingPath, &m); err != nil {
			return nil, err
		}
		if action == "plan-moderation" {
			return newapi.PlanModeration(b, m)
		}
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
	switch action {
	case "moderation-map":
		return target.report(newapi.PrepareModerationMapping(ctx, target.db, b))
	case "verify-moderation":
		return target.report(newapi.VerifyModeration(ctx, target.db, b, m))
	default:
		return target.report(newapi.ImportModeration(ctx, target.db, b, m, action == "import-moderation"))
	}
}
