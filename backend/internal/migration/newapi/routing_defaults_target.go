package newapi

import (
	"bytes"
	"context"
	"crypto/sha256"
	"database/sql"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"strconv"

	"entgo.io/ent/dialect"
	entsql "entgo.io/ent/dialect/sql"
	"github.com/Wei-Shaw/sub2api/ent"
	dbgroup "github.com/Wei-Shaw/sub2api/ent/group"
	"github.com/Wei-Shaw/sub2api/internal/repository"
	"github.com/Wei-Shaw/sub2api/internal/service"
)

// PrepareRoutingDefaults captures the complete existing group rows. It reuses
// RoutingMapping, not a second source of signup policy or runtime configuration.
func PrepareRoutingDefaults(ctx context.Context, db *sql.DB, b Bundle, m RoutingMapping) (*RoutingMapping, error) {
	p, err := PlanRouting(b, m)
	if err != nil {
		return nil, err
	}
	if !p.Ready {
		return nil, errors.New("cannot prepare unresolved routing defaults; run plan-routing first")
	}
	client := ent.NewClient(ent.Driver(entsql.OpenDB(dialect.Postgres, db)))
	tx, err := client.BeginTx(ctx, &sql.TxOptions{Isolation: sql.LevelRepeatableRead, ReadOnly: true})
	if err != nil {
		return nil, err
	}
	defer func() { _ = tx.Rollback() }()
	_, hash, err := routingDefaultsSnapshot(ctx, tx.Client(), db, p)
	if err != nil {
		return nil, err
	}
	m.ExpectedCurrentDefaultsSHA256 = hash
	return &m, nil
}

// ConfigureRoutingDefaults changes migration-owned visibility/RPM and the native
// signup RPM default in one transaction. It is
// pre-activation work: no users/keys/rates/pricing bindings or enabled accounts.
// Native GroupRepository owns the updates and their scheduler outbox events.
func ConfigureRoutingDefaults(ctx context.Context, db *sql.DB, b Bundle, m RoutingMapping, commit bool) (*RoutingReceipt, error) {
	p, err := PlanRouting(b, m)
	if err != nil {
		return nil, err
	}
	if !p.Ready {
		return nil, errors.New("cannot configure unresolved routing defaults; run plan-routing first")
	}
	baseline, err := hex.DecodeString(m.ExpectedCurrentDefaultsSHA256)
	if err != nil || len(baseline) != sha256.Size {
		return nil, errors.New("prepare-routing-defaults must capture the actual native baseline before configuration")
	}
	client := ent.NewClient(ent.Driver(entsql.OpenDB(dialect.Postgres, db)))
	tx, err := client.BeginTx(ctx, &sql.TxOptions{Isolation: sql.LevelSerializable})
	if err != nil {
		return nil, err
	}
	defer func() { _ = tx.Rollback() }()
	ctx = ent.NewTxContext(ctx, tx)
	c := tx.Client()
	if _, err := c.ExecContext(ctx, "LOCK TABLE groups, accounts, account_groups, composite_model_routes, users, api_keys, user_group_rate_multipliers, channel_groups IN SHARE ROW EXCLUSIVE MODE"); err != nil {
		return nil, err
	}
	var blocked bool
	rows, err := c.QueryContext(ctx, `SELECT EXISTS(SELECT 1 FROM users) OR EXISTS(SELECT 1 FROM api_keys) OR EXISTS(SELECT 1 FROM user_group_rate_multipliers) OR EXISTS(SELECT 1 FROM channel_groups) OR EXISTS(SELECT 1 FROM accounts WHERE status <> 'disabled' OR schedulable)`)
	if err != nil {
		return nil, err
	}
	if !rows.Next() {
		_ = rows.Close()
		return nil, errors.New("cannot read routing default configuration preconditions")
	}
	err = rows.Scan(&blocked)
	_ = rows.Close()
	if err != nil {
		return nil, err
	}
	if blocked {
		return nil, errors.New("configure routing defaults before users/access/pricing or account activation; refusing a live authorization change")
	}
	if _, err := c.ExecContext(ctx, "LOCK TABLE settings IN SHARE ROW EXCLUSIVE MODE"); err != nil {
		return nil, err
	}
	groups, hash, err := routingDefaultsSnapshot(ctx, c, db, p)
	if err != nil {
		return nil, err
	}
	signupRPM, err := routingSignupRPM(ctx, c)
	if err != nil {
		return nil, err
	}
	changed := signupRPM != p.SignupRPMLimit
	for _, g := range p.Groups {
		changed = changed || groups[g.SourceGroup].IsExclusive != g.Native.IsExclusive || groups[g.SourceGroup].RPMLimit != g.RPMLimit
	}
	if !changed {
		return verifyRouting(ctx, c, db, p)
	}
	if hash != m.ExpectedCurrentDefaultsSHA256 {
		return nil, errors.New("native routing groups changed after default baseline preparation; refusing replacement")
	}
	repo := repository.NewGroupRepository(c, db)
	for _, g := range p.Groups {
		native := groups[g.SourceGroup]
		if native.IsExclusive == g.Native.IsExclusive && native.RPMLimit == g.RPMLimit {
			continue
		}
		before, err := c.Group.Get(ctx, native.ID)
		if err != nil {
			return nil, err
		}
		native.IsExclusive = g.Native.IsExclusive
		native.RPMLimit = g.RPMLimit
		if err := repo.Update(ctx, native); err != nil {
			return nil, err
		}
		after, err := c.Group.Get(ctx, native.ID)
		if err != nil {
			return nil, err
		}
		before.IsExclusive, before.RpmLimit, before.UpdatedAt = after.IsExclusive, after.RpmLimit, after.UpdatedAt
		beforeJSON, err := json.Marshal(before)
		if err != nil {
			return nil, err
		}
		afterJSON, err := json.Marshal(after)
		if err != nil {
			return nil, err
		}
		if !bytes.Equal(beforeJSON, afterJSON) {
			return nil, errors.New("native routing defaults update changed unrelated group fields; entire configuration rolled back")
		}
	}
	if err := configureRoutingSignupRPM(ctx, c, p); err != nil {
		return nil, err
	}
	receipt, err := verifyRouting(ctx, c, db, p)
	if err != nil {
		return nil, err
	}
	if commit {
		if err := tx.Commit(); err != nil {
			return nil, err
		}
		receipt.Committed = true
	}
	return receipt, nil
}

