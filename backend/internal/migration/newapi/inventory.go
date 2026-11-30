// Package newapi owns cross-product migration preparation for the StarMesh
// New API fork. It does not initialize either application or write source data.
package newapi

import (
	"context"
	"database/sql"
	_ "embed"
	"encoding/json"
	"errors"
	"fmt"
	"regexp"
	"sort"
	"strings"

	"github.com/lib/pq"
)

//go:embed inventory.sql
var inventorySQL string

// TablePolicies makes every source table an explicit review surface. These
// are intended dispositions, NOT evidence that conversion is implemented.
var tablePolicies = map[string]string{
	"abilities":                        "rebuild account/group/model routing; do not copy derived cache",
	"auth_flows":                       "invalidate pending authentication",
	"authz_roles":                      "map administrative permissions; native admin/user is not equivalent",
	"casbin_rule":                      "map administrative permissions with authz_roles",
	"channels":                         "convert to native accounts and account_groups; preserve per-channel policies",
	"checkins":                         "preserve already granted rights; do not port an unused check-in workflow",
	"custom_oauth_providers":           "map provider configuration to native auth identity channels",
	"document_translations":            "merge content with native managed pages; assess language navigation rather than copy the old schema",
	"documents":                        "reuse native custom menus and managed Markdown pages; add only necessary content/navigation differences",
	"external_identity_claims":         "map external identity uniqueness with auth_identities",
	"invoice_requests":                 "preserve existing financial records; do not rebuild an unused invoice workflow",
	"login_encryption_keys":            "invalidate old login encryption material",
	"logs":                             "preserve immutable consumption/referral/payment audit semantics",
	"media_assets":                     "port media ownership, retention and object storage references",
	"midjourneys":                      "preserve task identity, results and unsettled liabilities",
	"models":                           "map model catalog, public aliases and creation capabilities",
	"options":                          "map settings and prices by owner; never bulk copy secret options",
	"passkey_credentials":              "map WebAuthn identity and relying-party constraints",
	"perf_metrics":                     "archive historical metrics; adopt native channel monitoring/ops with correct measurement semantics",
	"prefill_groups":                   "map group metadata, membership and pricing policies",
	"quota_data":                       "preserve historical aggregates; do not reapply debits",
	"redemptions":                      "map native redeem_codes with exact units and redemption state",
	"setups":                           "retain source provenance only; native setup owns target initialization",
	"subscription_orders":              "preserve paid/pending orders and callback idempotency",
	"subscription_plans":               "map native plans and quota reset semantics",
	"subscription_pre_consume_records": "drain or map reservations before cutover",
	"system_instances":                 "do not copy source runtime leases",
	"system_task_locks":                "do not copy source runtime leases",
	"system_tasks":                     "drain durable jobs; recreate only through target owner",
	"task_plugins":                     "replace with matching native provider adapters; implement only missing business behavior, not the old plugin runtime",
	"tasks":                            "map task identities, frozen prices, holds and terminal settlements",
	"tokens":                           "map api_keys preserving raw client keys, expiry, quota, model/IP/group restrictions",
	"top_ups":                          "preserve original payment currency, credited rights and pending callback ownership",
	"two_fa_backup_codes":              "map with 2FA without silently disabling authentication",
	"two_fas":                          "map native TOTP encryption and backup codes",
	"user_oauth_bindings":              "map native auth_identities preserving provider subjects",
	"user_sessions":                    "invalidate and require login again",
	"user_subscriptions":               "map native entitlements and remaining limits",
	"users":                            "map identities, roles and exact wallet/principal/referral rights",
	"vendors":                          "map native model catalog vendor metadata",
}

type Wallet struct {
	Users                 int64  `json:"users"`
	Quota                 string `json:"quota"`
	PrincipalQuota        string `json:"principal_quota"`
	UsedQuota             string `json:"used_quota"`
	MinQuota              string `json:"min_quota"`
	MaxQuota              string `json:"max_quota"`
	NegativeBalances      int64  `json:"negative_balances"`
	NegativePrincipal     int64  `json:"negative_principal"`
	PrincipalAboveBalance int64  `json:"principal_above_balance"`
	UsersWithPrincipal    int64  `json:"users_with_principal"`
	DeletedUsers          int64  `json:"deleted_users"`
	DeletedQuota          string `json:"deleted_quota"`
}

