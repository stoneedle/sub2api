package newapi

import (
	"bytes"
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"slices"

	"entgo.io/ent/dialect"
	entsql "entgo.io/ent/dialect/sql"
	"github.com/Wei-Shaw/sub2api/ent"
	dbgroup "github.com/Wei-Shaw/sub2api/ent/group"
	"github.com/Wei-Shaw/sub2api/ent/schema/mixins"
	"github.com/Wei-Shaw/sub2api/internal/pkg/openai_compat"
	"github.com/Wei-Shaw/sub2api/internal/repository"
	"github.com/Wei-Shaw/sub2api/internal/service"
	"github.com/lib/pq"
)

type RoutingReceipt struct {
	BundleSHA256        string           `json:"bundle_sha256"`
	AccountIDs          map[int64]int64  `json:"source_to_target_account_ids"`
	GroupIDs            map[string]int64 `json:"source_to_target_group_ids"`
	GroupRPMLimits      map[string]int   `json:"native_group_rpm_limits"`
	SignupRPMLimit      int              `json:"native_signup_user_rpm_limit"`
	Routes              int              `json:"native_routes"`
	Archived            map[int64]string `json:"archived_source_channels"`
	AllAccountsDisabled bool             `json:"all_accounts_disabled"`
	Verified            bool             `json:"verified"`
	Committed           bool             `json:"committed_by_this_operation"`
}

