package main

import (
	"context"
	"errors"
	"time"

	"github.com/Wei-Shaw/sub2api/internal/migration/newapi"
)

func runOperationsAction(action string, b newapi.Bundle, mappingPath string, options migrationTargetOptions) (any, error) {
	var m newapi.OperationsMapping
	if action == "operations-map" {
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
		if action == "plan-operations" {
			return newapi.PlanOperations(b, m)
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
	case "operations-map":
		return target.report(newapi.PrepareOperationsMapping(ctx, target.db, b))
	case "verify-operations":
		return target.report(newapi.VerifyOperations(ctx, target.db, b, m, target.cfg))
	default:
		return target.report(newapi.ImportOperations(ctx, target.db, b, m, target.cfg, action == "import-operations"))
	}
}
