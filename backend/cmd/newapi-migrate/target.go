package main

import (
	"context"
	"database/sql"
	"errors"
	"strings"
	"time"

	"github.com/Wei-Shaw/sub2api/internal/config"
	"github.com/Wei-Shaw/sub2api/internal/repository"
)

type targetAccess string

const (
	targetOffline  targetAccess = "offline"
	targetReadOnly targetAccess = "read-only-verification"
	// Dry-run checks also write before rollback; they require write consent.
	targetWrite targetAccess = "transactional-write-or-rollback"
)

type migrationTargetOptions struct {
	Environment            string
	ExpectedDatabase       string
	ConfirmProductionWrite string
}

func (o migrationTargetOptions) validate(access targetAccess, initialize bool) error {
	switch access {
	case targetOffline, targetReadOnly, targetWrite:
	default:
		return errors.New("unrecognized target access intent")
	}
	if o.Environment != "development" && o.Environment != "production" {
		return errors.New("-target-environment must be development or production")
	}
	if access == targetOffline {
		if o.Environment != "development" || o.ExpectedDatabase != "" || o.ConfirmProductionWrite != "" {
			return errors.New("target options are not valid for an offline/source operation")
		}
		return nil
	}
	if initialize && o.Environment != "development" {
		return errors.New("schema initialization is development-only; production uses native setup/migrations under separate authorization")
	}
	if o.Environment == "development" {
		if (o.ExpectedDatabase != "" && o.ExpectedDatabase != "sub2api_dev") || o.ConfirmProductionWrite != "" {
			return errors.New("development target remains local sub2api_dev; production confirmation is not applicable")
		}
		return nil
	}
	if strings.TrimSpace(o.ExpectedDatabase) == "" || strings.TrimSpace(o.ExpectedDatabase) != o.ExpectedDatabase || o.ExpectedDatabase == "sub2api_dev" {
		return errors.New("production target requires an explicit non-development -expect-target-database")
	}
	if access == targetReadOnly {
		if o.ConfirmProductionWrite != "" {
			return errors.New("production write confirmation is not valid for a read-only verification")
		}
	} else if o.ConfirmProductionWrite != o.ExpectedDatabase {
		return errors.New("production import and rollback checks require -confirm-production-write matching -expect-target-database")
	}
	return nil
}

func (o migrationTargetOptions) validateConfig(cfg *config.Config, access targetAccess) error {
	if err := o.validate(access, false); err != nil {
		return err
	}
	if o.Environment == "development" {
		if cfg.Database.DBName != "sub2api_dev" || (cfg.Database.Host != "127.0.0.1" && cfg.Database.Host != "localhost" && cfg.Database.Host != "::1") || cfg.Server.Mode != "debug" {
			return errors.New("development target requires native debug config pointing to local database sub2api_dev")
		}
	} else {
		if cfg.Database.DBName != o.ExpectedDatabase || cfg.Server.Mode != "release" || cfg.RunMode != config.RunModeStandard {
			return errors.New("production target requires native release/standard config matching the explicit expected database (credentials suppressed)")
		}
	}
	return nil
}

type targetIdentity struct {
	Environment     string       `json:"environment"`
	Database        string       `json:"database"`
	Access          targetAccess `json:"access"`
	SessionReadOnly bool         `json:"session_read_only"`
}

type targetReport struct {
	Target targetIdentity `json:"target"`
	Result any            `json:"result"`
}

type migrationTarget struct {
	db       *sql.DB
	cfg      *config.Config
	identity targetIdentity
}

func (t *migrationTarget) report(result any, err error) (*targetReport, error) {
	if err != nil {
		return nil, err
	}
	return &targetReport{Target: t.identity, Result: result}, nil
}

func openMigrationTarget(ctx context.Context, o migrationTargetOptions, access targetAccess) (*migrationTarget, error) {
	if err := o.validate(access, false); err != nil {
		return nil, err
	}
	if access == targetOffline {
		return nil, errors.New("offline operations do not open a target")
	}
	// Native config is the ONLY connection source: no DSN flags, source-env
	// fallback, alternate config copy, automatic DB creation or schema rewriting.
	cfg, err := config.Load()
	if err != nil {
		return nil, errors.New("cannot load native target config; validate backend/config.yaml (credentials suppressed)")
	}
	if err = o.validateConfig(cfg, access); err != nil {
		return nil, err
	}
	dsn := cfg.Database.DSNWithTimezone(cfg.Timezone)
	if access == targetReadOnly {
		dsn += " default_transaction_read_only=on"
	}
	db, err := sql.Open("postgres", dsn)
	if err != nil {
		return nil, errors.New("cannot open target PostgreSQL connection (credentials suppressed)")
	}
	var name string
	var sourceTables, readOnly bool
	// Both products have channels. Source-only tables identify the wrong DB;
	// connection startup enforces read-only on EVERY pooled verification session.
	if err = db.QueryRowContext(ctx, `SELECT current_database(), EXISTS(SELECT 1 FROM pg_tables WHERE schemaname='public' AND tablename IN ('tokens','abilities')), current_setting('transaction_read_only')='on'`).Scan(&name, &sourceTables, &readOnly); err != nil {
		_ = db.Close()
		return nil, errors.New("cannot verify target database identity/access (credentials suppressed)")
	}
	if name != cfg.Database.DBName || sourceTables || (access == targetReadOnly && !readOnly) || (access == targetWrite && readOnly) {
		_ = db.Close()
		return nil, errors.New("refusing source New API schema, unexpected database or incorrect read/write session")
	}
	return &migrationTarget{db: db, cfg: cfg, identity: targetIdentity{Environment: o.Environment, Database: name, Access: access, SessionReadOnly: readOnly}}, nil
}

func initializeDevelopmentTarget() (*targetReport, error) {
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Minute)
	defer cancel()
	target, err := openMigrationTarget(ctx, migrationTargetOptions{Environment: "development"}, targetWrite)
	if err != nil {
		return nil, err
	}
	defer func() { _ = target.db.Close() }()
	if err = repository.ApplyMigrations(ctx, target.db); err != nil {
		return nil, err
	}
	var applied, tables int64
	if err = target.db.QueryRowContext(ctx, `SELECT (SELECT count(*) FROM schema_migrations),(SELECT count(*) FROM pg_tables WHERE schemaname='public')`).Scan(&applied, &tables); err != nil {
		return nil, err
	}
	return target.report(map[string]any{"native_migrations_applied": applied, "tables": tables, "application_data_imported": false}, nil)
}