func ImportRouting(ctx context.Context, db *sql.DB, b Bundle, m RoutingMapping, commit bool) (*RoutingReceipt, error) {
	plan, err := PlanRouting(b, m)
	if err != nil {
		return nil, err
	}
	if !plan.Ready {
		return nil, errors.New("routing mapping has unresolved findings; run plan-routing first")
	}
	client := ent.NewClient(ent.Driver(entsql.OpenDB(dialect.Postgres, db)))
	tx, err := client.BeginTx(ctx, &sql.TxOptions{Isolation: sql.LevelSerializable})
	if err != nil {
		return nil, err
	}
	defer func() { _ = tx.Rollback() }()
	ctx = ent.NewTxContext(ctx, tx)
	c := tx.Client()
	if _, err := c.ExecContext(ctx, "LOCK TABLE groups, accounts, account_groups, composite_model_routes IN SHARE ROW EXCLUSIVE MODE"); err != nil {
		return nil, err
	}
	all := mixins.SkipSoftDelete(ctx)
	// Preserve native bootstrap groups. Only the migration-owned names must
	// be absent; an existing empty built-in default is not imported or edited.
	names := make([]string, 0, len(plan.Groups))
	for _, g := range plan.Groups {
		names = append(names, g.Native.Name)
	}
	groups, err := c.Group.Query().Where(dbgroup.NameIn(names...)).Count(all)
	if err != nil {
		return nil, err
	}
	accounts, err := c.Account.Query().Count(all)
	if err != nil {
		return nil, err
	}
	routes, err := c.CompositeModelRoute.Query().Count(all)
	if err != nil {
		return nil, err
	}
	if groups != 0 || accounts != 0 || routes != 0 {
		return nil, errors.New("native routing domain is not empty; refusing duplicate import, merge or overwrite")
	}
	if _, err := c.ExecContext(ctx, "LOCK TABLE settings IN SHARE ROW EXCLUSIVE MODE"); err != nil {
		return nil, err
	}
	groupRepo := repository.NewGroupRepository(c, db)
	accountRepo := repository.NewAdminAccountRepository(c, db, nil)
	routeRepo := repository.NewCompositeModelRouteRepository(c)
	groupIDs := map[string]int64{}
	for _, g := range plan.Groups {
		native := g.Native
		if err := groupRepo.Create(ctx, &native); err != nil {
			return nil, err
		}
		groupIDs[g.SourceGroup] = native.ID
	}
	for _, a := range plan.Accounts {
		native := a.Native
		bindings := make([]service.AccountGroup, 0, len(a.Groups))
		for _, g := range a.Groups {
			bindings = append(bindings, service.AccountGroup{GroupID: groupIDs[g], Priority: native.Priority})
		}
		if err := accountRepo.CreateWithAccountGroups(ctx, &native, bindings); err != nil {
			return nil, fmt.Errorf("create native account for source channel %d: %w", a.SourceID, err)
		}
	}
	for _, r := range plan.Routes {
		native := service.CompositeModelRoute{GroupID: groupIDs[r.Group], PublicModel: r.Model, MatchType: "exact", TargetPlatform: r.Platform, Endpoint: "any", Priority: 100, Enabled: true}
		if err := routeRepo.Create(ctx, &native); err != nil {
			return nil, err
		}
	}
	currentRPM, err := routingSignupRPM(ctx, c)
	if err != nil {
		return nil, err
	}
	if currentRPM != 0 && currentRPM != plan.SignupRPMLimit {
		return nil, errors.New("native signup RPM default is already configured differently; refusing an initial routing takeover")
	}
	if err := configureRoutingSignupRPM(ctx, c, plan); err != nil {
		return nil, err
	}
	receipt, err := verifyRouting(ctx, c, db, plan)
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

func VerifyRouting(ctx context.Context, db *sql.DB, b Bundle, m RoutingMapping) (*RoutingReceipt, error) {
	plan, err := PlanRouting(b, m)
	if err != nil {
		return nil, err
	}
	if !plan.Ready {
		return nil, errors.New("cannot verify unresolved routing")
	}
	client := ent.NewClient(ent.Driver(entsql.OpenDB(dialect.Postgres, db)))
	tx, err := client.BeginTx(ctx, &sql.TxOptions{Isolation: sql.LevelRepeatableRead, ReadOnly: true})
	if err != nil {
		return nil, err
	}
	defer func() { _ = tx.Rollback() }()
	return verifyRouting(ent.NewTxContext(ctx, tx), tx.Client(), db, plan)
}

func verifyRoutingDefaultExposure(ctx context.Context, c *ent.Client, groups map[string]int64) error {
	ids := make([]int64, 0, len(groups))
	for _, id := range groups {
		ids = append(ids, id)
	}
	rows, err := c.QueryContext(ctx, `SELECT EXISTS(SELECT 1 FROM groups g JOIN account_groups ag ON ag.group_id=g.id JOIN accounts a ON a.id=ag.account_id WHERE g.deleted_at IS NULL AND g.status='active' AND NOT g.is_exclusive AND g.id<>ALL($1) AND a.deleted_at IS NULL)`, pq.Array(ids))
	if err != nil {
		return err
	}
	defer func() { _ = rows.Close() }()
	if !rows.Next() {
		return errors.New("cannot verify native public group exposure")
	}
	var extra bool
	if err := rows.Scan(&extra); err != nil {
		return err
	}
	if extra {
		return errors.New("unrelated native public group exposes upstream accounts to new users; explicit disposition required")
	}
	return rows.Err()
}

func routingGroupMatches(native *service.Group, g PlannedGroup) bool {
	return native.Name == g.Native.Name && native.Platform == service.PlatformComposite && native.Status == service.StatusActive && native.RateMultiplier == g.RateMultiplier && native.LongContextPricingEnabled && native.ModelAllowlist.Enabled && slices.Equal(native.ModelAllowlist.Models, g.Models)
}

func verifyRouting(ctx context.Context, c *ent.Client, db *sql.DB, p *RoutingPlan) (*RoutingReceipt, error) {
	result := &RoutingReceipt{BundleSHA256: p.BundleSHA256, AccountIDs: map[int64]int64{}, GroupIDs: map[string]int64{}, GroupRPMLimits: map[string]int{}, SignupRPMLimit: p.SignupRPMLimit, Archived: p.Archived, AllAccountsDisabled: true}
	groupRepo := repository.NewGroupRepository(c, db)
	accountRepo := repository.NewAccountRepository(c, db, nil)
	for _, g := range p.Groups {
		row, err := c.Group.Query().Where(dbgroup.NameEQ(g.Native.Name)).Only(ctx)
		if err != nil {
			return nil, err
		}
		native, err := groupRepo.GetByIDLite(ctx, row.ID)
		if err != nil {
			return nil, err
		}
		if !routingGroupMatches(native, g) || native.IsExclusive != g.Native.IsExclusive || native.RPMLimit != g.RPMLimit {
			return nil, fmt.Errorf("native group policy mismatch for %q", g.SourceGroup)
		}
		result.GroupIDs[g.SourceGroup] = native.ID
		result.GroupRPMLimits[g.SourceGroup] = native.RPMLimit
	}
	if rpm, err := routingSignupRPM(ctx, c); err != nil {
		return nil, err
	} else if rpm != p.SignupRPMLimit {
		return nil, errors.New("native signup RPM default differs from reviewed routing policy")
	}
	if err := verifyRoutingDefaultExposure(ctx, c, result.GroupIDs); err != nil {
		return nil, err
	}
	for _, a := range p.Accounts {
		rows, err := c.QueryContext(ctx, `SELECT id FROM accounts WHERE extra->>'newapi_source_id'=$1 AND deleted_at IS NULL`, fmt.Sprint(a.SourceID))
		if err != nil {
			return nil, err
		}
		var id int64
		if !rows.Next() {
			_ = rows.Close()
			return nil, fmt.Errorf("missing native account for source channel %d", a.SourceID)
		}
		err = rows.Scan(&id)
		duplicate := rows.Next()
		rowsErr := rows.Err()
		_ = rows.Close()
		if err != nil {
			return nil, err
		}
		if rowsErr != nil {
			return nil, rowsErr
		}
		if duplicate {
			return nil, errors.New("ambiguous source account provenance")
		}
		native, err := accountRepo.GetByID(ctx, id)
		if err != nil {
			return nil, err
		}
		expected, _ := json.Marshal(a.Native.Credentials)
		actual, err := json.Marshal(native.Credentials)
		if err != nil {
			return nil, err
		}
		if native.Name != a.Native.Name || native.Platform != a.Platform || native.Type != service.AccountTypeAPIKey || native.Status != service.StatusDisabled || native.Schedulable || native.Priority != a.Native.Priority || native.Concurrency != a.Native.Concurrency || native.RateMultiplier == nil || *native.RateMultiplier != 1 || !bytes.Equal(expected, actual) {
			return nil, fmt.Errorf("native credential/priority/status mismatch for source channel %d (credentials suppressed)", a.SourceID)
		}
		if native.IsOpenAIPassthroughEnabled() || (a.OpenAIResponsesMode != "" && native.Extra[openai_compat.ExtraKeyResponsesMode] != a.OpenAIResponsesMode) {
			return nil, fmt.Errorf("native account protocol/model-filter policy mismatch for source channel %d", a.SourceID)
		}
		ids := make([]int64, 0, len(a.Groups))
		for _, g := range a.Groups {
			ids = append(ids, result.GroupIDs[g])
		}
		slices.Sort(ids)
		// This owner verifies base routing only. Access import owns additional
		// scoped groups and independently verifies their copied bindings/routes.
		actualIDs := []int64{}
		for _, id := range native.GroupIDs {
			for _, baseID := range result.GroupIDs {
				if id == baseID {
					actualIDs = append(actualIDs, id)
					break
				}
			}
		}
		slices.Sort(actualIDs)
		if !slices.Equal(ids, actualIDs) {
			return nil, fmt.Errorf("native group bindings mismatch for source channel %d", a.SourceID)
		}
		for _, binding := range native.AccountGroups {
			if slices.Contains(actualIDs, binding.GroupID) && binding.Priority != a.Native.Priority {
				return nil, errors.New("native per-group account priority mismatch")
			}
		}
		for _, model := range a.Models {
			if !native.IsModelSupported(model) || native.GetMappedModel(model) != a.Native.GetMappedModel(model) {
				return nil, fmt.Errorf("native model selection/mapping mismatch for source channel %d", a.SourceID)
			}
		}
		result.AccountIDs[a.SourceID] = id
	}
	resolver := service.NewCompositeRouteResolver(repository.NewCompositeModelRouteRepository(c))
	for _, r := range p.Routes {
		decision, err := resolver.Resolve(ctx, result.GroupIDs[r.Group], r.Model, "chat_completions")
		if err != nil {
			return nil, err
		}
		if !decision.Matched || decision.TargetPlatform != r.Platform || decision.UpstreamModel != r.Model {
			return nil, fmt.Errorf("native Composite resolver mismatch for group=%q model=%q", r.Group, r.Model)
		}
		result.Routes++
	}
	all := mixins.SkipSoftDelete(ctx)
	accounts, err := c.Account.Query().Count(all)
	if err != nil {
		return nil, err
	}
	// Scoped routes are checked by VerifyAccess, not counted as extra base
	// routes. Keep the exact per-base aggregate check after the access phase.
	baseIDs := make([]int64, 0, len(result.GroupIDs))
	for _, id := range result.GroupIDs {
		baseIDs = append(baseIDs, id)
	}
	var routeCount int
	for _, id := range baseIDs {
		rows, err := c.QueryContext(ctx, "SELECT count(*) FROM composite_model_routes WHERE group_id=$1", id)
		if err != nil {
			return nil, err
		}
		if !rows.Next() {
			_ = rows.Close()
			return nil, errors.New("cannot read native base route count")
		}
		var count int
		err = rows.Scan(&count)
		_ = rows.Close()
		if err != nil {
			return nil, err
		}
		routeCount += count
	}
	if len(result.GroupIDs) != len(p.Groups) || accounts != len(p.Accounts) || routeCount != len(p.Routes) {
		return nil, errors.New("native routing aggregate reconciliation failed")
	}
	result.Verified = true
	return result, nil
}
