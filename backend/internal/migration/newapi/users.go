package newapi

import (
	"errors"
	"fmt"
	"net/mail"
	"sort"
	"strconv"
	"strings"
	"time"

	"github.com/Wei-Shaw/sub2api/internal/service"
	"github.com/shopspring/decimal"
	"golang.org/x/crypto/bcrypt"
)

type sourceUser struct {
	ID             int64      `json:"id"`
	Username       string     `json:"username"`
	Password       string     `json:"password"`
	Email          string     `json:"email"`
	Role           int        `json:"role"`
	Status         int        `json:"status"`
	Quota          int64      `json:"quota"`
	PrincipalQuota int64      `json:"principal_quota"`
	UsedQuota      int64      `json:"used_quota"`
	DeletedAt      *time.Time `json:"deleted_at"`
	CreatedAt      int64      `json:"created_at"`
	Group          string     `json:"group"`
	Remark         string     `json:"remark"`
	InviterID      int64      `json:"inviter_id"`
	AffHistory     int64      `json:"aff_history"`
	GitHubID       string     `json:"github_id"`
	DiscordID      string     `json:"discord_id"`
	OIDCID         string     `json:"oidc_id"`
	WeChatID       string     `json:"wechat_id"`
	TelegramID     string     `json:"telegram_id"`
	LinuxDOID      string     `json:"linux_do_id"`
}

// UserMapping is an explicit, reviewable migration input. Empty email or
// currency is unresolved, not permission to fabricate an identity or FX rate.
type UserMapping struct {
	BundleSHA256 string         `json:"bundle_sha256"`
	USDPerCNY    string         `json:"usd_per_cny"`
	IdentityOnly bool           `json:"identity_only"` // explicitly defer wallets and legacy rights; target balances stay zero
	LegacyRights string         `json:"legacy_rights"`
	Users        []UserIdentity `json:"users"`
}

type UserIdentity struct {
	SourceID       int64  `json:"source_id"`
	SourceUsername string `json:"source_username"`
	SourceRole     int    `json:"source_role"`
	Action         string `json:"action"` // import or archive-deleted
	Email          string `json:"email"`
	Role           string `json:"role"`
	Concurrency    int    `json:"concurrency"`
}

type PlannedUser struct {
	SourceID           int64        `json:"source_id"`
	SourceUsername     string       `json:"source_username"`
	SourceRole         int          `json:"source_role"`
	Action             string       `json:"action"`
	Email              string       `json:"email,omitempty"`
	Role               string       `json:"role,omitempty"`
	SourceGroup        string       `json:"source_group"`
	Balance            string       `json:"target_balance_usd"`
	LegacyPrincipalCNY string       `json:"archived_principal_cny"`
	CreatedAt          time.Time    `json:"created_at"`
	Native             service.User `json:"-"` // contains the existing bcrypt hash; never serialize
}

type UserPlan struct {
	BundleSHA256    string        `json:"bundle_sha256"`
	USDPerCNY       string        `json:"usd_per_cny"`
	Users           []PlannedUser `json:"users"`
	Findings        []Finding     `json:"requires_resolution"`
	ImportedBalance string        `json:"imported_balance_usd"`
	ArchivedBalance string        `json:"archived_balance_usd"`
	TotalBalance    string        `json:"source_total_converted_usd"`
	Ready           bool          `json:"ready_for_user_import"`
}

func UserMappingTemplate(b Bundle) (UserMapping, error) {
	if err := b.Validate(); err != nil {
		return UserMapping{}, err
	}
	users, err := decodeRows[sourceUser](b, "users")
	if err != nil {
		return UserMapping{}, err
	}
	out := UserMapping{Users: []UserIdentity{}}
	out.BundleSHA256, err = b.Fingerprint()
	if err != nil {
		return UserMapping{}, err
	}
	for _, u := range users {
		m := UserIdentity{SourceID: u.ID, SourceUsername: u.Username, SourceRole: u.Role, Action: "import", Email: strings.TrimSpace(u.Email), Concurrency: 5}
		switch u.Role {
		case 1:
			m.Role = service.RoleUser
		case 100:
			m.Role = service.RoleAdmin
		}
		if u.DeletedAt != nil {
			m.Action = "archive-deleted"
		}
		out.Users = append(out.Users, m)
	}
	sort.Slice(out.Users, func(i, j int) bool { return out.Users[i].SourceID < out.Users[j].SourceID })
	return out, nil
}

