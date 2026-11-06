package main

import (
	"bytes"
	"testing"

	"github.com/Wei-Shaw/sub2api/internal/config"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestTargetConsentDistinguishesVerificationFromRollbackWrites(t *testing.T) {
	const db = "sub2api_migration_fixture"
	prod := migrationTargetOptions{Environment: "production", ExpectedDatabase: db}
	for _, tc := range []struct {
		name       string
		options    migrationTargetOptions
		access     targetAccess
		initialize bool
		want       string
	}{
		{"default dev", migrationTargetOptions{Environment: "development"}, targetWrite, false, ""},
		{"unknown environment", migrationTargetOptions{Environment: "prod"}, targetReadOnly, false, "development or production"},
		{"unknown intent", prod, targetAccess("other"), false, "unrecognized"},
		{"offline production forbidden", prod, targetOffline, false, "offline/source"},
		{"offline identity forbidden", migrationTargetOptions{Environment: "development", ExpectedDatabase: db}, targetOffline, false, "offline/source"},
		{"dev arbitrary database forbidden", migrationTargetOptions{Environment: "development", ExpectedDatabase: db}, targetWrite, false, "local sub2api_dev"},
		{"production missing identity", migrationTargetOptions{Environment: "production"}, targetReadOnly, false, "expect-target-database"},
		{"production dev identity forbidden", migrationTargetOptions{Environment: "production", ExpectedDatabase: "sub2api_dev"}, targetReadOnly, false, "non-development"},
		{"read-only production accepted", prod, targetReadOnly, false, ""},
		{"import needs consent", prod, targetWrite, false, "confirm-production-write"},
		{"wrong consent", migrationTargetOptions{Environment: "production", ExpectedDatabase: db, ConfirmProductionWrite: "different"}, targetWrite, false, "matching"},
		{"explicit write consent", migrationTargetOptions{Environment: "production", ExpectedDatabase: db, ConfirmProductionWrite: db}, targetWrite, false, ""},
		{"verification cannot carry write consent", migrationTargetOptions{Environment: "production", ExpectedDatabase: db, ConfirmProductionWrite: db}, targetReadOnly, false, "not valid"},
		{"production initialization forbidden", prod, targetWrite, true, "development-only"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			err := tc.options.validate(tc.access, tc.initialize)
			if tc.want == "" {
				require.NoError(t, err)
			} else {
				require.ErrorContains(t, err, tc.want)
			}
		})
	}
	// Checks are not read-only operations merely because they roll back.
	for _, action := range []string{"check-users", "check-routing", "check-access", "check-pages", "check-gifts", "check-branding", "check-smtp", "check-routing-defaults", "configure-routing-defaults", "import-users", "import-routing", "import-access", "import-pages", "import-gifts", "import-branding", "import-smtp", "check-auth", "import-auth", "check-announcements", "import-announcements", "check-operations", "import-operations", "check-moderation", "import-moderation"} {
		access, err := dataActionAccess(action)
		require.NoError(t, err)
		assert.Equal(t, targetWrite, access)
		require.ErrorContains(t, prod.validate(access, false), "confirm-production-write")
	}
	for _, action := range []string{"verify-users", "verify-routing", "verify-access", "verify-pages", "verify-gifts", "branding-map", "verify-branding", "smtp-map", "verify-smtp", "prepare-routing-defaults", "auth-map", "verify-auth", "verify-announcements", "operations-map", "verify-operations", "moderation-map", "verify-moderation"} {
		access, err := dataActionAccess(action)
		require.NoError(t, err)
		assert.Equal(t, targetReadOnly, access)
		require.NoError(t, prod.validate(access, false))
	}
}

func TestNativeTargetConfigCannotBeReinterpretedByCLISelection(t *testing.T) {
	for _, tc := range []struct {
		name, environment, expected, host, database, mode, runMode string
		allowed                                                    bool
	}{
		{"local dev", "development", "", "127.0.0.1", "sub2api_dev", "debug", config.RunModeStandard, true},
		{"remote dev rejected", "development", "", "db.example.test", "sub2api_dev", "debug", config.RunModeStandard, false},
		{"release is not dev", "development", "", "localhost", "sub2api_dev", "release", config.RunModeStandard, false},
		{"wrong dev database", "development", "", "localhost", "other", "debug", config.RunModeStandard, false},
		{"explicit production", "production", "sub2api_target", "db.example.test", "sub2api_target", "release", config.RunModeStandard, true},
		{"production may be local on target host", "production", "sub2api_target", "127.0.0.1", "sub2api_target", "release", config.RunModeStandard, true},
		{"selection does not rewrite database", "production", "sub2api_target", "db.example.test", "other", "release", config.RunModeStandard, false},
		{"production cannot bless debug", "production", "sub2api_target", "db.example.test", "sub2api_target", "debug", config.RunModeStandard, false},
		{"production cannot bypass billing with simple mode", "production", "sub2api_target", "db.example.test", "sub2api_target", "release", config.RunModeSimple, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			cfg := &config.Config{RunMode: tc.runMode}
			cfg.Database.Host = tc.host
			cfg.Database.DBName = tc.database
			cfg.Server.Mode = tc.mode
			options := migrationTargetOptions{Environment: tc.environment, ExpectedDatabase: tc.expected}
			err := options.validateConfig(cfg, targetReadOnly)
			if tc.allowed {
				require.NoError(t, err)
			} else {
				require.Error(t, err)
			}
			assert.Equal(t, tc.database, cfg.Database.DBName, "selection must not rewrite native config")
		})
	}
}

