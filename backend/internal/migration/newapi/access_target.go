package newapi

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"reflect"
	"sort"
	"strconv"
	"strings"
	"time"

	"entgo.io/ent/dialect"
	entsql "entgo.io/ent/dialect/sql"
	"github.com/Wei-Shaw/sub2api/ent"
	dbgroup "github.com/Wei-Shaw/sub2api/ent/group"
	"github.com/Wei-Shaw/sub2api/ent/schema/mixins"
	"github.com/Wei-Shaw/sub2api/internal/repository"
	"github.com/Wei-Shaw/sub2api/internal/service"
	"github.com/shopspring/decimal"
)

type AccessReceipt struct {
	BundleSHA256  string           `json:"bundle_sha256"`
	KeyIDs        map[int64]int64  `json:"source_to_target_key_ids"`
	ScopeGroupIDs map[int64]int64  `json:"source_key_to_scope_group_ids"`
	ScopeBaseIDs  map[int64]int64  `json:"scope_group_to_base_group_ids"`
	UserRPMLimits map[int64]int    `json:"source_user_to_native_rpm_limits"`
	ArchivedKeys  map[int64]string `json:"archived_keys"`
	Verified      bool             `json:"verified"`
	Committed     bool             `json:"committed_by_this_operation"`
}

// ImportAccess runs after offline user/wallet and routing import, before price
// binding or service activation. Grants, rates, scoped native groups, copied
// routing/bindings and keys share ONE serializable native transaction.
func ImportAccess(ctx context.Context, db *sql.DB, b Bundle, m AccessMapping, commit bool) (*AccessReceipt, error) {
	p, err := PlanAccess(b, m)
	if err != nil {
		return nil, err
	}
	if !p.Ready {
		return nil, errors.New("access mapping has unresolved findings; run plan-access first")
	}
	client := ent.NewClient(ent.Driver(entsql.OpenDB(dialect.Postgres, db)))
	tx, err := client.BeginTx(ctx, &sql.TxOptions{Isolation: sql.LevelSerializable})
	if err != nil {
		return nil, err
	}
	defer func() { _ = tx.Rollback() }()
	ctx = ent.NewTxContext(ctx, tx)
	c := tx.Client()
	if _, err = c.ExecContext(ctx, "LOCK TABLE users, api_keys, groups, user_group_rate_multipliers IN SHARE ROW EXCLUSIVE MODE"); err != nil {
		return nil, err
	}
	if n, err := c.APIKey.Query().Count(mixins.SkipSoftDelete(ctx)); err != nil {
		return nil, err
	} else if n != 0 {
		return nil, errors.New("native keys are not empty; refusing duplicate import or quota reset")
	}
	bases, err := accessBases(ctx, c, db, m, p)
	if err != nil {
		return nil, err
	}
	for _, base := range bases {
		id, err := accessPriceChannel(ctx, c, base.ID)
		if err != nil {
			return nil, err
		}
		if id != 0 {
			return nil, errors.New("import access before binding price channels; later pricing must include scoped groups from its receipt")
		}
	}
	users := repository.NewUserRepository(c, db)
	rates := repository.NewUserGroupRateRepository(db)
	groups := repository.NewAdminGroupRepository(c, db)
	keys := repository.NewAPIKeyRepository(c, db)
	routes := repository.NewCompositeModelRouteRepository(c)
	allowed := map[int64][]int64{}
	overrides := map[int64]map[int64]*float64{}
	for _, u := range p.Users {
		native, err := accessOwner(ctx, c, u, m, b)
		if err != nil {
			return nil, err
		}
		if native.RPMLimit != 0 {
			return nil, errors.New("native user already has a request limit; refusing access takeover")
		}
		if err := accessRPMOverridesAbsent(ctx, c, u.TargetID); err != nil {
			return nil, err
		}
		if len(native.AllowedGroups) != 0 {
			return nil, errors.New("user already has native group grants; refusing to merge or overwrite access")
		}
		current, err := rates.GetByUserID(ctx, u.TargetID)
		if err != nil {
			return nil, err
		}
		if len(current) != 0 {
			return nil, errors.New("user already has native rate overrides; refusing to overwrite")
		}
		allowed[u.SourceID] = []int64{}
		overrides[u.SourceID] = map[int64]*float64{}
		for _, g := range u.Groups {
			allowed[u.SourceID] = append(allowed[u.SourceID], m.GroupIDs[g])
			if r, ok := u.Rates[g]; ok {
				value := r
				overrides[u.SourceID][m.GroupIDs[g]] = &value
			}
		}
	}
	for _, k := range p.Keys {
		if k.Action == "archive" {
			continue
		}
		native := k.Native
		if k.Restricted {
			scope, err := accessScope(bases[k.Group], k)
			if err != nil {
				return nil, err
			}
			if n, err := c.Group.Query().Where(dbgroup.NameEQ(scope.Name)).Count(mixins.SkipSoftDelete(ctx)); err != nil {
				return nil, err
			} else if n != 0 {
				return nil, errors.New("scoped migration group already exists; refusing duplicate import")
			}
			if err = groups.CreateFromSource(ctx, &scope, m.GroupIDs[k.Group]); err != nil {
				return nil, err
			}
			existing, err := routes.ListByGroup(ctx, m.GroupIDs[k.Group], true)
			if err != nil {
				return nil, err
			}
			for _, r := range existing {
				if !containsString(scope.ModelAllowlist.Models, r.PublicModel) {
					continue
				}
				r.ID = 0
				r.GroupID = scope.ID
				if err = routes.Create(ctx, &r); err != nil {
					return nil, err
				}
			}
			native.GroupID = &scope.ID
			if containsID(allowed[k.SourceUserID], m.GroupIDs[k.Group]) {
				allowed[k.SourceUserID] = append(allowed[k.SourceUserID], scope.ID)
				if rate, ok := overrides[k.SourceUserID][m.GroupIDs[k.Group]]; ok {
					overrides[k.SourceUserID][scope.ID] = rate
				}
			}
		}
		if err = keys.Create(ctx, &native); err != nil {
			return nil, fmt.Errorf("create native source key %d: %w", k.SourceID, err)
		}
		if _, err = c.ExecContext(ctx, `UPDATE api_keys SET created_at=$1, updated_at=$1 WHERE id=$2`, k.Native.CreatedAt, native.ID); err != nil {
			return nil, err
		}
	}
	for _, u := range p.Users {
		native := service.User{ID: u.TargetID, AllowedGroups: allowed[u.SourceID], RestrictPublicGroups: true, RPMLimit: u.RPMLimit}
		if err = users.Update(ctx, &native, service.UserUpdateFields{AllowedGroups: true, RestrictPublicGroups: true, RPMLimit: true}); err != nil {
			return nil, err
		}
		if err = rates.SyncUserGroupRates(ctx, u.TargetID, overrides[u.SourceID]); err != nil {
			return nil, err
		}
	}
	receipt, err := verifyAccess(ctx, c, db, b, m, p)
	if err != nil {
		return nil, err
	}
	if commit {
		if err = tx.Commit(); err != nil {
			return nil, err
		}
		receipt.Committed = true
	}
	return receipt, nil
}