type Channel struct {
	ID                int64 `json:"id"`
	Type              int   `json:"type"`
	Status            int   `json:"status"`
	Priority          int64 `json:"priority"`
	Weight            int64 `json:"weight"`
	GroupCount        int   `json:"group_count"`
	ModelCount        int   `json:"model_count"`
	HasModelMapping   bool  `json:"has_model_mapping"`
	HasStatusMapping  bool  `json:"has_status_mapping"`
	HasParamOverride  bool  `json:"has_param_override"`
	HasHeaderOverride bool  `json:"has_header_override"`
	HasSettings       bool  `json:"has_settings"`
	MultiKey          bool  `json:"multi_key"`
	HasOrganization   bool  `json:"has_organization"`
}

type Inventory struct {
	Format              string            `json:"format"`
	ObservedAt          string            `json:"observed_at"`
	Database            string            `json:"database"`
	Schema              string            `json:"schema"`
	ReadOnly            bool              `json:"read_only"`
	Isolation           string            `json:"isolation"`
	RowCounts           map[string]int64  `json:"row_counts"`
	UnclassifiedTables  []string          `json:"unclassified_tables"`
	Wallet              Wallet            `json:"wallet"`
	WalletRows          []WalletRow       `json:"wallet_rows"`
	Identity            map[string]int64  `json:"identity"`
	Tokens              map[string]int64  `json:"tokens"`
	Channels            []Channel         `json:"channels"`
	TaskStates          map[string]int64  `json:"task_states"`
	PaymentStates       map[string]int64  `json:"payment_states"`
	ActiveSubscriptions int64             `json:"active_subscriptions"`
	MonetaryOptions     map[string]string `json:"monetary_options"`
	OptionKeys          []string          `json:"option_keys"`
}

type Finding struct {
	Code   string `json:"code"`
	Count  int64  `json:"count,omitempty"`
	Detail string `json:"detail"`
}

type Report struct {
	// An inventory cannot approve a cutover, even if all detected anomalies
	// disappear. Feature, pricing, identity and reconciliation evidence is separate.
	Stage         string            `json:"stage"`
	Inventory     Inventory         `json:"inventory"`
	TablePolicies map[string]string `json:"intended_table_dispositions"`
	WalletPlan    *WalletPlan       `json:"wallet_conversion_plan,omitempty"`
	Findings      []Finding         `json:"requires_resolution"`
}

var schemaName = regexp.MustCompile(`^[a-z_][a-z0-9_]*$`)

// Query is shared by direct DB collection and read-only psql export. Schema is
// deliberately restricted, then quoted, and never interpolated as raw SQL.
func Query(schema string) (string, error) {
	if !schemaName.MatchString(schema) || len(schema) > 63 {
		return "", errors.New("source schema must be a lowercase PostgreSQL identifier")
	}
	names := make([]string, 0, len(tablePolicies))
	for name := range tablePolicies {
		names = append(names, name)
	}
	sort.Strings(names)
	counts := make([]string, 0, len(names))
	literals := make([]string, 0, len(names))
	for _, name := range names {
		literals = append(literals, pq.QuoteLiteral(name))
		counts = append(counts, fmt.Sprintf("%s, (SELECT count(*) FROM %s.%s)", pq.QuoteLiteral(name), pq.QuoteIdentifier(schema), pq.QuoteIdentifier(name)))
	}
	return strings.NewReplacer(
		"{{schema}}", pq.QuoteIdentifier(schema),
		"{{schema_literal}}", pq.QuoteLiteral(schema),
		"{{table_counts}}", "jsonb_build_object("+strings.Join(counts, ",\n")+")",
		"{{table_names}}", strings.Join(literals, ","),
	).Replace(inventorySQL), nil
}