func routingDefaultsSnapshot(ctx context.Context, c *ent.Client, db *sql.DB, p *RoutingPlan) (map[string]*service.Group, string, error) {
	repo := repository.NewGroupRepository(c, db)
	groups := map[string]*service.Group{}
	ids := map[string]int64{}
	states := map[string]json.RawMessage{}
	for _, g := range p.Groups {
		row, err := c.Group.Query().Where(dbgroup.NameEQ(g.Native.Name)).Only(ctx)
		if err != nil {
			return nil, "", err
		}
		native, err := repo.GetByIDLite(ctx, row.ID)
		if err != nil {
			return nil, "", err
		}
		if !routingGroupMatches(native, g) {
			return nil, "", fmt.Errorf("native routing base policy mismatch for %q; default configuration does not repair other fields", g.SourceGroup)
		}
		groups[g.SourceGroup] = native
		ids[g.SourceGroup] = native.ID
		data, err := json.Marshal(row)
		if err != nil {
			return nil, "", err
		}
		states[g.SourceGroup] = data
	}
	if err := verifyRoutingDefaultExposure(ctx, c, ids); err != nil {
		return nil, "", err
	}
	rpmSetting, err := repository.NewSettingRepository(c).Get(ctx, service.SettingKeyDefaultUserRPMLimit)
	if err != nil && !errors.Is(err, service.ErrSettingNotFound) {
		return nil, "", err
	}
	raw, err := json.Marshal(struct {
		Groups    map[string]json.RawMessage `json:"groups"`
		SignupRPM *service.Setting           `json:"signup_rpm"`
	}{states, rpmSetting})
	if err != nil {
		return nil, "", err
	}
	hash := sha256.Sum256(raw)
	return groups, hex.EncodeToString(hash[:]), nil
}

func routingSignupRPM(ctx context.Context, c *ent.Client) (int, error) {
	repo := repository.NewSettingRepository(c)
	raw, err := repo.GetValue(ctx, service.SettingKeyDefaultUserRPMLimit)
	if errors.Is(err, service.ErrSettingNotFound) {
		return 0, nil
	}
	if err != nil {
		return 0, err
	}
	rpm, err := strconv.ParseInt(raw, 10, 32)
	if err != nil || rpm < 0 {
		return 0, errors.New("native signup RPM default is invalid; resolve its owner before routing configuration")
	}
	reader := service.NewSettingService(repo, nil)
	if reader.GetDefaultUserRPMLimit(ctx) != int(rpm) {
		return 0, errors.New("native signup RPM reader differs from stored default")
	}
	return int(rpm), nil
}

func configureRoutingSignupRPM(ctx context.Context, c *ent.Client, p *RoutingPlan) error {
	current, err := routingSignupRPM(ctx, c)
	if err != nil || current == p.SignupRPMLimit {
		return err
	}
	return repository.NewSettingRepository(c).Set(ctx, service.SettingKeyDefaultUserRPMLimit, strconv.Itoa(p.SignupRPMLimit))
}
