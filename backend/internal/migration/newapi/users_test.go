package newapi

import (
	"encoding/json"
	"strconv"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"golang.org/x/crypto/bcrypt"
)

// This is a synthetic contract fixture, not invented email mappings for real
// source users. Real missing emails must continue to block the importer.
func userBundleFixture(t *testing.T) (Bundle, UserMapping) {
	t.Helper()
	hash, err := bcrypt.GenerateFromPassword([]byte("migration-contract-fixture"), bcrypt.MinCost)
	require.NoError(t, err)
	deleted := time.Date(2026, 10, 1, 0, 0, 0, 0, time.UTC)
	users := []sourceUser{
		{ID: 1, Username: "migration-owner", Email: "migration-owner@example.test", Password: string(hash), Role: 100, Status: 1, Quota: 500001, PrincipalQuota: 600000, UsedQuota: 10, CreatedAt: 1700000000, Group: "default"},
		{ID: 2, Username: "migration-disabled", Email: "migration-disabled@example.test", Password: string(hash), Role: 1, Status: 2, Quota: -1, UsedQuota: 20, CreatedAt: 1700000000, Group: "default"},
		{ID: 3, Username: "migration-deleted", Password: string(hash), Role: 1, Status: 1, Quota: 250000, PrincipalQuota: 300000, UsedQuota: 30, CreatedAt: 1700000000, DeletedAt: &deleted, Group: "default"},
	}
	b := Bundle{Format: "newapi-private-bundle-v1", Tables: map[string]*bundleTable{}, Inventory: Inventory{
		Format: "newapi-inventory-v1", ObservedAt: "2026-10-25T00:00:00Z", Database: "synthetic_source", Schema: "public", ReadOnly: true, Isolation: "repeatable read",
		RowCounts: map[string]int64{}, UnclassifiedTables: []string{}, Channels: []Channel{}, WalletRows: []WalletRow{}, Identity: map[string]int64{}, Tokens: map[string]int64{}, TaskStates: map[string]int64{}, PaymentStates: map[string]int64{}, OptionKeys: []string{},
		MonetaryOptions: map[string]string{"QuotaPerUnit": "500000", "USDExchangeRate": "1"}, Wallet: Wallet{Users: 3, Quota: "750000", PrincipalQuota: "900000", UsedQuota: "60"},
	}}
	for table := range tablePolicies {
		b.Tables[table] = &bundleTable{rows: []json.RawMessage{}}
		b.Inventory.RowCounts[table] = 0
	}
	for _, u := range users {
		raw, err := json.Marshal(u)
		require.NoError(t, err)
		b.Tables["users"].rows = append(b.Tables["users"].rows, raw)
		b.Inventory.WalletRows = append(b.Inventory.WalletRows, WalletRow{UserID: u.ID, Quota: strconv.FormatInt(u.Quota, 10), PrincipalQuota: strconv.FormatInt(u.PrincipalQuota, 10), UsedQuota: strconv.FormatInt(u.UsedQuota, 10), Deleted: u.DeletedAt != nil})
	}
	b.Inventory.RowCounts["users"] = 3
	mapping, err := UserMappingTemplate(b)
	require.NoError(t, err)
	mapping.LegacyRights = "archive-for-separate-settlement"
	return b, mapping
}

func TestUserPlanPreservesDebtPrincipalAndDeletedOwnerReconciliation(t *testing.T) {
	b, m := userBundleFixture(t)
	plan, err := PlanUsers(b, m)
	require.NoError(t, err)
	require.True(t, plan.Ready, "%+v", plan.Findings)
	assert.Equal(t, "1.00000200", plan.Users[0].Balance)
	assert.Equal(t, "-0.00000200", plan.Users[1].Balance)
	assert.Equal(t, "1.20000000", plan.Users[0].LegacyPrincipalCNY, "do not clamp principal to spendable balance or count it twice")
	assert.Equal(t, "archive-deleted", plan.Users[2].Action)
	assert.Equal(t, "1.00000000", plan.ImportedBalance)
	assert.Equal(t, "0.50000000", plan.ArchivedBalance)
	assert.Equal(t, "1.50000000", plan.TotalBalance)
	assert.True(t, plan.Users[0].Native.CheckPassword("migration-contract-fixture"))
	assert.True(t, plan.Users[0].Native.RestrictPublicGroups, "do not give migrated owners access to future public groups")
	raw, err := json.Marshal(plan)
	require.NoError(t, err)
	assert.NotContains(t, string(raw), plan.Users[0].Native.PasswordHash, "plan is not a secret export")
}

