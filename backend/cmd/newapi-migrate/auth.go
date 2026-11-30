package main

import (
	"context"
	"errors"
	"time"

	"github.com/Wei-Shaw/sub2api/internal/migration/newapi"
)

func runAuthAction(action string, b newapi.Bundle, mappingPath string, options migrationTargetOptions) (any, error) {
	var m newapi.AuthMapping
	if action == "auth-map" {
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
		if action == "plan-auth" {
			return newapi.PlanAuth(b, m)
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
	case "auth-map":
		return target.report(newapi.PrepareAuthMapping(ctx, target.db, b, target.cfg))
	case "verify-auth":
		return target.report(newapi.VerifyAuth(ctx, target.db, b, m, target.cfg))
	default:
		return target.report(newapi.ImportAuth(ctx, target.db, b, m, target.cfg, action == "import-auth"))
	}
}
