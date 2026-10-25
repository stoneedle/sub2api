package main

import (
	"context"
	"time"

	"github.com/Wei-Shaw/sub2api/internal/config"
	"github.com/Wei-Shaw/sub2api/internal/migration/newapi"
)

func runPagesAction(action string, b newapi.Bundle, mappingFile string) (any, error) {
	var mapping newapi.PagesMapping
	if err := readDataJSON(mappingFile, &mapping); err != nil {
		return nil, err
	}
	if action == "plan-pages" {
		return newapi.PlanPages(b, mapping)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Minute)
	defer cancel()
	db, err := openDevelopmentTarget(ctx)
	if err != nil {
		return nil, err
	}
	defer db.Close()
	cfg, err := config.Load()
	if err != nil {
		return nil, err
	}
	if action == "verify-pages" {
		return newapi.VerifyPages(ctx, db, cfg.Pricing.DataDir, b, mapping)
	}
	return newapi.ImportPages(ctx, db, cfg.Pricing.DataDir, b, mapping, action == "import-pages")
}
