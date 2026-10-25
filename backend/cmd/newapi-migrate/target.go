package main

import (
	"context"
	"database/sql"
	"errors"
	"time"

	"github.com/Wei-Shaw/sub2api/internal/config"
	"github.com/Wei-Shaw/sub2api/internal/repository"
)

func openDevelopmentTarget(ctx context.Context) (*sql.DB, error) {
	// Native config remains the sole target connection source. No alternate
	// schema rewriting, source DSN reuse or automatic database creation.
	cfg, err := config.Load()
	if err != nil {
		return nil, errors.New("cannot load native target config; validate backend/config.yaml (credentials suppressed)")
	}
	if cfg.Database.DBName != "sub2api_dev" || (cfg.Database.Host != "127.0.0.1" && cfg.Database.Host != "localhost" && cfg.Database.Host != "::1") || cfg.Server.Mode != "debug" {
		return nil, errors.New("target writes require native debug config pointing to local database sub2api_dev")
	}
	db, err := sql.Open("postgres", cfg.Database.DSNWithTimezone(cfg.Timezone))
	if err != nil {
		return nil, errors.New("cannot open target PostgreSQL connection (credentials suppressed)")
	}
	var name string
	var sourceTables bool
	// Both products have a channels table. Source-only tokens/abilities identify
	// the wrong schema without rejecting a previously initialized native target.
	if err := db.QueryRowContext(ctx, `SELECT current_database(), EXISTS (SELECT 1 FROM pg_tables WHERE schemaname='public' AND tablename IN ('tokens', 'abilities'))`).Scan(&name, &sourceTables); err != nil {
		db.Close()
		return nil, errors.New("cannot verify target database identity (credentials suppressed)")
	}
	if name != "sub2api_dev" || sourceTables {
		db.Close()
		return nil, errors.New("refusing to write to a source New API database or an unexpected target")
	}
	return db, nil
}

func initializeDevelopmentTarget() (map[string]any, error) {
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Minute)
	defer cancel()
	db, err := openDevelopmentTarget(ctx)
	if err != nil {
		return nil, err
	}
	defer db.Close()
	if err := repository.ApplyMigrations(ctx, db); err != nil {
		return nil, err
	}
	var applied, tables int64
	if err := db.QueryRowContext(ctx, `SELECT (SELECT count(*) FROM schema_migrations), (SELECT count(*) FROM pg_tables WHERE schemaname='public')`).Scan(&applied, &tables); err != nil {
		return nil, err
	}
	return map[string]any{"database": "sub2api_dev", "native_migrations_applied": applied, "tables": tables, "application_data_imported": false}, nil
}
