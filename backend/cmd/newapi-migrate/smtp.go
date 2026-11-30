package main

import (
	"context"
	"errors"
	"time"

	"github.com/Wei-Shaw/sub2api/internal/migration/newapi"
)

func runSMTPAction(action string, b newapi.Bundle, mappingPath string, options migrationTargetOptions) (any, error) {
	var mapping newapi.SMTPMapping
	if action == "smtp-map" {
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
		if action == "plan-smtp" {
			return newapi.PlanSMTP(b, mapping)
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
	case "smtp-map":
		return target.report(newapi.PrepareSMTPMapping(ctx, target.db, b))
	case "verify-smtp":
		return target.report(newapi.VerifySMTP(ctx, target.db, b, mapping))
	default:
		return target.report(newapi.ImportSMTP(ctx, target.db, b, mapping, action == "import-smtp"))
	}
}