// PSQLScript uses the same projection and transaction guarantees when the
// production connection is available only through an existing SSH/psql route.
func PSQLScript(schema string) (string, error) {
	query, err := Query(schema)
	if err != nil {
		return "", err
	}
	return "\\set QUIET 1\n\\set ON_ERROR_STOP on\n\\pset tuples_only on\n\\pset format unaligned\n" +
		"BEGIN ISOLATION LEVEL REPEATABLE READ READ ONLY;\nSET LOCAL statement_timeout = '30s';\n" +
		query + "\nROLLBACK;\n", nil
}

func Collect(ctx context.Context, db *sql.DB, schema string) (Inventory, error) {
	query, err := Query(schema)
	if err != nil {
		return Inventory{}, err
	}
	tx, err := db.BeginTx(ctx, &sql.TxOptions{Isolation: sql.LevelRepeatableRead, ReadOnly: true})
	if err != nil {
		return Inventory{}, fmt.Errorf("begin source read-only snapshot: %w", err)
	}
	defer func() { _ = tx.Rollback() }()
	if _, err := tx.ExecContext(ctx, "SET LOCAL statement_timeout = '30s'"); err != nil {
		return Inventory{}, fmt.Errorf("set inventory timeout: %w", err)
	}
	return collectInventory(ctx, tx, query)
}

func collectInventory(ctx context.Context, tx *sql.Tx, query string) (Inventory, error) {
	var raw []byte
	if err := tx.QueryRowContext(ctx, query).Scan(&raw); err != nil {
		return Inventory{}, fmt.Errorf("collect source inventory: %w", err)
	}
	return Parse(raw)
}

// Parse also validates psql exports; absent fields and unknown schema versions
// must not masquerade as an empty database.
func Parse(raw []byte) (Inventory, error) {
	var inv Inventory
	if err := json.Unmarshal(raw, &inv); err != nil {
		return inv, fmt.Errorf("decode inventory: %w", err)
	}
	if inv.Format != "newapi-inventory-v1" || !inv.ReadOnly || inv.Isolation != "repeatable read" || inv.Database == "" || inv.ObservedAt == "" || !schemaName.MatchString(inv.Schema) {
		return inv, errors.New("inventory is not a recognized read-only, repeatable-read snapshot")
	}
	for table := range tablePolicies {
		count, ok := inv.RowCounts[table]
		if !ok || count < 0 {
			return inv, fmt.Errorf("missing or invalid exact row count for %s", table)
		}
	}
	if inv.Identity == nil || inv.Tokens == nil || inv.TaskStates == nil || inv.PaymentStates == nil || inv.MonetaryOptions == nil || inv.OptionKeys == nil || inv.UnclassifiedTables == nil || inv.Channels == nil || inv.WalletRows == nil {
		return inv, errors.New("inventory omits required identity, wallet, policy or runtime sections")
	}
	if inv.RowCounts["users"] != inv.Wallet.Users || inv.RowCounts["users"] != int64(len(inv.WalletRows)) || inv.RowCounts["channels"] != int64(len(inv.Channels)) {
		return inv, errors.New("inventory detail/count mismatch")
	}
	return inv, nil
}