func PlanUsers(b Bundle, mapping UserMapping) (*UserPlan, error) {
	if err := b.Validate(); err != nil {
		return nil, err
	}
	wallet, err := PlanWallet(b.Inventory)
	if err != nil {
		return nil, err
	}
	users, err := decodeRows[sourceUser](b, "users")
	if err != nil {
		return nil, err
	}
	plan := &UserPlan{USDPerCNY: mapping.USDPerCNY, Users: []PlannedUser{}, Findings: []Finding{}}
	plan.BundleSHA256, err = b.Fingerprint()
	if err != nil {
		return nil, err
	}
	if mapping.BundleSHA256 != plan.BundleSHA256 {
		return nil, errors.New("identity mapping fingerprint does not match this source bundle")
	}
	factor, err := decimal.NewFromString(mapping.USDPerCNY)
	validFX := err == nil && factor.IsPositive() && factor.Exponent() >= -8 && factor.Exponent() <= 8
	if mapping.IdentityOnly && mapping.USDPerCNY != "" {
		return nil, errors.New("identity-only import must not specify a currency conversion")
	}
	if !validFX && !mapping.IdentityOnly {
		plan.Findings = append(plan.Findings, Finding{Code: "EXPLICIT_FX_REQUIRED", Detail: "provide a positive finite usd_per_cny with at most 8 decimal places; no identity conversion is inferred"})
	}
	perCNY, _ := strconv.ParseInt(wallet.QuotaPerCredit, 10, 64)
	// The smallest source quantum must survive the conversion, not only the
	// conveniently divisible balances present in this particular snapshot.
	if validFX {
		if _, err := targetAmount(1, perCNY, factor); err != nil {
			return nil, err
		}
	}
	if !mapping.IdentityOnly && mapping.LegacyRights != "archive-for-separate-settlement" {
		plan.Findings = append(plan.Findings, Finding{Code: "LEGACY_RIGHTS_DISPOSITION_REQUIRED", Detail: "legacy principal, consumed-principal referral and historical orders remain in the private bundle; explicitly acknowledge archive-for-separate-settlement, not conversion to native recharge commission"})
	}
	identities := map[int64]UserIdentity{}
	for _, m := range mapping.Users {
		if m.SourceID <= 0 {
			return nil, errors.New("invalid mapped user id")
		}
		if _, ok := identities[m.SourceID]; ok {
			return nil, errors.New("duplicate user mapping")
		}
		identities[m.SourceID] = m
	}
	if len(identities) != len(users) {
		return nil, errors.New("every source user, including deleted owners, needs exactly one mapping")
	}
	walletRows := map[int64]WalletRow{}
	for _, w := range b.Inventory.WalletRows {
		walletRows[w.UserID] = w
	}
	seenIDs := map[int64]bool{}
	seenEmails := map[string]bool{}
	imported, archived := decimal.Zero, decimal.Zero
	for _, u := range users {
		m, ok := identities[u.ID]
		w, wok := walletRows[u.ID]
		if !ok || seenIDs[u.ID] || !wok || w.Quota != strconv.FormatInt(u.Quota, 10) || w.PrincipalQuota != strconv.FormatInt(u.PrincipalQuota, 10) || w.UsedQuota != strconv.FormatInt(u.UsedQuota, 10) || w.Deleted != (u.DeletedAt != nil) {
			return nil, errors.New("source users do not reconcile to the inventory wallet owners")
		}
		if m.SourceUsername != u.Username || m.SourceRole != u.Role {
			return nil, fmt.Errorf("source identity label mismatch for user %d", u.ID)
		}
		seenIDs[u.ID] = true
		amount := decimal.Zero
		if validFX {
			amount, err = targetAmount(u.Quota, perCNY, factor)
			if err != nil {
				return nil, fmt.Errorf("user %d: %w", u.ID, err)
			}
		}
		principal, _ := QuotaToDecimal(u.PrincipalQuota, perCNY)
		p := PlannedUser{SourceID: u.ID, SourceUsername: u.Username, SourceRole: u.Role, Action: m.Action, Email: strings.ToLower(strings.TrimSpace(m.Email)), Role: m.Role, SourceGroup: u.Group, Balance: amount.StringFixed(8), LegacyPrincipalCNY: principal, CreatedAt: time.Unix(u.CreatedAt, 0).UTC()}
		if !validFX && !mapping.IdentityOnly {
			p.Balance = ""
		}
		problem := func(code, detail string) {
			plan.Findings = append(plan.Findings, Finding{Code: code, Detail: fmt.Sprintf("user %d: %s", u.ID, detail)})
		}
		if u.DeletedAt != nil && m.Action == "archive-deleted" {
			archived = archived.Add(amount)
			plan.Users = append(plan.Users, p)
			continue
		}
		if u.DeletedAt != nil || m.Action != "import" {
			return nil, fmt.Errorf("user %d: cannot resurrect a deleted owner or archive a live owner", u.ID)
		}
		if a, err := mail.ParseAddress(p.Email); err != nil || a.Address != p.Email || len(p.Email) > 255 || !strings.Contains(p.Email, "@") {
			problem("EMAIL_MAPPING_REQUIRED", "a real native email identity is required; no fabricated addresses")
		} else {
			if seenEmails[p.Email] {
				problem("DUPLICATE_EMAIL", "target email is shared by multiple owners")
			}
			seenEmails[p.Email] = true
		}
		if p.Role != service.RoleUser && p.Role != service.RoleAdmin {
			problem("ROLE_MAPPING_REQUIRED", "native admin/user cannot express source scoped administration; choose explicitly")
		}
		if p.Role == service.RoleAdmin && u.Role != 100 {
			problem("ADMIN_ESCALATION_REJECTED", "only an unrestricted source root can map directly to native admin")
		}
		if m.Concurrency <= 0 {
			problem("CONCURRENCY_REQUIRED", "native concurrency must be explicit and positive")
		}
		if _, err := bcrypt.Cost([]byte(u.Password)); err != nil {
			problem("PASSWORD_FORMAT", "source password is not an existing valid bcrypt hash")
		}
		if u.Status != 1 && u.Status != 2 {
			problem("UNKNOWN_STATUS", "source user status is not recognized")
		}
		if u.GitHubID != "" || u.DiscordID != "" || u.OIDCID != "" || u.WeChatID != "" || u.TelegramID != "" || u.LinuxDOID != "" {
			problem("EXTERNAL_IDENTITY_MAPPING_REQUIRED", "external login identities need native provider mapping before this user can be imported")
		}
		status := service.StatusActive
		if u.Status != 1 {
			status = service.StatusDisabled
		}
		p.Native = service.User{Email: p.Email, Username: u.Username, PasswordHash: u.Password, Role: p.Role, Status: status, Concurrency: m.Concurrency, Notes: u.Remark, RestrictPublicGroups: true}
		imported = imported.Add(amount)
		plan.Users = append(plan.Users, p)
	}
	if b.rowCount("two_fas") > 0 || b.rowCount("user_oauth_bindings") > 0 || b.rowCount("passkey_credentials") > 0 || b.rowCount("external_identity_claims") > 0 || b.rowCount("two_fa_backup_codes") > 0 {
		plan.Findings = append(plan.Findings, Finding{Code: "AUTHENTICATION_MIGRATION_REQUIRED", Detail: "2FA, backup codes, passkeys and external identity ownership cannot be silently disabled or discarded by the password-only user importer"})
	}
	if validFX || mapping.IdentityOnly {
		plan.ImportedBalance, plan.ArchivedBalance = imported.StringFixed(8), archived.StringFixed(8)
		plan.TotalBalance = imported.Add(archived).StringFixed(8)
	}
	sort.Slice(plan.Users, func(i, j int) bool { return plan.Users[i].SourceID < plan.Users[j].SourceID })
	plan.Ready = len(plan.Findings) == 0
	return plan, nil
}

func targetAmount(quota, perCNY int64, factor decimal.Decimal) (decimal.Decimal, error) {
	cny, err := QuotaToDecimal(quota, perCNY)
	if err != nil {
		return decimal.Zero, err
	}
	amount, err := decimal.NewFromString(cny)
	if err != nil {
		return decimal.Zero, err
	}
	amount = amount.Mul(factor)
	if !amount.Equal(amount.Round(8)) || !amount.Abs().LessThan(decimal.New(1, 12)) {
		return decimal.Zero, errors.New("explicit currency conversion is not exactly representable in native numeric(20,8)")
	}
	f, _ := amount.Float64()
	if !decimal.NewFromFloat(f).Equal(amount) {
		return decimal.Zero, errors.New("converted amount cannot survive native application float64 serialization exactly")
	}
	return amount, nil
}
