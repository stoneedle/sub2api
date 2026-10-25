//go:build integration

package newapi

import (
	"context"
	"database/sql"
	"os"
	"testing"
	"time"

	"github.com/Wei-Shaw/sub2api/internal/config"
	"github.com/stretchr/testify/require"
)

func nativeMigrationTarget(t *testing.T) (context.Context, *sql.DB) {
	t.Helper()
	if os.Getenv("NEWAPI_MIGRATION_TARGET_TEST") != "1" {
		t.Skip("set NEWAPI_MIGRATION_TARGET_TEST=1 to use the existing native development database")
	}
	cfg := nativeMigrationTargetConfig(t)
	db, err := sql.Open("postgres", cfg.Database.DSNWithTimezone(cfg.Timezone))
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, db.Close()) })
	ctx, cancel := context.WithTimeout(context.Background(), time.Minute)
	t.Cleanup(cancel)
	var name string
	var sourceTables bool
	require.NoError(t, db.QueryRowContext(ctx, `SELECT current_database(), EXISTS(SELECT 1 FROM pg_tables WHERE schemaname='public' AND tablename IN ('tokens','abilities'))`).Scan(&name, &sourceTables))
	require.Equal(t, "sub2api_dev", name)
	require.False(t, sourceTables)
	return ctx, db
}

func nativeMigrationTargetConfig(t *testing.T) *config.Config {
	t.Helper()
	cwd, err := os.Getwd()
	require.NoError(t, err)
	require.NoError(t, os.Chdir("../../.."))
	defer func() { require.NoError(t, os.Chdir(cwd)) }()
	cfg, err := config.Load()
	require.NoError(t, err)
	require.Equal(t, "sub2api_dev", cfg.Database.DBName)
	require.Equal(t, "debug", cfg.Server.Mode)
	require.Contains(t, []string{"localhost", "127.0.0.1", "::1"}, cfg.Database.Host)
	return cfg
}
