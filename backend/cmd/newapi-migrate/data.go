package main

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"strings"
	"time"

	"github.com/Wei-Shaw/sub2api/internal/migration/newapi"
)

func exportSourceBundle(envFile, schema string) (newapi.Bundle, error) {
	db, err := openSourceFromFile(envFile)
	if err != nil {
		return newapi.Bundle{}, err
	}
	defer db.Close()
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Minute)
	defer cancel()
	bundle, err := newapi.Export(ctx, db, schema)
	if err != nil {
		return newapi.Bundle{}, errors.New("private source export failed; inspect source schema/connection without printing credentials")
	}
	return bundle, nil
}

func runDataAction(action, bundlePath, mappingPath string) (any, error) {
	switch action {
	case "user-map", "routing-map", "access-map", "plan-users", "check-users", "import-users", "verify-users", "plan-routing", "check-routing", "import-routing", "verify-routing", "plan-access", "check-access", "import-access", "verify-access", "plan-media", "plan-obligations", "page-map", "plan-pages", "check-pages", "import-pages", "verify-pages":
	default:
		return nil, fmt.Errorf("unknown data action %q", action)
	}
	if bundlePath == "" {
		return nil, errors.New("data actions require -bundle-file")
	}
	var bundle newapi.Bundle
	if err := readDataJSON(bundlePath, &bundle); err != nil {
		return nil, err
	}
	if err := bundle.Validate(); err != nil {
		return nil, err
	}
	if action == "plan-media" || action == "plan-obligations" {
		if mappingPath != "" {
			return nil, errors.New("obligation/media inventory does not accept or approve a mapping")
		}
		if action == "plan-media" {
			return newapi.PlanMedia(bundle)
		}
		return newapi.PlanObligations(bundle)
	}
	if action == "user-map" || action == "routing-map" || action == "access-map" || action == "page-map" {
		if mappingPath != "" {
			return nil, errors.New("mapping generation does not read -mapping-file")
		}
		if action == "page-map" {
			return newapi.PagesMappingTemplate(bundle)
		}
		if action == "routing-map" {
			return newapi.RoutingMappingTemplate(bundle)
		}
		if action == "access-map" {
			return newapi.AccessMappingTemplate(bundle)
		}
		return newapi.UserMappingTemplate(bundle)
	}
	if mappingPath == "" {
		return nil, errors.New("this data action requires -mapping-file")
	}
	if strings.HasSuffix(action, "pages") {
		return runPagesAction(action, bundle, mappingPath)
	}
	var users newapi.UserMapping
	var routing newapi.RoutingMapping
	var access newapi.AccessMapping
	if strings.HasSuffix(action, "access") {
		if err := readDataJSON(mappingPath, &access); err != nil {
			return nil, err
		}
		if action == "plan-access" {
			return newapi.PlanAccess(bundle, access)
		}
	} else if strings.HasSuffix(action, "routing") {
		if err := readDataJSON(mappingPath, &routing); err != nil {
			return nil, err
		}
		if action == "plan-routing" {
			return newapi.PlanRouting(bundle, routing)
		}
	} else {
		if err := readDataJSON(mappingPath, &users); err != nil {
			return nil, err
		}
		if action == "plan-users" {
			return newapi.PlanUsers(bundle, users)
		}
	}
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Minute)
	defer cancel()
	db, err := openDevelopmentTarget(ctx)
	if err != nil {
		return nil, err
	}
	defer db.Close()
	switch action {
	case "verify-access":
		return newapi.VerifyAccess(ctx, db, bundle, access)
	case "check-access", "import-access":
		return newapi.ImportAccess(ctx, db, bundle, access, action == "import-access")
	case "verify-users":
		return newapi.VerifyUsers(ctx, db, bundle, users)
	case "verify-routing":
		return newapi.VerifyRouting(ctx, db, bundle, routing)
	case "check-users", "import-users":
		return newapi.ImportUsers(ctx, db, bundle, users, action == "import-users")
	default:
		return newapi.ImportRouting(ctx, db, bundle, routing, action == "import-routing")
	}
}

func readDataJSON(path string, dst any) error {
	f, err := os.Open(path)
	if err != nil {
		return err
	}
	defer f.Close()
	decoder := json.NewDecoder(f)
	decoder.DisallowUnknownFields()
	if err := decoder.Decode(dst); err != nil {
		return fmt.Errorf("decode migration input: %w", err)
	}
	if err := decoder.Decode(new(any)); err != io.EOF {
		return errors.New("migration input must contain exactly one JSON value")
	}
	return nil
}
