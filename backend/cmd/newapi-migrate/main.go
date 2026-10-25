// newapi-migrate prepares a cross-product migration without starting a server.
// Source access is read-only. Target schema initialization is restricted to
// the explicitly named local development database and uses native migrations.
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
	pricingFile := flags.String("convert-text-prices", "", "convert an explicit text/cache price mapping JSON file into native Channel pricing; no database access")
	importPricingFile := flags.String("import-dev-text-prices", "", "persist and verify converted text prices through the native Channel repository in local sub2api_dev; never activates traffic")
	printSQL := flags.Bool("print-sql", false, "emit the identical read-only psql inventory script; do not connect")
	initializeTarget := flags.Bool("initialize-dev-target", false, "initialize local sub2api_dev using native config and native SQL migrations; no application data is imported")
	out := flags.String("out", "", "create a new report file; refuses to overwrite existing evidence (default stdout)")
	if err := flags.Parse(args); err != nil {
		return err
	}
	if flags.NArg() != 0 {
		return errors.New("unexpected arguments; no application data import is implemented")
	}
	modes := 0
	for _, enabled := range []bool{*printSQL, *sourceFile != "", *inventoryFile != "", *initializeTarget, *pricingFile != "", *importPricingFile != ""} {
		if enabled {
			modes++
		}
	}
	if modes != 1 {
		return errors.New("choose exactly one inventory, initialization or text pricing operation")
	}
	var payload []byte
	if *initializeTarget || *pricingFile != "" || *importPricingFile != "" {
		var result map[string]any
		var err error
		if *initializeTarget {
			result, err = initializeDevelopmentTarget()
		} else if *importPricingFile != "" {
			result, err = importDevelopmentTextPrices(*importPricingFile)
		} else {
			result, err = convertPricingFile(*pricingFile)
		}
		if err != nil {
			return err
		}
		payload, err = json.MarshalIndent(result, "", "  ")
		if err != nil {
			return err
		}
		payload = append(payload, '\n')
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
	if *out == "" {
		_, err := stdout.Write(payload)
		return err
	}
	f, err := os.OpenFile(*out, os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0600)
	if err != nil {
		return fmt.Errorf("create report: %w", err)
	}
	if _, err := f.Write(payload); err != nil {
		f.Close()
		return fmt.Errorf("write report: %w", err)
	}
	return f.Close()
}

func collectFromFile(path, schema string) (newapi.Inventory, error) {
	// No dotenv values are exported to the process or copied to target config.
	values, err := gotenv.Read(path)
	if err != nil {
		return newapi.Inventory{}, errors.New("cannot parse source dotenv file (contents suppressed)")
	}
	dsn := values["SQL_DSN"]
	if dsn == "" {
		return newapi.Inventory{}, errors.New("source dotenv file must contain SQL_DSN; process environment fallback is forbidden")
	}
	if _, err := newapi.Query(schema); err != nil {
		return newapi.Inventory{}, err
	}
	db, err := sql.Open("postgres", dsn)
	if err != nil {
		return newapi.Inventory{}, errors.New("cannot open source PostgreSQL connection (DSN suppressed)")
	}
	defer db.Close()
	db.SetMaxOpenConns(1)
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