func VerifyAccess(ctx context.Context, db *sql.DB, b Bundle, m AccessMapping) (*AccessReceipt, error) {
	p, err := PlanAccess(b, m)
	if err != nil {
		return nil, err
	}
	if !p.Ready {
		return nil, errors.New("cannot verify unresolved access mapping")
	}
	client := ent.NewClient(ent.Driver(entsql.OpenDB(dialect.Postgres, db)))
	tx, err := client.BeginTx(ctx, &sql.TxOptions{Isolation: sql.LevelRepeatableRead, ReadOnly: true})
	if err != nil {
		return nil, err
	}
	defer func() { _ = tx.Rollback() }()
	return verifyAccess(ent.NewTxContext(ctx, tx), tx.Client(), db, b, m, p)
}

func accessBases(ctx context.Context, c *ent.Client, db *sql.DB, m AccessMapping, p *AccessPlan) (map[string]*service.Group, error) {
	groups := repository.NewGroupRepository(c, db)
	out := map[string]*service.Group{}
	for name, id := range m.GroupIDs {
		g, err := groups.GetByIDLite(ctx, id)
		if err != nil {
			return nil, err
		}
		if g.Name != "New API / "+name || g.Platform != service.PlatformComposite || !g.ModelAllowlist.Enabled || g.RPMLimit != p.GroupRPMLimits[name] {
			return nil, errors.New("routing receipt does not reference the expected native Composite group")
		}
		out[name] = g
	}
	return out, nil
}

