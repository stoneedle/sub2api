//go:build integration

package newapi

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"net/http/httptest"
	"os"
	"sync/atomic"
	"testing"
	"time"

	"entgo.io/ent/dialect"
	entsql "entgo.io/ent/dialect/sql"
	"github.com/Wei-Shaw/sub2api/ent"
	"github.com/Wei-Shaw/sub2api/internal/pkg/response"
	"github.com/Wei-Shaw/sub2api/internal/repository"
	"github.com/Wei-Shaw/sub2api/internal/server/middleware"
	"github.com/Wei-Shaw/sub2api/internal/service"
	"github.com/gin-gonic/gin"
	"github.com/lib/pq"
	"github.com/redis/go-redis/v9"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestNativeRoutingRPMDefaultsAreAtomicAndReachSignupWithoutHooks(t *testing.T) {
	bundlePath, mappingPath := os.Getenv("NEWAPI_ROUTING_BUNDLE_FILE"), os.Getenv("NEWAPI_ROUTING_MAPPING_FILE")
	if bundlePath == "" || mappingPath == "" {
		t.Skip("provide the existing private development routing fixture")
	}
	ctx, db := nativeMigrationTarget(t)
	b, err := OpenBundle(bundlePath)
	require.NoError(t, err)
	defer b.Close()
	raw, err := os.ReadFile(mappingPath)
	require.NoError(t, err)
	var m RoutingMapping
	require.NoError(t, json.Unmarshal(raw, &m))
	original, err := PlanRouting(b, m)
	require.NoError(t, err)
	var publicGroup string
	for _, g := range original.Groups {
		if g.DefaultUserPublic {
			publicGroup = g.SourceGroup
			break
		}
	}
	require.NotEmpty(t, publicGroup)
	groupOverrides, err := json.Marshal(map[string][2]int{publicGroup: {0, 2}})
	require.NoError(t, err)
	b = withRequestLimitOptions(t, b, map[string]string{"ModelRequestRateLimitEnabled": "true", "ModelRequestRateLimitSuccessCount": "3", "ModelRequestRateLimitGroup": string(groupOverrides)})
	m.BundleSHA256, err = b.Fingerprint()
	require.NoError(t, err)
	plan, err := PlanRouting(b, m)
	require.NoError(t, err)
	require.True(t, plan.Ready)
	require.Equal(t, 3, plan.SignupRPMLimit)
	c := ent.NewClient(ent.Driver(entsql.OpenDB(dialect.Postgres, db)))
	settings := repository.NewSettingRepository(c)
	settingBefore, err := settings.Get(ctx, service.SettingKeyDefaultUserRPMLimit)
	if !errors.Is(err, service.ErrSettingNotFound) {
		require.NoError(t, err)
	}
	rowsBefore, err := c.Group.Query().All(ctx)
	require.NoError(t, err)
	var ownedGroups, fixtureUsers []int64
	beforeEvents := []int64{}
	for _, row := range rowsBefore {
		for _, g := range original.Groups {
			if row.Name == g.Native.Name {
				ownedGroups = append(ownedGroups, row.ID)
			}
		}
	}
	outbox, err := db.QueryContext(ctx, "SELECT id FROM scheduler_outbox")
	require.NoError(t, err)
	for outbox.Next() {
		var id int64
		require.NoError(t, outbox.Scan(&id))
		beforeEvents = append(beforeEvents, id)
	}
	require.NoError(t, outbox.Close())
	_, beforeHash, err := routingDefaultsSnapshot(ctx, c, db, plan)
	require.NoError(t, err)
	var outboxBefore string
	require.NoError(t, db.QueryRowContext(ctx, "SELECT COALESCE(md5(jsonb_agg(to_jsonb(o) ORDER BY id)::text),'empty') FROM scheduler_outbox o").Scan(&outboxBefore))
	t.Cleanup(func() {
		ctx := context.Background()
		_, err := db.ExecContext(ctx, "DELETE FROM users WHERE id=ANY($1) AND email=$2", pq.Array(fixtureUsers), "migration-request-rpm-signup@example.test")
		require.NoError(t, err)
		for _, row := range rowsBefore {
			if !containsID(ownedGroups, row.ID) {
				continue
			}
			_, err := db.ExecContext(ctx, "UPDATE groups SET rpm_limit=$1,is_exclusive=$2,updated_at=$3 WHERE id=$4 AND name=$5", row.RpmLimit, row.IsExclusive, row.UpdatedAt, row.ID, row.Name)
			require.NoError(t, err)
		}
		if settingBefore == nil {
			require.NoError(t, settings.Delete(ctx, service.SettingKeyDefaultUserRPMLimit))
		} else {
			_, err := db.ExecContext(ctx, "UPDATE settings SET value=$1,updated_at=$2 WHERE id=$3 AND key=$4", settingBefore.Value, settingBefore.UpdatedAt, settingBefore.ID, settingBefore.Key)
			require.NoError(t, err)
		}
		_, err = db.ExecContext(ctx, "DELETE FROM scheduler_outbox WHERE id<>ALL($1) AND group_id=ANY($2)", pq.Array(beforeEvents), pq.Array(ownedGroups))
		require.NoError(t, err)
		_, restored, err := routingDefaultsSnapshot(ctx, c, db, plan)
		require.NoError(t, err)
		assert.Equal(t, beforeHash, restored, "restore complete group rows and the original setting timestamp")
		var events string
		require.NoError(t, db.QueryRowContext(ctx, "SELECT COALESCE(md5(jsonb_agg(to_jsonb(o) ORDER BY id)::text),'empty') FROM scheduler_outbox o").Scan(&events))
		assert.Equal(t, outboxBefore, events, "never erase existing legitimate outbox events")
	})
	prepared, err := PrepareRoutingDefaults(ctx, db, b, m)
	require.NoError(t, err)
	checked, err := ConfigureRoutingDefaults(ctx, db, b, *prepared, false)
	require.NoError(t, err)
	assert.False(t, checked.Committed)
	_, afterCheck, err := routingDefaultsSnapshot(ctx, c, db, plan)
	require.NoError(t, err)
	assert.Equal(t, beforeHash, afterCheck)
	bad := *prepared
	bad.OpenAIResponsesModes = map[int64]string{}
	for id, mode := range prepared.OpenAIResponsesModes {
		bad.OpenAIResponsesModes[id] = mode
	}
	for id := range bad.OpenAIResponsesModes {
		bad.OpenAIResponsesModes[id] = "force_responses"
		break
	}
	_, err = ConfigureRoutingDefaults(ctx, db, b, bad, true)
	require.ErrorContains(t, err, "protocol/model-filter")
	_, afterFailure, err := routingDefaultsSnapshot(ctx, c, db, plan)
	require.NoError(t, err)
	assert.Equal(t, beforeHash, afterFailure, "late native verification rolls back group caps AND signup default")
	var events string
	require.NoError(t, db.QueryRowContext(ctx, "SELECT COALESCE(md5(jsonb_agg(to_jsonb(o) ORDER BY id)::text),'empty') FROM scheduler_outbox o").Scan(&events))
	assert.Equal(t, outboxBefore, events)
	// The baseline includes settings, not just groups.
	require.NoError(t, settings.Set(ctx, service.SettingKeyDefaultUserRPMLimit, "1"))
	_, err = ConfigureRoutingDefaults(ctx, db, b, *prepared, true)
	require.ErrorContains(t, err, "baseline preparation")
	if settingBefore == nil {
		require.NoError(t, settings.Delete(ctx, service.SettingKeyDefaultUserRPMLimit))
	} else {
		_, err = db.ExecContext(ctx, "UPDATE settings SET value=$1,updated_at=$2 WHERE id=$3", settingBefore.Value, settingBefore.UpdatedAt, settingBefore.ID)
		require.NoError(t, err)
	}
	committed, err := ConfigureRoutingDefaults(ctx, db, b, *prepared, true)
	require.NoError(t, err)
	assert.True(t, committed.Committed)
	assert.Equal(t, 3, committed.SignupRPMLimit)
	assert.Equal(t, 2, committed.GroupRPMLimits[publicGroup])
	_, err = VerifyRouting(ctx, db, b, *prepared)
	require.NoError(t, err)
	repeated, err := ConfigureRoutingDefaults(ctx, db, b, *prepared, true)
	require.NoError(t, err)
	assert.False(t, repeated.Committed)
	// Native signup's existing default RPM reader owns future users; no hook.
	settingsTx, err := c.Tx(ctx)
	require.NoError(t, err)
	defer settingsTx.Rollback()
	txRepo := repository.NewSettingRepository(settingsTx.Client())
	require.NoError(t, txRepo.SetMultiple(ctx, map[string]string{service.SettingKeyRegistrationEnabled: "true", service.SettingKeyEmailVerifyEnabled: "false", service.SettingKeyInvitationCodeEnabled: "false", service.SettingKeyDefaultBalance: "0", service.SettingKeyAuthSourceDefaultEmailGrantOnSignup: "false"}))
	cfg := nativeMigrationTargetConfig(t)
	userRepo := repository.NewUserRepository(c, db)
	auth := service.NewAuthService(c, userRepo, nil, nil, cfg, service.NewSettingService(txRepo, cfg), nil, nil, nil, nil, nil, nil, nil)
	_, fresh, err := auth.Register(ctx, "migration-request-rpm-signup@example.test", "Fictional-request-cap-42!")
	require.NoError(t, err)
	fixtureUsers = append(fixtureUsers, fresh.ID)
	assert.Equal(t, 3, fresh.RPMLimit)
	assert.Empty(t, fresh.AllowedGroups)
	assert.False(t, fresh.RestrictPublicGroups)
	assert.Zero(t, fresh.Balance)
	require.NoError(t, settingsTx.Rollback())
	_, err = ConfigureRoutingDefaults(ctx, db, b, *prepared, false)
	require.ErrorContains(t, err, "before users/access/pricing")
}

