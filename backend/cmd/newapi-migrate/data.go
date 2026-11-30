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

func dataActionAccess(action string) (targetAccess, error) {
	switch action {
	case "user-map", "routing-map", "access-map", "page-map", "plan-users", "plan-routing", "plan-access", "plan-pages", "plan-media", "plan-obligations", "gift-map", "plan-gifts", "plan-branding", "plan-smtp", "plan-auth", "announcement-map", "plan-announcements", "plan-operations", "plan-moderation":
		return targetOffline, nil
	case "verify-users", "verify-routing", "verify-access", "verify-pages", "verify-gifts", "branding-map", "verify-branding", "smtp-map", "verify-smtp", "prepare-routing-defaults", "auth-map", "verify-auth", "verify-announcements", "operations-map", "verify-operations", "moderation-map", "verify-moderation":
		return targetReadOnly, nil
	case "check-users", "import-users", "check-routing", "import-routing", "check-access", "import-access", "check-pages", "import-pages", "check-gifts", "import-gifts", "check-branding", "import-branding", "check-smtp", "import-smtp", "check-routing-defaults", "configure-routing-defaults", "check-auth", "import-auth", "check-announcements", "import-announcements", "check-operations", "import-operations", "check-moderation", "import-moderation":
		return targetWrite, nil
	default:
		return targetOffline, fmt.Errorf("unknown data action %q", action)
	}
}

func exportSourceBundle(envFile, schema string, out io.Writer) error {
	db, err := openSourceFromFile(envFile)
	if err != nil {
		return err
	}
	defer func() { _ = db.Close() }()
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Minute)
	defer cancel()
	if err := newapi.Export(ctx, db, schema, out); err != nil {
		return errors.New("private source export failed; partial output removed; inspect source/schema/storage without printing credentials")
	}
	return nil
}

func runDataAction(action, bundlePath, mappingPath string, options migrationTargetOptions) (any, error) {
	intent, err := dataActionAccess(action)
	if err != nil {
		return nil, err
	}
	if bundlePath == "" {
		return nil, errors.New("data actions require -bundle-file")
	}
	bundle, err := newapi.OpenBundle(bundlePath)
	if err != nil {
		return nil, err
	}
	defer func() { _ = bundle.Close() }()
	if action == "moderation-map" || strings.HasSuffix(action, "moderation") {
		return runModerationAction(action, bundle, mappingPath, options)
	}
	if action == "operations-map" || strings.HasSuffix(action, "operations") {
		return runOperationsAction(action, bundle, mappingPath, options)
	}
	if action == "auth-map" || strings.HasSuffix(action, "auth") {
		return runAuthAction(action, bundle, mappingPath, options)
	}
	if strings.HasSuffix(action, "routing-defaults") {
		return runRoutingDefaultsAction(action, bundle, mappingPath, options)
	}
	if action == "smtp-map" || strings.HasSuffix(action, "smtp") {
		return runSMTPAction(action, bundle, mappingPath, options)
	}
	if action == "branding-map" || strings.HasSuffix(action, "branding") {
		return runBrandingAction(action, bundle, mappingPath, options)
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
	if action == "user-map" || action == "routing-map" || action == "access-map" || action == "page-map" || action == "gift-map" || action == "announcement-map" {
		if mappingPath != "" {
			return nil, errors.New("mapping generation does not read -mapping-file")
		}
		if action == "announcement-map" {
			return newapi.AnnouncementMappingTemplate(bundle)
		}
		if action == "gift-map" {
			return newapi.GiftMappingTemplate(bundle)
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
	if strings.HasSuffix(action, "announcements") {
		return runAnnouncementsAction(action, bundle, mappingPath, options)
	}
	if strings.HasSuffix(action, "gifts") {
		return runGiftsAction(action, bundle, mappingPath, options)
	}
	if strings.HasSuffix(action, "pages") {
		return runPagesAction(action, bundle, mappingPath, options)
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
	target, err := openMigrationTarget(ctx, options, intent)
	if err != nil {
		return nil, err
	}
	defer func() { _ = target.db.Close() }()
	db := target.db
	switch action {
	case "verify-access":
		return target.report(newapi.VerifyAccess(ctx, db, bundle, access))
	case "check-access", "import-access":
		return target.report(newapi.ImportAccess(ctx, db, bundle, access, action == "import-access"))
	case "verify-users":
		return target.report(newapi.VerifyUsers(ctx, db, bundle, users))
	case "verify-routing":
		return target.report(newapi.VerifyRouting(ctx, db, bundle, routing))
	case "check-users", "import-users":
		return target.report(newapi.ImportUsers(ctx, db, bundle, users, action == "import-users"))
	default:
		return target.report(newapi.ImportRouting(ctx, db, bundle, routing, action == "import-routing"))
	}
}

func readDataJSON(path string, dst any) error {
	f, err := os.Open(path)
	if err != nil {
		return err
	}
	defer func() { _ = f.Close() }()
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
