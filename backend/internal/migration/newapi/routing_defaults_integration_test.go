//go:build integration

package newapi

import (
	"context"
	"encoding/json"
	"os"
	"testing"

	"entgo.io/ent/dialect"
	entsql "entgo.io/ent/dialect/sql"
	"github.com/Wei-Shaw/sub2api/ent"
	"github.com/Wei-Shaw/sub2api/internal/repository"
	"github.com/Wei-Shaw/sub2api/internal/service"
	"github.com/lib/pq"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestNativeGroupUpdateHonorsCallerTransactionAndOutbox(t *testing.T) {
	ctx, db := nativeMigrationTarget(t)
	client := ent.NewClient(ent.Driver(entsql.OpenDB(dialect.Postgres, db)))
	repo := repository.NewGroupRepository(client, db)
	g := service.Group{Name: "migration-update-transaction-fixture", Platform: service.PlatformComposite, RateMultiplier: 1, IsExclusive: true, Status: service.StatusActive, SubscriptionType: service.SubscriptionTypeStandard}
	require.NoError(t, repo.Create(ctx, &g))
	t.Cleanup(func() {
		_, err := db.ExecContext(context.Background(), "DELETE FROM scheduler_outbox WHERE group_id=$1", g.ID)
		require.NoError(t, err)
		_, err = db.ExecContext(context.Background(), "DELETE FROM groups WHERE id=$1 AND name=$2", g.ID, g.Name)
		require.NoError(t, err)
	})
	// Native outbox deduplicates an already pending event for the same group.
	// Remove only this fixture's creation event so UPDATE must enqueue its own.
	_, err := db.ExecContext(ctx, "DELETE FROM scheduler_outbox WHERE group_id=$1", g.ID)
	require.NoError(t, err)
	var original string
	require.NoError(t, db.QueryRowContext(ctx, "SELECT md5(to_jsonb(g)::text) FROM groups g WHERE id=$1", g.ID).Scan(&original))
	tx, err := client.Tx(ctx)
	require.NoError(t, err)
	defer tx.Rollback()
	txctx := ent.NewTxContext(ctx, tx)
	g.IsExclusive = false
	// Deliberately use the normal repository: the caller's transaction context
	// must control both the group UPDATE and the native outbox INSERT.
	require.NoError(t, repo.Update(txctx, &g))
	rows, err := tx.Client().QueryContext(txctx, "SELECT is_exclusive,(SELECT count(*) FROM scheduler_outbox WHERE group_id=$1) FROM groups WHERE id=$1", g.ID)
	require.NoError(t, err)
	require.True(t, rows.Next())
	var exclusive bool
	var events int
	require.NoError(t, rows.Scan(&exclusive, &events))
	require.NoError(t, rows.Close())
	assert.False(t, exclusive)
	assert.Equal(t, 1, events)
	require.NoError(t, tx.Rollback())
	var restored string
	require.NoError(t, db.QueryRowContext(ctx, "SELECT md5(to_jsonb(g)::text),(SELECT count(*) FROM scheduler_outbox WHERE group_id=$1) FROM groups g WHERE id=$1", g.ID).Scan(&restored, &events))
	assert.Equal(t, original, restored, "including original group timestamps")
	assert.Zero(t, events, "the update outbox event must roll back with its group change")
}

func TestNativeSignupUsesMigratedPublicDefaultsWithoutGrantHooks(t *testing.T) {
	bundlePath, mappingPath := os.Getenv("NEWAPI_ROUTING_BUNDLE_FILE"), os.Getenv("NEWAPI_ROUTING_MAPPING_FILE")
	if bundlePath == "" || mappingPath == "" {
		t.Skip("provide the private source routing fixture to verify actual migrated public defaults")
	}
	ctx, db := nativeMigrationTarget(t)
	b, err := OpenBundle(bundlePath)
	require.NoError(t, err)
	defer b.Close()
	raw, err := os.ReadFile(mappingPath)
	require.NoError(t, err)
	var m RoutingMapping
	require.NoError(t, json.Unmarshal(raw, &m))
	plan, err := PlanRouting(b, m)
	require.NoError(t, err)
	require.True(t, plan.Ready)
	routing, err := VerifyRouting(ctx, db, b, m)
	require.NoError(t, err)
	client := ent.NewClient(ent.Driver(entsql.OpenDB(dialect.Postgres, db)))
	users := repository.NewUserRepository(client, db)
	groups := repository.NewGroupRepository(client, db)
	var beforeUsers int
	require.NoError(t, db.QueryRowContext(ctx, "SELECT count(*) FROM users").Scan(&beforeUsers))
	require.Zero(t, beforeUsers)
	var userIDs []int64
	t.Cleanup(func() {
		_, err := db.ExecContext(context.Background(), "DELETE FROM users WHERE id=ANY($1) AND email=ANY($2)", pq.Array(userIDs), pq.Array([]string{"migration-signup-defaults@example.test", "migration-closed-defaults@example.test"}))
		require.NoError(t, err)
		var count int
		require.NoError(t, db.QueryRowContext(context.Background(), "SELECT count(*) FROM users").Scan(&count))
		assert.Zero(t, count)
	})
	// Signup is enabled only through a settings repository backed by an
	// uncommitted transaction. No real email, setting activation or listener.
	settingsBefore, err := repository.NewSettingRepository(client).GetAll(ctx)
	require.NoError(t, err)
	settingsTx, err := client.Tx(ctx)
	require.NoError(t, err)
	defer settingsTx.Rollback()
	settingsRepo := repository.NewSettingRepository(settingsTx.Client())
	require.NoError(t, settingsRepo.SetMultiple(ctx, map[string]string{
		service.SettingKeyRegistrationEnabled: "true", service.SettingKeyEmailVerifyEnabled: "false",
		service.SettingKeyInvitationCodeEnabled: "false", service.SettingKeyDefaultBalance: "0",
		service.SettingKeyDefaultConcurrency: "1", service.SettingKeyAuthSourceDefaultEmailGrantOnSignup: "false",
	}))
	cfg := nativeMigrationTargetConfig(t)
	auth := service.NewAuthService(client, users, nil, nil, cfg, service.NewSettingService(settingsRepo, cfg), nil, nil, nil, nil, nil, nil, nil)
	const password = "Synthetic-signup-password-42!"
	token, fresh, err := auth.Register(ctx, "migration-signup-defaults@example.test", password)
	require.NoError(t, err)
	userIDs = append(userIDs, fresh.ID)
	claims, err := auth.ValidateToken(token)
	require.NoError(t, err)
	assert.Equal(t, fresh.ID, claims.UserID)
	_, loggedIn, err := auth.Login(ctx, fresh.Email, password)
	require.NoError(t, err)
	assert.Equal(t, fresh.ID, loggedIn.ID)
	assert.False(t, fresh.RestrictPublicGroups)
	assert.Empty(t, fresh.AllowedGroups, "no signup group-grant mechanism is needed")
	assert.Zero(t, fresh.Balance)
	closed := service.User{Email: "migration-closed-defaults@example.test", PasswordHash: fresh.PasswordHash, Role: service.RoleUser, Balance: 0, Concurrency: 1, Status: service.StatusActive, RestrictPublicGroups: true}
	require.NoError(t, users.Create(ctx, &closed))
	userIDs = append(userIDs, closed.ID)
	keys := service.NewAPIKeyService(repository.NewAPIKeyRepository(client, db), users, groups, repository.NewUserSubscriptionRepository(client), repository.NewUserGroupRateRepository(db), nil, cfg)
	available, err := keys.GetAvailableGroups(ctx, fresh.ID)
	require.NoError(t, err)
	visible := map[int64]bool{}
	for _, g := range available {
		visible[g.ID] = true
	}
	gateway := service.NewGatewayService(nil, nil, nil, nil, nil, nil, repository.NewUserGroupRateRepository(db), nil, nil, nil, nil, nil, nil, nil, nil, nil, nil, nil, nil, nil, nil, nil, nil, nil, nil, nil, nil, nil)
	var publicID, privateID int64
	owned := map[int64]bool{}
	for _, g := range plan.Groups {
		id := routing.GroupIDs[g.SourceGroup]
		owned[id] = true
		assert.Equal(t, g.DefaultUserPublic, visible[id], g.SourceGroup)
		if g.DefaultUserPublic {
			publicID = id
			assert.Equal(t, g.RateMultiplier, gateway.ResolveUserGroupRateMultiplier(ctx, fresh.ID, id, g.RateMultiplier))
		} else {
			privateID = id
		}
	}
	for _, g := range available {
		if !owned[g.ID] {
			count, _, err := groups.GetAccountCount(ctx, g.ID)
			require.NoError(t, err)
			assert.Zero(t, count, "preserved native bootstrap is empty, never an extra upstream grant")
		}
	}
	require.NotZero(t, publicID)
	require.NotZero(t, privateID)
	_, err = keys.Create(ctx, fresh.ID, service.CreateAPIKeyRequest{Name: "new signup public group", GroupID: &publicID})
	require.NoError(t, err)
	_, err = keys.Create(ctx, fresh.ID, service.CreateAPIKeyRequest{Name: "new signup private group", GroupID: &privateID})
	require.ErrorIs(t, err, service.ErrGroupNotAllowed)
	closedAvailable, err := keys.GetAvailableGroups(ctx, closed.ID)
	require.NoError(t, err)
	assert.Empty(t, closedAvailable, "new public defaults do not revive revoked grants of closed migrated users")
	_, err = keys.Create(ctx, closed.ID, service.CreateAPIKeyRequest{Name: "revoked public group", GroupID: &publicID})
	require.ErrorIs(t, err, service.ErrGroupNotAllowed)
	_, err = ConfigureRoutingDefaults(ctx, db, b, m, true)
	require.ErrorContains(t, err, "before users/access/pricing")
	require.NoError(t, settingsTx.Rollback())
	settingsAfter, err := repository.NewSettingRepository(client).GetAll(ctx)
	require.NoError(t, err)
	assert.Equal(t, settingsBefore, settingsAfter, "never persist the synthetic registration/verification settings")
}