func Analyze(inv Inventory) Report {
	r := Report{Stage: "read-only inventory; no data conversion or cutover approval", Inventory: inv, TablePolicies: tablePolicies, Findings: []Finding{}}
	add := func(code string, count int64, detail string) {
		if count > 0 {
			r.Findings = append(r.Findings, Finding{Code: code, Count: count, Detail: detail})
		}
	}
	plan, err := PlanWallet(inv)
	if err != nil {
		add("WALLET_CONVERSION_UNRESOLVED", 1, err.Error())
	} else {
		r.WalletPlan = plan
	}
	add("UNCLASSIFIED_SOURCE_TABLES", int64(len(inv.UnclassifiedTables)), "Extend the migration owner to cover every source table before importing.")
	add("IDENTITY_WITHOUT_EMAIL", inv.Identity["missing_email"], "Native login requires email; preserve username login or establish a verified account binding. Never invent deliverable email addresses.")
	add("DUPLICATE_EMAIL", inv.Identity["duplicate_email_groups"], "Resolve account identity collisions without merging balances or elevating privileges.")
	add("PASSWORD_FORMAT", inv.Identity["non_bcrypt_passwords"], "Validate password verification or explicitly plan recovery; do not silently disable 2FA.")
	add("ADMIN_PERMISSION_MAPPING", inv.Identity["administrators"], "Map source RBAC permissions; a source administrator is not automatically an unrestricted native admin.")
	add("PRINCIPAL_ACCOUNTING", inv.Wallet.UsersWithPrincipal, "Preserve remaining paid principal and consumption-based referral eligibility; native recharge-based rebate is not equivalent.")
	add("PRINCIPAL_EXCEEDS_BALANCE", inv.Wallet.PrincipalAboveBalance, "Investigate reservations and source invariants; do not clamp or silently discard principal.")
	add("NEGATIVE_WALLET", inv.Wallet.NegativeBalances+inv.Wallet.NegativePrincipal, "Preserve liabilities explicitly; do not convert negative quota into a credit.")
	add("KEY_MODEL_RESTRICTIONS", inv.Tokens["model_restricted"], "Native API keys use group-level model allowlists; migrate each key restriction without expanding permissions.")
	add("KEY_AUTO_GROUPS", inv.Tokens["automatic_groups"]+inv.Tokens["explicit_auto_groups"], "Map auto group eligibility, ordering and retry semantics into native routing.")
	add("KEY_EXHAUSTED", inv.Tokens["finite_exhausted"], "Native quota=0 means unlimited; exhausted finite source keys must remain unusable.")
	add("ORPHANED_KEYS", inv.Tokens["orphaned"], "Preserve disabled ownership and historical references; never assign keys to another user.")
	add("ACTIVE_SUBSCRIPTIONS", inv.ActiveSubscriptions, "Map remaining entitlements and reset schedules, not only current wallet balances.")
	for _, key := range []string{"two_fas", "passkey_credentials", "user_oauth_bindings", "documents", "document_translations", "media_assets", "invoice_requests", "task_plugins"} {
		add("OWNER_MAPPING_"+strings.ToUpper(key), inv.RowCounts[key], tablePolicies[key])
	}
	for _, c := range inv.Channels {
		// A platform candidate is not an approved converter. Adapter semantics,
		// Base URL, priority inversion, weights and credential mode need evidence.
		add("CHANNEL_CONVERTER_REQUIRED", 1, fmt.Sprintf("channel id=%d type=%d: verify protocol, models, group routing and billing before activation", c.ID, c.Type))
		if c.HasStatusMapping || c.HasParamOverride || c.HasHeaderOverride || c.HasSettings || c.MultiKey || c.HasOrganization {
			add("CHANNEL_POLICY_MAPPING", 1, fmt.Sprintf("channel id=%d stores optional configuration; compare effective behavior with native defaults before deciding whether any adaptation is needed", c.ID))
		}
	}
	states := make([]string, 0, len(inv.TaskStates))
	for state := range inv.TaskStates {
		states = append(states, state)
	}
	sort.Strings(states)
	for _, state := range states {
		if state != "SUCCESS" && state != "FAILURE" {
			add("UNSETTLED_TASKS", inv.TaskStates[state], "Drain or transactionally transfer tasks in state "+state+" and their holds/refund identities.")
		}
	}
	states = states[:0]
	for state := range inv.PaymentStates {
		states = append(states, state)
	}
	sort.Strings(states)
	for _, state := range states {
		if strings.HasSuffix(state, "/pending") || strings.HasSuffix(state, "/expired") {
			add("PAYMENT_CALLBACK_OWNERSHIP", inv.PaymentStates[state], "Preserve fixed credited rights and exactly-once callbacks for "+state+"; expired orders may still receive valid late payment evidence.")
		}
	}
	return r
}
