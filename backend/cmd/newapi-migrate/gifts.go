package main

import (
	"context"
	"github.com/Wei-Shaw/sub2api/internal/migration/newapi"
	"time"
)

func runGiftsAction(action string, b newapi.Bundle, mappingPath string, options migrationTargetOptions) (any, error) {
	var mapping newapi.GiftMapping
	if err := readDataJSON(mappingPath, &mapping); err != nil {
		return nil, err
	}
	if action == "plan-gifts" {
		return newapi.PlanGifts(b, mapping)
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
	if action == "verify-gifts" {
		return target.report(newapi.VerifyGifts(ctx, target.db, b, mapping))
	}
	return target.report(newapi.ImportGifts(ctx, target.db, b, mapping, action == "import-gifts"))
}
