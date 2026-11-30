// newapi-migrate prepares a cross-product migration without starting a server.
// Source access is read-only. Target access follows an explicit environment
// and access intent; only development schema initialization is offered here.
package main

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"os"
	"strings"
	"time"

	"github.com/Wei-Shaw/sub2api/internal/migration/newapi"
	"github.com/lib/pq"
	"github.com/subosito/gotenv"
)

func main() {
	if err := run(os.Args[1:], os.Stdout, os.Stderr); err != nil {
		fmt.Fprintln(os.Stderr, err)
		os.Exit(1)
	}
}

func run(args []string, stdout, stderr io.Writer) error {
	flags := flag.NewFlagSet("newapi-migrate", flag.ContinueOnError)
	flags.SetOutput(stderr)
	sourceFile := flags.String("source-env-file", "", "read SQL_DSN only from an existing New API dotenv file; never inherit process SQL_DSN")
	inventoryFile := flags.String("inventory-file", "", "an existing credential-free JSON inventory produced by the emitted psql script")
	schema := flags.String("source-schema", "public", "source PostgreSQL schema")
	pricingFile := flags.String("convert-prices", "", "compile a reviewed price book (expression/ratio/fixed image); no database access")
	auditPricing := flags.String("audit-prices", "", "audit a reviewed book against the existing native local catalog and settlement precision; no DB/network or activation")
	importPricingFile := flags.String("import-prices", "", "atomically persist and verify a reviewed price book and base/scope bindings in the selected native target; never activates traffic")
	verifyPricingFile := flags.String("verify-prices", "", "independently verify a reviewed native price book without changing data")
	mediaExportFile := flags.String("export-media", "", "GET and verify source media objects listed in this private bundle; requires -source-env-file and a NEW -media-dir; never writes source storage")
	mediaVerifyFile := flags.String("verify-media-export", "", "independently verify a private local media archive against this original source bundle")
	mediaDir := flags.String("media-dir", "", "private local media archive directory; new for export, existing for verification")
	exportEnv := flags.String("export-source", "", "export a SECRET-BEARING consistent source bundle from this dotenv file; -out is mandatory")
	dataAction := flags.String("data-action", "", "private bundle operation: user-map/routing-map/access-map; plan/check/import/verify-users/routing/access; plan-media/plan-obligations; page-map/plan-pages/check-pages/import-pages/verify-pages; gift-map/plan-gifts/check-gifts/import-gifts/verify-gifts; branding-map (reads native baseline)/plan-branding/check-branding/import-branding/verify-branding; smtp-map (reads native baseline)/plan-smtp/check-smtp/import-smtp/verify-smtp; prepare-routing-defaults/check-routing-defaults/configure-routing-defaults (before users/access/pricing; verify-routing checks final public/RPM/signup defaults); auth-map (reads native baseline)/plan-auth/check-auth/import-auth/verify-auth (local email lifecycle, not mail delivery); announcement-map/plan-announcements/check-announcements/import-announcements/verify-announcements; operations-map/plan-operations/check-operations/import-operations/verify-operations (preactivation passive V2, no probes); moderation-map/plan-moderation/check-moderation/import-moderation/verify-moderation (explicit keyword scope, no new API/ban/email)")
	bundleFile := flags.String("bundle-file", "", "private source bundle for a data action; never commit this file")
	mappingFile := flags.String("mapping-file", "", "explicit reviewed identity/access mapping for a data action")
	printSQL := flags.Bool("print-sql", false, "emit the identical read-only psql inventory script; do not connect")
	initializeTarget := flags.Bool("initialize-dev-target", false, "initialize local sub2api_dev using native config and native SQL migrations; no application data is imported")
	targetEnvironment := flags.String("target-environment", "development", "development (local debug sub2api_dev) or production (explicit native release/standard target); never changes config")
	expectedTargetDatabase := flags.String("expect-target-database", "", "mandatory exact database identity for production target operations; not a connection setting")
	confirmProductionWrite := flags.String("confirm-production-write", "", "must equal the expected production database for import/check writes; no effect on business or operator authorization")
	out := flags.String("out", "", "create a new report file; refuses to overwrite existing evidence (default stdout)")
	if err := flags.Parse(args); err != nil {
		return err
	}
	if flags.NArg() != 0 {
		return errors.New("unexpected positional arguments")
	}
	if (*mediaExportFile != "" || *mediaVerifyFile != "") && *mediaDir == "" {
		return errors.New("media archive operation requires -media-dir")
	}
	if *mediaExportFile != "" && *sourceFile == "" {
		return errors.New("media export requires an explicit -source-env-file")
	}
	if *mediaDir != "" && *mediaExportFile == "" && *mediaVerifyFile == "" {
		return errors.New("-media-dir is only valid for a media archive operation")
	}
	sourceInventory := *sourceFile != "" && *mediaExportFile == ""
	modes := 0
	for _, enabled := range []bool{*printSQL, sourceInventory, *mediaExportFile != "", *mediaVerifyFile != "", *inventoryFile != "", *initializeTarget, *pricingFile != "", *auditPricing != "", *importPricingFile != "", *verifyPricingFile != "", *exportEnv != "", *dataAction != ""} {
		if enabled {
			modes++
		}
	}
	if modes != 1 {
		return errors.New("choose exactly one inventory, initialization, pricing, export or data operation")
	}
	if (*exportEnv != "" || *mediaExportFile != "" || *mediaVerifyFile != "" || *dataAction == "user-map" || *dataAction == "page-map" || *dataAction == "plan-media" || *dataAction == "plan-obligations" || *dataAction == "gift-map" || strings.HasSuffix(*dataAction, "gifts") || *dataAction == "branding-map" || strings.HasSuffix(*dataAction, "branding") || *dataAction == "smtp-map" || strings.HasSuffix(*dataAction, "smtp") || strings.HasSuffix(*dataAction, "routing-defaults") || *dataAction == "auth-map" || strings.HasSuffix(*dataAction, "auth") || *dataAction == "announcement-map" || strings.HasSuffix(*dataAction, "announcements") || *dataAction == "operations-map" || strings.HasSuffix(*dataAction, "operations") || *dataAction == "moderation-map" || strings.HasSuffix(*dataAction, "moderation")) && *out == "" {
		return errors.New("private source, identity, obligation and media operations require a private -out file, never stdout")
	}
	targetOptions := migrationTargetOptions{Environment: *targetEnvironment, ExpectedDatabase: *expectedTargetDatabase, ConfirmProductionWrite: *confirmProductionWrite}
	access := targetOffline
	if *initializeTarget || *importPricingFile != "" {
		access = targetWrite
	} else if *verifyPricingFile != "" {
		access = targetReadOnly
	} else if *dataAction != "" {
		var err error
		access, err = dataActionAccess(*dataAction)
		if err != nil {
			return err
		}
	}
	if err := targetOptions.validate(access, *initializeTarget); err != nil {
		return err
	}
	if targetOptions.Environment == "production" && *out == "" {
		return errors.New("production target operations require a new private -out receipt")
	}
	// Reserve the evidence path BEFORE executing any database mutation.
	writer := stdout
	var report *os.File
	complete := false
	if *out != "" {
		var err error
		report, err = os.OpenFile(*out, os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0600)
		if err != nil {
			return fmt.Errorf("reserve report: %w", err)
		}
		defer func() {
			_ = report.Close()
			if !complete {
				_ = os.Remove(*out)
			}
		}()
		writer = report
	}
	var payload []byte
	if *mediaExportFile != "" || *mediaVerifyFile != "" || *initializeTarget || *pricingFile != "" || *auditPricing != "" || *importPricingFile != "" || *verifyPricingFile != "" || *exportEnv != "" || *dataAction != "" {
		var result any
		var err error
		if *mediaExportFile != "" {
			result, err = mediaArchiveFile(*mediaExportFile, *sourceFile, *mediaDir, true)
		} else if *mediaVerifyFile != "" {
			result, err = mediaArchiveFile(*mediaVerifyFile, "", *mediaDir, false)
		} else if *exportEnv != "" {
			err = exportSourceBundle(*exportEnv, *schema, writer)
		} else if *dataAction != "" {
			result, err = runDataAction(*dataAction, *bundleFile, *mappingFile, targetOptions)
		} else if *initializeTarget {
			result, err = initializeDevelopmentTarget()
		} else if *auditPricing != "" {
			result, err = auditPricingFile(*auditPricing)
		} else if *importPricingFile != "" {
			result, err = targetPriceBook(*importPricingFile, true, targetOptions)
		} else if *verifyPricingFile != "" {
			result, err = targetPriceBook(*verifyPricingFile, false, targetOptions)
		} else {
			result, err = convertPricingFile(*pricingFile)
		}
		if err != nil {
			return err
		}
		if *exportEnv == "" {
			payload, err = json.MarshalIndent(result, "", "  ")
			if err != nil {
				return err
			}
			payload = append(payload, '\n')
		}
	} else if *printSQL {
		script, err := newapi.PSQLScript(*schema)
		if err != nil {
			return err
		}
		payload = []byte(script)
	} else {
		var inv newapi.Inventory
		var err error
		if *inventoryFile != "" {
			raw, readErr := os.ReadFile(*inventoryFile)
			if readErr != nil {
				return fmt.Errorf("read inventory file: %w", readErr)
			}
			inv, err = newapi.Parse(raw)
		} else {
			inv, err = collectFromFile(*sourceFile, *schema)
		}
		if err != nil {
			return err
		}
		payload, err = json.MarshalIndent(newapi.Analyze(inv), "", "  ")
		if err != nil {
			return fmt.Errorf("encode inventory report: %w", err)
		}
		payload = append(payload, '\n')
	}
	if _, err := writer.Write(payload); err != nil {
		return fmt.Errorf("write report: %w", err)
	}
	if report != nil {
		if err := report.Close(); err != nil {
			return err
		}
	}
	complete = true
	return nil
}

