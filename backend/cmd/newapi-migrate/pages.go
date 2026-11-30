package main

import (
	"context"
	"time"

	"github.com/Wei-Shaw/sub2api/internal/migration/newapi"
)

func runPagesAction(action string, b newapi.Bundle, mappingFile string, options migrationTargetOptions) (any, error) {
	var mapping newapi.PagesMapping
	if err := readDataJSON(mappingFile, &mapping); err != nil {
		return nil, err
	}
	if action == "plan-pages" {
		return newapi.PlanPages(b, mapping)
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
	if action == "verify-pages" {
		return target.report(newapi.VerifyPages(ctx, target.db, target.cfg.Pricing.DataDir, b, mapping))
	}
	return target.report(newapi.ImportPages(ctx, target.db, target.cfg.Pricing.DataDir, b, mapping, action == "import-pages"))
}
