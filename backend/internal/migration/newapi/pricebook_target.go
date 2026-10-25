package newapi

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"slices"
	"sort"
	"strings"

	"entgo.io/ent/dialect"
	entsql "entgo.io/ent/dialect/sql"
	"github.com/Wei-Shaw/sub2api/ent"
	"github.com/Wei-Shaw/sub2api/internal/repository"
	"github.com/Wei-Shaw/sub2api/internal/service"
)

type PriceBookReceipt struct {
	ChannelID      int64             `json:"native_channel_id"`
	USDPerCNY      string            `json:"usd_per_cny"`
	Models         int               `json:"native_price_cards"`
	GroupIDs       []int64           `json:"native_group_ids"`
	SHA256         string            `json:"persisted_pricing_sha256"`
	ExcludedModels map[string]string `json:"excluded_models"`
	Created        bool              `json:"created"`
	Committed      bool              `json:"committed_by_this_operation"`
	Verified       bool              `json:"verified"`
	Activated      bool              `json:"traffic_activation_performed"`
}

// ImportPriceBook delegates one atomic Channel+bindings+prices+intervals write
// to the existing native repository. It never enables traffic. An existing
// preview is changed only with its explicit ID and exact previous tariff hash.
func ImportPriceBook(ctx context.Context, db *sql.DB, b PricingBook) (*PriceBookReceipt, error) {
	p, err := CompilePriceBook(b)
	if err != nil {
		return nil, err
	}
	if !p.Ready {
		return nil, errors.New("price book has unresolved findings; convert and review it first")
	}
	repo := repository.NewChannelRepository(db)
	var target *service.Channel
	created := b.NativeChannelID == 0
	if created {
		if b.ExpectedCurrentSHA256 != "" {
			return nil, errors.New("new price book must not claim an existing tariff digest")
		}
		all, err := repo.ListAll(ctx)
		if err != nil {
			return nil, err
		}
		for _, ch := range all {
			if ch.Name == b.Name {
				return nil, errors.New("native price book name already exists; use its receipt ID instead of duplicating it")
			}
		}
		target = &service.Channel{Name: b.Name, Description: "New API offline migration; review currency, complete coverage and activation separately", Status: service.StatusDisabled, BillingModelSource: service.BillingModelSourceRequested, Features: "[]"}
	} else {
		target, err = repo.GetByID(ctx, b.NativeChannelID)
		if err != nil {
			return nil, err
		}
		if err = stagedPriceChannel(target); err != nil {
			return nil, err
		}
	}
	groupIDs, err := priceBookGroups(ctx, db, b, p, target.ID)
	if err != nil {
		return nil, err
	}
	wanted, err := PricingSHA256(p.Pricing)
	if err != nil {
		return nil, err
	}
	if !created {
		actual, err := PricingSHA256(target.ModelPricing)
		if err != nil {
			return nil, err
		}
		if actual == wanted && target.Name == b.Name && sameIDs(target.GroupIDs, groupIDs) {
			return priceBookReceipt(target, b, p, false, false)
		}
		if b.ExpectedCurrentSHA256 == "" || actual != b.ExpectedCurrentSHA256 {
			return nil, errors.New("existing tariff differs: explicit matching expected_current_pricing_sha256 is required; no automatic overwrite")
		}
		for _, id := range target.GroupIDs {
			if !slices.Contains(groupIDs, id) {
				return nil, errors.New("price import cannot silently remove an existing native group binding")
			}
		}
	}
	target.Name = b.Name
	target.ModelPricing = p.Pricing
	target.GroupIDs = groupIDs
	if created {
		err = repo.Create(ctx, target)
	} else {
		err = repo.Update(ctx, target)
	}
	if err != nil {
		return nil, err
	}
	b.NativeChannelID = target.ID
	receipt, err := VerifyPriceBook(ctx, db, b)
	if err != nil {
		return nil, err
	}
	receipt.Created = created
	receipt.Committed = true
	return receipt, nil
}

func VerifyPriceBook(ctx context.Context, db *sql.DB, b PricingBook) (*PriceBookReceipt, error) {
	p, err := CompilePriceBook(b)
	if err != nil {
		return nil, err
	}
	if !p.Ready || b.NativeChannelID <= 0 {
		return nil, errors.New("verification requires a resolved price book and native channel receipt ID")
	}
	actual, err := repository.NewChannelRepository(db).GetByID(ctx, b.NativeChannelID)
	if err != nil {
		return nil, err
	}
	if err = stagedPriceChannel(actual); err != nil {
		return nil, err
	}
	groups, err := priceBookGroups(ctx, db, b, p, actual.ID)
	if err != nil {
		return nil, err
	}
	expected, err := PricingSHA256(p.Pricing)
	if err != nil {
		return nil, err
	}
	stored, err := PricingSHA256(actual.ModelPricing)
	if err != nil {
		return nil, err
	}
	if actual.Name != b.Name || stored != expected || !sameIDs(actual.GroupIDs, groups) {
		return nil, errors.New("native prices, intervals, book name or group bindings differ from the reviewed plan")
	}
	return priceBookReceipt(actual, b, p, false, false)
}