func readSourceEnvironment(path string) (map[string]string, error) {
	values, err := gotenv.Read(path)
	if err != nil {
		return nil, errors.New("cannot parse source dotenv file (contents suppressed)")
	}
	return values, nil
}

func openSourceFromFile(path string) (*sql.DB, error) {
	// No dotenv values are exported to the process or copied to target config.
	values, err := readSourceEnvironment(path)
	if err != nil {
		return nil, err
	}
	dsn := values["SQL_DSN"]
	if dsn == "" {
		return nil, errors.New("source dotenv file must contain SQL_DSN; process environment fallback is forbidden")
	}
	db, err := sql.Open("postgres", dsn)
	if err != nil {
		return nil, errors.New("cannot open source PostgreSQL connection (DSN suppressed)")
	}
	db.SetMaxOpenConns(1)
	return db, nil
}

func collectFromFile(path, schema string) (newapi.Inventory, error) {
	if _, err := newapi.Query(schema); err != nil {
		return newapi.Inventory{}, err
	}
	db, err := openSourceFromFile(path)
	if err != nil {
		return newapi.Inventory{}, err
	}
	defer func() { _ = db.Close() }()
	ctx, cancel := context.WithTimeout(context.Background(), 90*time.Second)
	defer cancel()
	inv, err := newapi.Collect(ctx, db, schema)
	if err != nil {
		var pgErr *pq.Error
		if errors.As(err, &pgErr) {
			return inv, fmt.Errorf("source inventory failed: PostgreSQL %s: %s", pgErr.Code, pgErr.Message)
		}
		// lib/pq parse/network errors can contain a raw DSN. Do not log them.
		return inv, errors.New("source inventory failed; check connection/schema and PostgreSQL logs (DSN suppressed)")
	}
	return inv, nil
}