func accessOwner(ctx context.Context, c *ent.Client, u PlannedAccessUser, m AccessMapping, b Bundle) (*service.User, error) {
	native, err := repository.NewUserRepository(c, nil).GetByID(ctx, u.TargetID)
	if err != nil {
		return nil, fmt.Errorf("resolve source user %d through native receipt: %w", u.SourceID, err)
	}
	expectedStatus := service.StatusActive
	if u.Source.Status != 1 {
		expectedStatus = service.StatusDisabled
	}
	if native.Username != u.Source.Username || native.PasswordHash != u.Source.Password || native.Status != expectedStatus || !native.RestrictPublicGroups || (native.Role == service.RoleAdmin && u.Source.Role != 100) {
		return nil, fmt.Errorf("native ownership/permission mismatch for source user %d", u.SourceID)
	}
	perCNY, err := strconv.ParseInt(b.Inventory.MonetaryOptions["QuotaPerUnit"], 10, 64)
	if err != nil {
		return nil, err
	}
	balance, err := targetAmount(u.Source.Quota, perCNY)
	if err != nil {
		return nil, err
	}
	if !decimal.NewFromFloat(native.Balance).Equal(balance) {
		return nil, errors.New("access CNY wallet amount differs from the imported user wallet; this is an offline pre-activation operation")
	}
	return native, nil
}

func accessScope(base *service.Group, k PlannedKey) (service.Group, error) {
	scope := *base
	scope.ID = 0
	// A base may be public for future signups; a key's restricted derivative
	// must never inherit that public visibility.
	scope.IsExclusive = true
	scope.Name = fmt.Sprintf("New API / key %d", k.SourceID)
	scope.Description = "Native model-restricted scope for a migrated New API key"
	limits := map[string]bool{}
	for _, s := range k.Models {
		limits[s] = true
	}
	models := []string{}
	for _, model := range base.ModelAllowlist.Models {
		if limits[sourceAdmissionModel(model)] {
			if strings.ContainsAny(model, "*?") {
				return service.Group{}, errors.New("source model pattern needs explicit native scope mapping; refusing wildcard permission expansion")
			}
			models = append(models, model)
		}
	}
	sort.Strings(models)
	scope.ModelAllowlist = service.GroupModelAllowlist{Enabled: true, Models: models}
	if len(models) == 0 {
		scope.Status = service.StatusDisabled
		scope.ModelAllowlist.Enabled = false // valid native disabled group, not an invalid enabled empty allowlist
	} else {
		for _, model := range base.ModelAllowlist.Models {
			if scope.ModelAllowlist.Allows(model) && !limits[sourceAdmissionModel(model)] {
				return service.Group{}, errors.New("native equivalent-model rules would admit a source-forbidden model; explicit scope policy required")
			}
		}
	}
	return scope, nil
}