func stagedPriceChannel(ch *service.Channel) error {
	if ch.Status != service.StatusDisabled || ch.BillingModelSource != service.BillingModelSourceRequested || ch.RestrictModels || len(ch.ModelMapping) > 0 || ch.ApplyPricingToAccountStats || len(ch.AccountStatsPricingRules) > 0 {
		return errors.New("native channel is not an unchanged, disabled requested-model migration price book; refusing to replace existing behavior")
	}
	return nil
}
func priceBookReceipt(ch *service.Channel, b PricingBook, p *PriceBookPlan, created, committed bool) (*PriceBookReceipt, error) {
	hash, err := PricingSHA256(ch.ModelPricing)
	if err != nil {
		return nil, err
	}
	ids := append([]int64{}, ch.GroupIDs...)
	sort.Slice(ids, func(i, j int) bool { return ids[i] < ids[j] })
	return &PriceBookReceipt{ChannelID: ch.ID, USDPerCNY: p.USDPerCNY, Models: len(p.Pricing), GroupIDs: ids, SHA256: hash, ExcludedModels: b.ExcludedModels, Created: created, Committed: committed, Verified: true}, nil
}

func priceBookGroups(ctx context.Context, db *sql.DB, b PricingBook, p *PriceBookPlan, channelID int64) ([]int64, error) {
	base := map[int64]bool{}
	all := map[int64]bool{}
	for _, id := range b.BaseGroupIDs {
		if id <= 0 || base[id] {
			return nil, errors.New("base group receipt IDs must be unique and positive")
		}
		base[id] = true
		all[id] = true
	}
	for scope, parent := range b.ScopeBaseIDs {
		if scope <= 0 || all[scope] || !base[parent] {
			return nil, errors.New("scope price bindings require distinct positive IDs and a mapped base group")
		}
		all[scope] = true
	}
	if len(base) == 0 && len(b.ScopeBaseIDs) > 0 {
		return nil, errors.New("scopes cannot be priced without their base groups")
	}
	if len(base) > 0 {
		rows, err := db.QueryContext(ctx, `SELECT id FROM groups WHERE deleted_at IS NULL AND name LIKE 'New API / key %'`)
		if err != nil {
			return nil, err
		}
		for rows.Next() {
			var id int64
			if err = rows.Scan(&id); err != nil {
				rows.Close()
				return nil, err
			}
			if _, ok := b.ScopeBaseIDs[id]; !ok {
				rows.Close()
				return nil, errors.New("migration key scope is missing from the price binding receipt")
			}
		}
		err = rows.Err()
		rows.Close()
		if err != nil {
			return nil, err
		}
	}
	prices := map[string]bool{}
	for _, price := range p.Pricing {
		for _, model := range price.Models {
			prices[strings.ToLower(model)+"\x00"+price.Platform] = true
		}
	}
	client := ent.NewClient(ent.Driver(entsql.OpenDB(dialect.Postgres, db)))
	groups := repository.NewGroupRepository(client, db)
	ids := make([]int64, 0, len(all))
	for id := range all {
		g, err := groups.GetByIDLite(ctx, id)
		if err != nil {
			return nil, err
		}
		if !strings.HasPrefix(g.Name, "New API / ") || g.Platform != service.PlatformComposite || (!base[id] && !g.IsExclusive) || g.SubscriptionType != service.SubscriptionTypeStandard || !g.LongContextPricingEnabled || len(g.ModelPricing) > 0 || g.ImagePrice1K != nil || g.ImagePrice2K != nil || g.ImagePrice4K != nil || g.ImageRateIndependent || g.PeakRateEnabled {
			return nil, fmt.Errorf("group %d has higher-priority or incompatible native pricing; refusing fallback or double billing", id)
		}
		if !g.ModelAllowlist.Enabled && !(g.Status == service.StatusDisabled && !base[id]) {
			return nil, errors.New("price coverage requires a closed native model allowlist")
		}
		routes, err := repository.NewCompositeModelRouteRepository(client).ListByGroup(ctx, id, false)
		if err != nil {
			return nil, err
		}
		for _, model := range g.ModelAllowlist.Models {
			if strings.ContainsAny(model, "*?") {
				return nil, errors.New("wildcard model permissions require an explicit closed pricing coverage decision")
			}
			matched := false
			for _, route := range routes {
				if route.MatchType != service.CompositeRouteMatchExact || !strings.EqualFold(route.PublicModel, model) {
					continue
				}
				matched = true
				if !prices[strings.ToLower(model)+"\x00"+route.TargetPlatform] {
					return nil, fmt.Errorf("group %d permits model %q through %s without an exact migrated price", id, model, route.TargetPlatform)
				}
			}
			if !matched {
				return nil, fmt.Errorf("group %d model %q has no explicit native target route for pricing coverage", id, model)
			}
		}
		rows, err := db.QueryContext(ctx, "SELECT channel_id FROM channel_groups WHERE group_id=$1", id)
		if err != nil {
			return nil, err
		}
		for rows.Next() {
			var existing int64
			if err = rows.Scan(&existing); err != nil {
				rows.Close()
				return nil, err
			}
			if existing != channelID {
				rows.Close()
				return nil, errors.New("group already belongs to another price channel; refusing to steal its binding")
			}
		}
		err = rows.Err()
		rows.Close()
		if err != nil {
			return nil, err
		}
		ids = append(ids, id)
	}
	sort.Slice(ids, func(i, j int) bool { return ids[i] < ids[j] })
	return ids, nil
}