func TestIdentityOnlyUserPlanKeepsTargetWalletsZero(t *testing.T) {
	b, m := userBundleFixture(t)
	m.IdentityOnly = true
	m.LegacyRights = ""
	plan, err := PlanUsers(b, m)
	require.NoError(t, err)
	require.True(t, plan.Ready, "%+v", plan.Findings)
	assert.Equal(t, "0.00000000", plan.ImportedBalance)
	assert.Equal(t, "0.00000000", plan.ArchivedBalance)
	assert.Equal(t, "0.00000000", plan.TotalBalance)
	for _, user := range plan.Users {
		assert.Equal(t, "0.00000000", user.Balance)
	}
}

func TestPasswordOnlyUserImportDoesNotDiscardStandaloneAuthenticationRights(t *testing.T) {
	for _, table := range []string{"passkey_credentials", "external_identity_claims", "two_fa_backup_codes"} {
		t.Run(table, func(t *testing.T) {
			b, m := userBundleFixture(t)
			obligationRows(t, &b, table, map[string]any{"id": 1, "user_id": 1, "provider": "telegram", "subject": "fixture-subject", "credential_id": "fixture-credential", "code_hash": "fixture-hash"})
			var err error
			m.BundleSHA256, err = b.Fingerprint()
			require.NoError(t, err)
			plan, err := PlanUsers(b, m)
			require.NoError(t, err)
			assert.False(t, plan.Ready, "password-only import must not strand non-password credentials even with empty legacy user columns")
			codes := []string{}
			for _, finding := range plan.Findings {
				codes = append(codes, finding.Code)
			}
			assert.Contains(t, codes, "AUTHENTICATION_MIGRATION_REQUIRED")
		})
	}
}

func TestUserPlanRefusesToGuessIdentityOrPermissions(t *testing.T) {
	for _, tc := range []struct {
		name      string
		mutate    func(*UserMapping)
		code      string
		wantError bool
	}{
		{"wrong source snapshot", func(m *UserMapping) { m.BundleSHA256 = "" }, "", true},
		{"missing real email", func(m *UserMapping) { m.Users[0].Email = "" }, "EMAIL_MAPPING_REQUIRED", false},
		{"shared identity", func(m *UserMapping) { m.Users[1].Email = m.Users[0].Email }, "DUPLICATE_EMAIL", false},
		{"administrator escalation", func(m *UserMapping) { m.Users[1].Role = "admin" }, "ADMIN_ESCALATION_REJECTED", false},
		{"unresolved role", func(m *UserMapping) { m.Users[0].Role = "" }, "ROLE_MAPPING_REQUIRED", false},
		{"undecided legacy rights", func(m *UserMapping) { m.LegacyRights = "" }, "LEGACY_RIGHTS_DISPOSITION_REQUIRED", false},
		{"resurrect deleted owner", func(m *UserMapping) { m.Users[2].Action = "import" }, "", true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			b, m := userBundleFixture(t)
			tc.mutate(&m)
			plan, err := PlanUsers(b, m)
			if tc.wantError {
				require.Error(t, err)
				return
			}
			require.NoError(t, err)
			assert.False(t, plan.Ready)
			codes := []string{}
			for _, f := range plan.Findings {
				codes = append(codes, f.Code)
			}
			assert.Contains(t, codes, tc.code)
		})
	}
}

func TestPrivateBundleRequiresCompleteCountsAndWalletOwnerValues(t *testing.T) {
	b, _ := userBundleFixture(t)
	delete(b.Tables, "tokens")
	require.Error(t, b.Validate())
	b, m := userBundleFixture(t)
	var u sourceUser
	require.NoError(t, json.Unmarshal(b.Tables["users"].rows[0], &u))
	u.Quota++
	raw, err := json.Marshal(u)
	require.NoError(t, err)
	b.Tables["users"].rows[0] = raw
	m.BundleSHA256, err = b.Fingerprint()
	require.NoError(t, err)
	_, err = PlanUsers(b, m)
	require.ErrorContains(t, err, "reconcile")
}