func verifyAccess(ctx context.Context, c *ent.Client, db *sql.DB, b Bundle, m AccessMapping, p *AccessPlan) (*AccessReceipt, error) {
	bases, err := accessBases(ctx, c, db, m, p)
	if err != nil {
		return nil, err
	}
	r := &AccessReceipt{BundleSHA256: p.BundleSHA256, KeyIDs: map[int64]int64{}, ScopeGroupIDs: map[int64]int64{}, ScopeBaseIDs: map[int64]int64{}, UserRPMLimits: map[int64]int{}, ArchivedKeys: map[int64]string{}}
	keys := repository.NewAPIKeyRepository(c, db)
	groups := repository.NewGroupRepository(c, db)
	routes := repository.NewCompositeModelRouteRepository(c)
	rates := repository.NewUserGroupRateRepository(db)
	allowed := map[int64][]int64{}
	expectedRates := map[int64]map[int64]float64{}
	for _, u := range p.Users {
		allowed[u.SourceID] = []int64{}
		expectedRates[u.SourceID] = map[int64]float64{}
		for _, g := range u.Groups {
			allowed[u.SourceID] = append(allowed[u.SourceID], m.GroupIDs[g])
			if rate, ok := u.Rates[g]; ok {
				expectedRates[u.SourceID][m.GroupIDs[g]] = rate
			}
		}
	}
	for _, k := range p.Keys {
		if k.Action == "archive" {
			r.ArchivedKeys[k.SourceID] = k.ArchiveReason
			continue
		}
		actual, err := keys.GetByKey(ctx, k.Native.Key)
		if err != nil {
			return nil, fmt.Errorf("read imported source key %d: %w", k.SourceID, err)
		}
		n := k.Native
		if actual.UserID != n.UserID || actual.Name != n.Name || actual.Status != n.Status || actual.Quota != n.Quota || actual.QuotaUsed != n.QuotaUsed || !sameOptionalTime(actual.ExpiresAt, n.ExpiresAt) || !actual.CreatedAt.Equal(n.CreatedAt) || !sameStrings(actual.IPWhitelist, n.IPWhitelist) || len(actual.IPBlacklist) != 0 || actual.HasRateLimits() {
			return nil, fmt.Errorf("native key ownership/status/expiry/IP/quota mismatch for source key %d", k.SourceID)
		}
		if n.LastUsedAt != nil && (actual.LastUsedAt == nil || actual.LastUsedAt.Before(*n.LastUsedAt)) {
			return nil, errors.New("native last-use timestamp regressed from the source")
		}
		expectedGroup := m.GroupIDs[k.Group]
		if k.Restricted {
			expected, err := accessScope(bases[k.Group], k)
			if err != nil {
				return nil, err
			}
			if actual.GroupID == nil {
				return nil, errors.New("restricted key has no native group")
			}
			scope, err := groups.GetByIDLite(ctx, *actual.GroupID)
			if err != nil {
				return nil, err
			}
			expectedGroup = scope.ID
			if scope.Name != expected.Name || scope.Platform != expected.Platform || scope.Status != expected.Status || !scope.IsExclusive || scope.RateMultiplier != expected.RateMultiplier || scope.RPMLimit != expected.RPMLimit || scope.ModelAllowlist.Enabled != expected.ModelAllowlist.Enabled || !sameStrings(scope.ModelAllowlist.Models, expected.ModelAllowlist.Models) {
				return nil, fmt.Errorf("native scoped model permission or rate differs for source key %d", k.SourceID)
			}
			baseRoutes, err := routes.ListByGroup(ctx, m.GroupIDs[k.Group], true)
			if err != nil {
				return nil, err
			}
			actualRoutes, err := routes.ListByGroup(ctx, scope.ID, true)
			if err != nil {
				return nil, err
			}
			want := map[string]service.CompositeModelRoute{}
			for _, v := range baseRoutes {
				if containsString(expected.ModelAllowlist.Models, v.PublicModel) {
					v.ID = 0
					v.GroupID = 0
					v.CreatedAt = time.Time{}
					v.UpdatedAt = time.Time{}
					want[v.PublicModel] = v
				}
			}
			got := map[string]service.CompositeModelRoute{}
			for _, v := range actualRoutes {
				v.ID = 0
				v.GroupID = 0
				v.CreatedAt = time.Time{}
				v.UpdatedAt = time.Time{}
				got[v.PublicModel] = v
			}
			if !reflect.DeepEqual(got, want) {
				return nil, errors.New("native scoped routes differ from parent routing")
			}
			// Compare all account priorities as well as account ownership, including
			// disabled accounts which must remain staged and non-schedulable.
			baseBindings, err := accessBindings(ctx, c, m.GroupIDs[k.Group])
			if err != nil {
				return nil, err
			}
			scopeBindings, err := accessBindings(ctx, c, scope.ID)
			if err != nil {
				return nil, err
			}
			if !reflect.DeepEqual(baseBindings, scopeBindings) {
				return nil, errors.New("native scoped account bindings differ from parent routing")
			}
			basePrice, err := accessPriceChannel(ctx, c, m.GroupIDs[k.Group])
			if err != nil {
				return nil, err
			}
			scopePrice, err := accessPriceChannel(ctx, c, scope.ID)
			if err != nil {
				return nil, err
			}
			if basePrice != scopePrice {
				return nil, errors.New("scoped key price channel differs from its base group")
			}
			r.ScopeGroupIDs[k.SourceID] = scope.ID
			r.ScopeBaseIDs[scope.ID] = m.GroupIDs[k.Group]
			if containsID(allowed[k.SourceUserID], m.GroupIDs[k.Group]) {
				allowed[k.SourceUserID] = append(allowed[k.SourceUserID], scope.ID)
				if rate, ok := expectedRates[k.SourceUserID][m.GroupIDs[k.Group]]; ok {
					expectedRates[k.SourceUserID][scope.ID] = rate
				}
			}
		}
		if actual.GroupID == nil || *actual.GroupID != expectedGroup {
			return nil, errors.New("native key has a different group binding")
		}
		r.KeyIDs[k.SourceID] = actual.ID
	}
	for _, u := range p.Users {
		actual, err := accessOwner(ctx, c, u, m, b)
		if err != nil {
			return nil, err
		}
		if actual.RPMLimit != u.RPMLimit {
			return nil, fmt.Errorf("native shared request ceiling differs for source user %d", u.SourceID)
		}
		if err := accessRPMOverridesAbsent(ctx, c, u.TargetID); err != nil {
			return nil, err
		}
		r.UserRPMLimits[u.SourceID] = actual.RPMLimit
		if !sameIDs(actual.AllowedGroups, allowed[u.SourceID]) {
			return nil, fmt.Errorf("native group grants differ for source user %d", u.SourceID)
		}
		actualRates, err := rates.GetByUserID(ctx, u.TargetID)
		if err != nil {
			return nil, err
		}
		if !reflect.DeepEqual(actualRates, expectedRates[u.SourceID]) {
			return nil, errors.New("native group billing overrides differ from source")
		}
	}
	n, err := c.APIKey.Query().Count(mixins.SkipSoftDelete(ctx))
	if err != nil {
		return nil, err
	}
	if n != len(r.KeyIDs) {
		return nil, errors.New("native key count reconciliation failed")
	}
	r.Verified = true
	return r, nil
}