// Only Redis TIME replies are controlled to make minute rollover deterministic.
// The native cache, real Redis INCR/EXPIRE, PG users/groups/keys and HTTP auth /
// billing eligibility are unchanged; no fake Redis server or upstream is started.
type requestLimitClock struct {
	unix atomic.Int64
	fail atomic.Bool
}

func (*requestLimitClock) DialHook(next redis.DialHook) redis.DialHook { return next }
func (*requestLimitClock) ProcessPipelineHook(next redis.ProcessPipelineHook) redis.ProcessPipelineHook {
	return next
}
func (h *requestLimitClock) ProcessHook(next redis.ProcessHook) redis.ProcessHook {
	return func(ctx context.Context, cmd redis.Cmder) error {
		if cmd.Name() == "time" {
			if h.fail.Load() {
				return errors.New("synthetic Redis TIME unavailable")
			}
			cmd.(*redis.TimeCmd).SetVal(time.Unix(h.unix.Load(), 0))
			return nil
		}
		return next(ctx, cmd)
	}
}

func verifyNativeAccessRequestRPM(t *testing.T, ctx context.Context, db *sql.DB, m AccessMapping) {
	t.Helper()
	cfg := nativeMigrationTargetConfig(t)
	client := ent.NewClient(ent.Driver(entsql.OpenDB(dialect.Postgres, db)))
	users, keys, groups := repository.NewUserRepository(client, db), repository.NewAPIKeyRepository(client, db), repository.NewGroupRepository(client, db)
	rates := repository.NewUserGroupRateRepository(db)
	rdb := repository.InitRedis(cfg)
	clock := &requestLimitClock{}
	clock.unix.Store(time.Now().Unix() / 60 * 60)
	rdb.AddHook(clock)
	cache := repository.NewBillingCache(rdb)
	bill := service.NewBillingCacheService(cache, users, nil, keys, repository.NewUserRPMCache(rdb), rates, cfg, nil)
	t.Cleanup(func() {
		bill.Stop()
		cleanup := context.Background()
		for _, uid := range m.UserIDs {
			require.NoError(t, cache.InvalidateUserBalance(cleanup, uid))
			// Remove only this fixture's actual native counter keys.
			for _, pattern := range []string{fmt.Sprintf("rpm:u:%d:*", uid), fmt.Sprintf("rpm:ug:%d:*", uid)} {
				iter := rdb.Scan(cleanup, 0, pattern, 100).Iterator()
				var owned []string
				for iter.Next(cleanup) {
					owned = append(owned, iter.Val())
				}
				require.NoError(t, iter.Err())
				if len(owned) > 0 {
					require.NoError(t, rdb.Del(cleanup, owned...).Err())
				}
			}
		}
		require.NoError(t, rdb.Close())
	})
	keyService := service.NewAPIKeyService(keys, users, groups, nil, rates, nil, cfg)
	auth := middleware.NewAPIKeyAuthMiddleware(keyService, nil, cfg)
	router := gin.New()
	router.POST("/v1/request-limit-fixture", gin.HandlerFunc(auth), func(c *gin.Context) {
		key, ok := middleware.GetAPIKeyFromContext(c)
		if !ok {
			c.Status(500)
			return
		}
		if err := bill.CheckBillingEligibility(c.Request.Context(), key.User, key, key.Group, nil, service.PlatformOpenAI); err != nil {
			response.ErrorFrom(c, err)
			return
		}
		if c.GetHeader("X-Fixture-Failure") == "true" {
			c.Status(400)
			return
		}
		c.Status(204)
	})
	request := func(key string, fail bool, want int) {
		t.Helper()
		r := httptest.NewRequest("POST", "/v1/request-limit-fixture", nil)
		r.RemoteAddr = "192.0.2.8:3210"
		r.Header.Set("Authorization", "Bearer "+key)
		if fail {
			r.Header.Set("X-Fixture-Failure", "true")
		}
		w := httptest.NewRecorder()
		router.ServeHTTP(w, r)
		require.Equal(t, want, w.Code, w.Body.String())
	}
	request("sk-contract-key-one", true, 400)
	request("sk-contract-key-one", false, 204)
	request("sk-contract-key-one", false, 429) // group cap 2, including the admitted 400
	request("sk-contract-key-two", false, 204) // restricted scope inherits VIP cap 4
	request("sk-contract-key-two", false, 204)
	request("sk-contract-key-ten", false, 429) // another group cannot bypass shared user cap 4
	clock.unix.Add(60)
	request("sk-contract-key-one", false, 204) // native fixed-minute reset, no sleeps
	clock.fail.Store(true)
	request("sk-contract-key-one", false, 204) // native fail-open is explicit, not source equivalence
	actual, err := users.GetByID(ctx, m.UserIDs[1])
	require.NoError(t, err)
	assert.Equal(t, 4, actual.RPMLimit)
}