func TestTargetCLIRefusesInvalidConsentBeforeFilesOrConnections(t *testing.T) {
	for _, tc := range []struct {
		name string
		args []string
		want string
	}{
		{"verify needs exact identity", []string{"-verify-prices", "not-opened.json", "-target-environment", "production", "-out", "main_test.go"}, "expect-target-database"},
		{"import needs separate consent", []string{"-import-prices", "not-opened.json", "-target-environment", "production", "-expect-target-database", "sub2api_target", "-out", "main_test.go"}, "confirm-production-write"},
		{"check also needs write consent", []string{"-data-action", "check-pages", "-bundle-file", "not-opened.json", "-target-environment", "production", "-expect-target-database", "sub2api_target", "-out", "main_test.go"}, "confirm-production-write"},
		{"production requires private receipt", []string{"-verify-prices", "not-opened.json", "-target-environment", "production", "-expect-target-database", "sub2api_target"}, "private -out"},
		{"brand baseline requires private receipt", []string{"-data-action", "branding-map", "-bundle-file", "not-opened.json"}, "private -out"},
		{"brand plan requires private receipt", []string{"-data-action", "plan-branding", "-bundle-file", "not-opened.json"}, "private -out"},
		{"brand check needs separate production consent", []string{"-data-action", "check-branding", "-bundle-file", "not-opened.json", "-target-environment", "production", "-expect-target-database", "sub2api_target", "-out", "main_test.go"}, "confirm-production-write"},
		{"SMTP baseline requires private receipt", []string{"-data-action", "smtp-map", "-bundle-file", "not-opened.json"}, "private -out"},
		{"SMTP plan requires private receipt", []string{"-data-action", "plan-smtp", "-bundle-file", "not-opened.json"}, "private -out"},
		{"SMTP import needs separate production consent", []string{"-data-action", "import-smtp", "-bundle-file", "not-opened.json", "-target-environment", "production", "-expect-target-database", "sub2api_target", "-out", "main_test.go"}, "confirm-production-write"},
		{"routing defaults baseline requires private receipt", []string{"-data-action", "prepare-routing-defaults", "-bundle-file", "not-opened.json"}, "private -out"},
		{"routing defaults check needs production write consent", []string{"-data-action", "check-routing-defaults", "-bundle-file", "not-opened.json", "-target-environment", "production", "-expect-target-database", "sub2api_target", "-out", "main_test.go"}, "confirm-production-write"},
		{"auth baseline requires private receipt", []string{"-data-action", "auth-map", "-bundle-file", "not-opened.json"}, "private -out"},
		{"auth plan requires private receipt", []string{"-data-action", "plan-auth", "-bundle-file", "not-opened.json"}, "private -out"},
		{"auth check needs production write consent", []string{"-data-action", "check-auth", "-bundle-file", "not-opened.json", "-target-environment", "production", "-expect-target-database", "sub2api_target", "-out", "main_test.go"}, "confirm-production-write"},
		{"announcement check needs production write consent", []string{"-data-action", "check-announcements", "-bundle-file", "not-opened.json", "-target-environment", "production", "-expect-target-database", "sub2api_target", "-out", "main_test.go"}, "confirm-production-write"},
		{"moderation baseline requires private receipt", []string{"-data-action", "moderation-map", "-bundle-file", "not-opened.json"}, "private -out"},
		{"moderation plan requires private receipt", []string{"-data-action", "plan-moderation", "-bundle-file", "not-opened.json"}, "private -out"},
		{"moderation check needs production write consent", []string{"-data-action", "check-moderation", "-bundle-file", "not-opened.json", "-target-environment", "production", "-expect-target-database", "sub2api_target", "-out", "main_test.go"}, "confirm-production-write"},
		{"operations baseline requires private receipt", []string{"-data-action", "operations-map", "-bundle-file", "not-opened.json"}, "private -out"},
		{"operations plan requires private receipt", []string{"-data-action", "plan-operations", "-bundle-file", "not-opened.json"}, "private -out"},
		{"operations check needs production write consent", []string{"-data-action", "check-operations", "-bundle-file", "not-opened.json", "-target-environment", "production", "-expect-target-database", "sub2api_target", "-out", "main_test.go"}, "confirm-production-write"},
		{"source has no target", []string{"-print-sql", "-target-environment", "production", "-expect-target-database", "sub2api_target"}, "offline/source"},
		{"cannot initialize production", []string{"-initialize-dev-target", "-target-environment", "production", "-expect-target-database", "sub2api_target", "-confirm-production-write", "sub2api_target"}, "development-only"},
		{"consent cannot overwrite receipt", []string{"-import-prices", "not-opened.json", "-target-environment", "production", "-expect-target-database", "sub2api_target", "-confirm-production-write", "sub2api_target", "-out", "main_test.go"}, "reserve report"},
		{"old import name removed", []string{"-import-dev-prices", "not-opened.json"}, "flag provided but not defined"},
		{"old verify name removed", []string{"-verify-dev-prices", "not-opened.json"}, "flag provided but not defined"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var out, errOut bytes.Buffer
			err := run(tc.args, &out, &errOut)
			require.ErrorContains(t, err, tc.want)
			assert.Empty(t, out.String())
		})
	}
}