func accessRPMOverridesAbsent(ctx context.Context, c *ent.Client, userID int64) error {
	rows, err := c.QueryContext(ctx, `SELECT EXISTS(SELECT 1 FROM user_group_rate_multipliers WHERE user_id=$1 AND rpm_override IS NOT NULL)`, userID)
	if err != nil {
		return err
	}
	defer func() { _ = rows.Close() }()
	if !rows.Next() {
		return errors.New("cannot verify native request-limit overrides")
	}
	var exists bool
	if err := rows.Scan(&exists); err != nil {
		return err
	}
	if exists {
		return errors.New("native user already has group request overrides; refusing access takeover")
	}
	return rows.Err()
}

func accessPriceChannel(ctx context.Context, c *ent.Client, id int64) (int64, error) {
	rows, err := c.QueryContext(ctx, "SELECT channel_id FROM channel_groups WHERE group_id=$1", id)
	if err != nil {
		return 0, err
	}
	defer func() { _ = rows.Close() }()
	var channel int64
	if rows.Next() {
		if err = rows.Scan(&channel); err != nil {
			return 0, err
		}
	}
	if rows.Next() {
		return 0, errors.New("multiple native price channels for one group")
	}
	return channel, rows.Err()
}

func accessBindings(ctx context.Context, c *ent.Client, id int64) (map[int64]int, error) {
	rows, err := c.QueryContext(ctx, "SELECT account_id, priority FROM account_groups WHERE group_id=$1", id)
	if err != nil {
		return nil, err
	}
	defer func() { _ = rows.Close() }()
	out := map[int64]int{}
	for rows.Next() {
		var id int64
		var priority int
		if err = rows.Scan(&id, &priority); err != nil {
			return nil, err
		}
		out[id] = priority
	}
	return out, rows.Err()
}
func containsString(values []string, value string) bool {
	for _, v := range values {
		if v == value {
			return true
		}
	}
	return false
}
func containsID(values []int64, value int64) bool {
	for _, v := range values {
		if v == value {
			return true
		}
	}
	return false
}
func sameIDs(a, b []int64) bool {
	x := append([]int64{}, a...)
	y := append([]int64{}, b...)
	sort.Slice(x, func(i, j int) bool { return x[i] < x[j] })
	sort.Slice(y, func(i, j int) bool { return y[i] < y[j] })
	return reflect.DeepEqual(x, y)
}
func sameOptionalTime(a, b *time.Time) bool {
	if a == nil || b == nil {
		return a == nil && b == nil
	}
	return a.Equal(*b)
}

func sameStrings(a, b []string) bool {
	x := append([]string{}, a...)
	y := append([]string{}, b...)
	sort.Strings(x)
	sort.Strings(y)
	return reflect.DeepEqual(x, y)
}
