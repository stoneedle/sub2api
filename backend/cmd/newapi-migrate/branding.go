package main

import (
	"context"
	"errors"
	"time"

	"github.com/Wei-Shaw/sub2api/internal/migration/newapi"
)

func runBrandingAction(action string, b newapi.Bundle, mappingPath string, options migrationTargetOptions) (any, error) {
	var mapping newapi.BrandingMapping
	if action == "branding-map" {
		if mappingPath != "" {
			return nil, errors.New("mapping generation does not read -mapping-file")
		}
	} else {
		if mappingPath == "" {
			return nil, errors.New("this data action requires -mapping-file")
		}
		if err := readDataJSON(mappingPath, &mapping); err != nil {
			return nil, err
		}
		if action == "plan-branding" {
			return newapi.PlanBranding(b, mapping)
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
	case "branding-map":
		return target.report(newapi.PrepareBrandingMapping(ctx, target.db, b))
	case "verify-branding":
		return target.report(newapi.VerifyBranding(ctx, target.db, b, mapping))
	default:
		return target.report(newapi.ImportBranding(ctx, target.db, b, mapping, action == "import-branding"))
	}
}
