package main

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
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
	if action == "user-map" {
		if mappingPath != "" {
			return nil, errors.New("user-map generates a template; it does not read -mapping-file")
		}
		return newapi.UserMappingTemplate(bundle)
	}
	if mappingPath == "" {
		return nil, errors.New("this data action requires -mapping-file")
	}
	var mapping newapi.UserMapping
	if err := readDataJSON(mappingPath, &mapping); err != nil {
		return nil, err
	}
	if action == "plan-users" {
		return newapi.PlanUsers(bundle, mapping)
	}
	if action != "check-users" && action != "import-users" && action != "verify-users" {
		return nil, fmt.Errorf("unknown data action %q", action)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Minute)
	defer cancel()
	db, err := openDevelopmentTarget(ctx)
	if err != nil {
		return nil, err
	}
	defer db.Close()
	if action == "verify-users" {
		return newapi.VerifyUsers(ctx, db, bundle, mapping)
	}
	return newapi.ImportUsers(ctx, db, bundle, mapping, action == "import-users")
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
	return nil
}
