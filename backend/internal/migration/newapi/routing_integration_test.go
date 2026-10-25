//go:build integration

package newapi

import (
	"context"
	"encoding/json"
	"os"
	"strings"
	"testing"

	"entgo.io/ent/dialect"
	entsql "entgo.io/ent/dialect/sql"
	"github.com/Wei-Shaw/sub2api/ent"
	"github.com/Wei-Shaw/sub2api/internal/repository"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestNativeGroupCreationHonorsCallerTransaction(t *testing.T) {
	ctx, db := nativeMigrationTarget(t)
	b, m := routingBundleFixture(t)
	plan, err := PlanRouting(b, m)
	require.NoError(t, err)
	g := plan.Groups[0].Native
	g.Name = "migration-tx-contract-only"
	client := ent.NewClient(ent.Driver(entsql.OpenDB(dialect.Postgres, db)))
	tx, err := client.Tx(ctx)
	require.NoError(t, err)
	defer func() {
		_ = tx.Rollback()
		if g.ID > 0 {
			_, err := db.ExecContext(context.Background(), `DELETE FROM scheduler_outbox WHERE group_id=$1`, g.ID)
			require.NoError(t, err)
			_, err = db.ExecContext(context.Background(), `DELETE FROM groups WHERE id=$1 AND name=$2`, g.ID, g.Name)
			require.NoError(t, err)
		}
	}()
	// The repository uses a normal client; only the existing native context
	// carries the caller's transaction. Both the group and outbox must follow it.
	require.NoError(t, repository.NewGroupRepository(client, db).Create(ent.NewTxContext(ctx, tx), &g))
	rows, err := tx.Client().QueryContext(ctx, `SELECT (SELECT count(*) FROM groups WHERE id=$1),(SELECT count(*) FROM scheduler_outbox WHERE group_id=$1)`, g.ID)
	require.NoError(t, err)
	require.True(t, rows.Next())
	var groups, events int
	require.NoError(t, rows.Scan(&groups, &events))
	require.NoError(t, rows.Close())
	assert.Equal(t, 1, groups)
	assert.Equal(t, 1, events)
	require.NoError(t, tx.Rollback())
	require.NoError(t, db.QueryRowContext(ctx, `SELECT (SELECT count(*) FROM groups WHERE id=$1),(SELECT count(*) FROM scheduler_outbox WHERE group_id=$1)`, g.ID).Scan(&groups, &events))
	assert.Zero(t, groups)
	assert.Zero(t, events)
}

func TestNativeRoutingTransactionIncludesBindingsRoutesAndOutbox(t *testing.T) {
	ctx, db := nativeMigrationTarget(t)
	tables := []string{"groups", "accounts", "account_groups", "composite_model_routes", "scheduler_outbox", "users", "api_keys", "channels", "channel_model_pricing", "channel_pricing_intervals"}
	before := map[string]int{}
	for _, table := range tables {
		var n int
		require.NoError(t, db.QueryRowContext(ctx, "SELECT count(*) FROM "+table).Scan(&n))
		before[table] = n
	}
	b, m := routingBundleFixture(t)
	if before["accounts"] != 0 || before["composite_model_routes"] != 0 {
		t.Log("existing native routing is retained; this run checks the refusal path, not the earlier pristine-target round-trip")
		_, err := ImportRouting(ctx, db, b, m, false)
		require.ErrorContains(t, err, "refusing duplicate import")
		for _, table := range tables {
			var n int
			require.NoError(t, db.QueryRowContext(ctx, "SELECT count(*) FROM "+table).Scan(&n))
			assert.Equal(t, before[table], n, table)
		}
		return
	}
	// No second service, DB or upstream requests. Verification crosses real
	// native repositories, account model selection and CompositeRouteResolver.
	receipt, err := ImportRouting(ctx, db, b, m, false)
	require.NoError(t, err)
	assert.True(t, receipt.Verified)
	assert.False(t, receipt.Committed)
	assert.True(t, receipt.AllAccountsDisabled)
	assert.Len(t, receipt.AccountIDs, 6)
	assert.Len(t, receipt.GroupIDs, 1)
	assert.Equal(t, 7, receipt.Routes)
	for _, table := range tables {
		var n int
		require.NoError(t, db.QueryRowContext(ctx, "SELECT count(*) FROM "+table).Scan(&n))
		assert.Equal(t, before[table], n, "dry-run rollback: %s", table)
	}

	// Native validates source channel 2's name after the group, its outbox
	// event, channel 1 and its bindings/outbox have already been inserted.
	var invalid sourceChannel
	require.NoError(t, json.Unmarshal(b.Tables["channels"][1], &invalid))
	invalid.Name = strings.Repeat("x", 101)
	raw, err := json.Marshal(invalid)
	require.NoError(t, err)
	b.Tables["channels"][1] = raw
	m.BundleSHA256, err = b.Fingerprint()
	require.NoError(t, err)
	p, err := PlanRouting(b, m)
	require.NoError(t, err)
	require.True(t, p.Ready)
	_, err = ImportRouting(ctx, db, b, m, true)
	require.ErrorContains(t, err, "source channel 2")
	for _, table := range tables {
		var n int
		require.NoError(t, db.QueryRowContext(ctx, "SELECT count(*) FROM "+table).Scan(&n))
		assert.Equal(t, before[table], n, "mid-batch rollback: %s", table)
	}
}

// Optional private fixtures exercise the already imported real routing domain
// without copying its credentials into the public repository or changing it.
func TestNativeBaseRoutingVerificationAfterScopedAccess(t *testing.T) {
	bundlePath := os.Getenv("NEWAPI_ROUTING_BUNDLE_FILE")
	mappingPath := os.Getenv("NEWAPI_ROUTING_MAPPING_FILE")
	if bundlePath == "" || mappingPath == "" {
		t.Skip("provide private routing bundle/mapping paths to check the real imported domain")
	}
	ctx, db := nativeMigrationTarget(t)
	data, err := os.ReadFile(bundlePath)
	require.NoError(t, err)
	var b Bundle
	require.NoError(t, json.Unmarshal(data, &b))
	data, err = os.ReadFile(mappingPath)
	require.NoError(t, err)
	var m RoutingMapping
	require.NoError(t, json.Unmarshal(data, &m))
	p, err := PlanRouting(b, m)
	require.NoError(t, err)
	require.True(t, p.Ready)
	original, err := VerifyRouting(ctx, db, b, m)
	require.NoError(t, err)
	client := ent.NewClient(ent.Driver(entsql.OpenDB(dialect.Postgres, db)))
	tx, err := client.Tx(ctx)
	require.NoError(t, err)
	defer tx.Rollback()
	txctx := ent.NewTxContext(ctx, tx)
	groupRepo := repository.NewAdminGroupRepository(tx.Client(), db)
	baseID := original.GroupIDs[p.Groups[0].SourceGroup]
	base, err := groupRepo.GetByIDLite(txctx, baseID)
	require.NoError(t, err)
	scope := *base
	scope.ID = 0
	scope.Name = "contract-base-verifier-scoped-access"
	require.NoError(t, groupRepo.CreateFromSource(txctx, &scope, baseID))
	routeRepo := repository.NewCompositeModelRouteRepository(tx.Client())
	routes, err := routeRepo.ListByGroup(txctx, baseID, true)
	require.NoError(t, err)
	require.NotEmpty(t, routes)
	route := routes[0]
	route.ID = 0
	route.GroupID = scope.ID
	require.NoError(t, routeRepo.Create(txctx, &route))
	// Extra scoped bindings and routes must not be mistaken for corrupted BASE
	// routing. VerifyAccess separately owns exact scope/grant reconciliation.
	verified, err := verifyRouting(txctx, tx.Client(), db, p)
	require.NoError(t, err)
	assert.Equal(t, original.AccountIDs, verified.AccountIDs)
	assert.Equal(t, original.GroupIDs, verified.GroupIDs)
	assert.Equal(t, original.Routes, verified.Routes)
	// Verify the actual imported domain refuses protocol drift or account-model
	// filtering bypass. Both mutations are inside this same rollback-only tx.
	accounts := repository.NewAccountRepository(tx.Client(), db, nil)
	for _, a := range p.Accounts {
		if a.OpenAIResponsesMode == "" {
			continue
		}
		id := original.AccountIDs[a.SourceID]
		wrong := "force_responses"
		if a.OpenAIResponsesMode == wrong {
			wrong = "force_chat_completions"
		}
		require.NoError(t, accounts.UpdateExtra(txctx, id, map[string]any{"openai_responses_mode": wrong}))
		_, err = verifyRouting(txctx, tx.Client(), db, p)
		require.ErrorContains(t, err, "protocol/model-filter policy mismatch")
		require.NoError(t, accounts.UpdateExtra(txctx, id, map[string]any{"openai_responses_mode": a.OpenAIResponsesMode, "openai_passthrough": true}))
		_, err = verifyRouting(txctx, tx.Client(), db, p)
		require.ErrorContains(t, err, "protocol/model-filter policy mismatch")
		break
	}
	require.NoError(t, tx.Rollback())
	verified, err = VerifyRouting(ctx, db, b, m)
	require.NoError(t, err)
	assert.Equal(t, original.GroupIDs, verified.GroupIDs)
}
