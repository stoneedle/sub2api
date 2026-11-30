package main

import (
	"context"
	"errors"
	"time"

	"github.com/Wei-Shaw/sub2api/internal/migration/newapi"
)

func runRoutingDefaultsAction(action string, b newapi.Bundle, mappingPath string, options migrationTargetOptions) (any, error) {
	if mappingPath == "" {
		return nil, errors.New("routing default configuration requires the reviewed -mapping-file used for routing")
	}
	var m newapi.RoutingMapping
	if err := readDataJSON(mappingPath, &m); err != nil {
		return nil, err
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
	if action == "prepare-routing-defaults" {
		return target.report(newapi.PrepareRoutingDefaults(ctx, target.db, b, m))
	}
	return target.report(newapi.ConfigureRoutingDefaults(ctx, target.db, b, m, action == "configure-routing-defaults"))
}
