package newapi

import (
	"encoding/json"
	"errors"
	"fmt"
	"sort"
	"strconv"
	"strings"
	"time"

	"github.com/Wei-Shaw/sub2api/internal/pkg/ip"
	"github.com/Wei-Shaw/sub2api/internal/service"
	"github.com/shopspring/decimal"
)

type sourceKey struct {
	ID                 int64      `json:"id"`
	UserID             int64      `json:"user_id"`
	Key                string     `json:"key"`
	Name               string     `json:"name"`
	Status             int        `json:"status"`
	CreatedTime        int64      `json:"created_time"`
	AccessedTime       int64      `json:"accessed_time"`
	ExpiredTime        int64      `json:"expired_time"`
	RemainQuota        int64      `json:"remain_quota"`
	UsedQuota          int64      `json:"used_quota"`
	UnlimitedQuota     bool       `json:"unlimited_quota"`
	ModelLimitsEnabled bool       `json:"model_limits_enabled"`
	ModelLimits        string     `json:"model_limits"`
	AllowIPs           *string    `json:"allow_ips"`
	Group              string     `json:"group"`
	AutoGroups         string     `json:"auto_groups"`
	DeletedAt          *time.Time `json:"deleted_at"`
}

// AccessMapping references the ID receipts of the existing user and routing
// imports. It never guesses IDs from sequences or adds a second identity store.
type AccessMapping struct {
	BundleSHA256    string            `json:"bundle_sha256"`
	USDPerCNY       string            `json:"usd_per_cny"`
	ClientKeyFormat string            `json:"client_key_format"`
	UserIDs         map[int64]int64   `json:"source_to_target_user_ids"`
	GroupIDs        map[string]int64  `json:"source_to_target_group_ids"`
	ArchiveKeys     map[int64]string  `json:"archive_keys"`
	RetiredGroups   map[string]string `json:"retired_groups"`
}

type PlannedAccessUser struct {
	SourceID int64              `json:"source_id"`
	TargetID int64              `json:"target_id"`
	Groups   []string           `json:"source_usable_groups"`
	Rates    map[string]float64 `json:"source_group_rate_overrides"`
	Source   sourceUser         `json:"-"`
}

type PlannedKey struct {
	SourceID      int64          `json:"source_id"`
	SourceUserID  int64          `json:"source_user_id"`
	Group         string         `json:"source_group"`
	Action        string         `json:"action"`
	ArchiveReason string         `json:"archive_reason,omitempty"`
	Restricted    bool           `json:"model_restricted"`
	Models        []string       `json:"allowed_models,omitempty"`
	Quota         string         `json:"quota_usd,omitempty"`
	QuotaUsed     string         `json:"quota_used_usd,omitempty"`
	Native        service.APIKey `json:"-"`
}

type AccessPlan struct {
	BundleSHA256    string              `json:"bundle_sha256"`
	USDPerCNY       string              `json:"usd_per_cny"`
	ClientKeyFormat string              `json:"client_key_format"`
	Users           []PlannedAccessUser `json:"users"`
	Keys            []PlannedKey        `json:"keys"`
	OmittedGroups   []string            `json:"unmapped_source_usable_groups"`
	Findings        []Finding           `json:"requires_resolution"`
	Ready           bool                `json:"ready_for_access_import"`
}

func AccessMappingTemplate(b Bundle) (AccessMapping, error) {
	if err := b.Validate(); err != nil {
		return AccessMapping{}, err
	}
	hash, err := b.Fingerprint()
	return AccessMapping{BundleSHA256: hash, ClientKeyFormat: "sk-prefixed", UserIDs: map[int64]int64{}, GroupIDs: map[string]int64{}, ArchiveKeys: map[int64]string{}, RetiredGroups: map[string]string{}}, err
}

func PlanAccess(b Bundle, m AccessMapping) (*AccessPlan, error) {
	if err := b.Validate(); err != nil {
		return nil, err
	}
	hash, err := b.Fingerprint()
	if err != nil {
		return nil, err
	}
	if m.BundleSHA256 != hash {
		return nil, errors.New("access mapping does not match source bundle")
	}
	if m.ClientKeyFormat != "sk-prefixed" && m.ClientKeyFormat != "stored" {
		return nil, errors.New("explicit client_key_format must be sk-prefixed or stored; duplicate credential aliases are not imported")
	}
	wallet, err := PlanWallet(b.Inventory)
	if err != nil {
		return nil, err
	}
	perCNY, _ := strconv.ParseInt(wallet.QuotaPerCredit, 10, 64)
	fx, err := decimal.NewFromString(m.USDPerCNY)
	validFX := err == nil && fx.IsPositive()
	if !validFX {
		fx = decimal.Zero
	}
	users, err := decodeRows[sourceUser](b, "users")
	if err != nil {
		return nil, err
	}
	keys, err := decodeRows[sourceKey](b, "tokens")
	if err != nil {
		return nil, err
	}
	options, err := sourceAccessOptions(b)
	if err != nil {
		return nil, err
	}
	var usable map[string]string
	var special map[string]map[string]string
	var rates map[string]map[string]decimal.Decimal
	if err = json.Unmarshal([]byte(options["UserUsableGroups"]), &usable); err != nil || usable == nil {
		return nil, errors.New("explicit source UserUsableGroups is required")
	}
	if err = json.Unmarshal([]byte(options["group_ratio_setting.group_special_usable_group"]), &special); err != nil || special == nil {
		return nil, errors.New("explicit source special usable groups is required")
	}
	if err = json.Unmarshal([]byte(options["GroupGroupRatio"]), &rates); err != nil || rates == nil {
		return nil, errors.New("explicit source GroupGroupRatio is required")
	}
	p := &AccessPlan{BundleSHA256: hash, USDPerCNY: m.USDPerCNY, ClientKeyFormat: m.ClientKeyFormat, Users: []PlannedAccessUser{}, Keys: []PlannedKey{}, OmittedGroups: []string{}}
	problem := func(code, detail string) { p.Findings = append(p.Findings, Finding{Code: code, Detail: detail}) }
	if !validFX {
		problem("EXPLICIT_FX_REQUIRED", "key limits require explicit positive usd_per_cny matching the imported wallets")
	}
	owners := map[int64]sourceUser{}
	usedTargets := map[int64]bool{}
	omitted := map[string]bool{}
	for _, u := range users {
		owners[u.ID] = u
		if u.DeletedAt != nil {
			continue
		}
		id := m.UserIDs[u.ID]
		if id <= 0 || usedTargets[id] {
			problem("USER_RECEIPT_REQUIRED", fmt.Sprintf("source user %d requires a unique native user receipt ID", u.ID))
		}
		usedTargets[id] = true
		eligibility := map[string]bool{}
		for g := range usable {
			eligibility[g] = true
		}
		for g := range special[u.Group] {
			switch {
			case strings.HasPrefix(g, "-:"):
				delete(eligibility, strings.TrimPrefix(g, "-:"))
			case strings.HasPrefix(g, "+:"):
				eligibility[strings.TrimPrefix(g, "+:")] = true
			default:
				eligibility[g] = true
			}
		}
		// The source always re-adds the user's own group, even after a removal.
		if u.Group != "" {
			eligibility[u.Group] = true
		}
		x := PlannedAccessUser{SourceID: u.ID, TargetID: id, Groups: []string{}, Rates: map[string]float64{}, Source: u}
		for _, g := range sortedKeys(eligibility) {
			if m.GroupIDs[g] <= 0 {
				omitted[g] = true
				continue
			}
			x.Groups = append(x.Groups, g)
			if rate, ok := rates[u.Group][g]; ok {
				f, err := accessRate(rate)
				if err != nil {
					return nil, fmt.Errorf("source group override %q -> %q: %w", u.Group, g, err)
				}
				x.Rates[g] = f
			}
		}
		sort.Strings(x.Groups)
		p.Users = append(p.Users, x)
	}
	for id := range m.UserIDs {
		if u, ok := owners[id]; !ok || u.DeletedAt != nil {
			return nil, errors.New("user receipt references an unknown or deleted source owner")
		}
	}
	groupTargets := map[int64]bool{}
	for g, id := range m.GroupIDs {
		if g == "" || id <= 0 || groupTargets[id] {
			return nil, errors.New("routing receipt requires unique positive native group IDs")
		}
		groupTargets[id] = true
	}
	seenKeys := map[int64]bool{}
	credentials := map[string]bool{}
	for _, k := range keys {
		if k.ID <= 0 || seenKeys[k.ID] {
			return nil, errors.New("invalid or duplicate source key ID")
		}
		seenKeys[k.ID] = true
		x := PlannedKey{SourceID: k.ID, SourceUserID: k.UserID, Group: k.Group, Action: "import", Restricted: k.ModelLimitsEnabled}
		owner, ok := owners[k.UserID]
		if !ok {
			return nil, fmt.Errorf("source key %d has no source owner", k.ID)
		}
		switch {
		case k.DeletedAt != nil:
			x.Action = "archive"
			x.ArchiveReason = "source key is deleted"
		case owner.DeletedAt != nil:
			x.Action = "archive"
			x.ArchiveReason = "source owner is deleted"
		case strings.TrimSpace(m.ArchiveKeys[k.ID]) != "":
			x.Action = "archive"
			x.ArchiveReason = m.ArchiveKeys[k.ID]
		}
		if x.Action == "archive" {
			p.Keys = append(p.Keys, x)
			continue
		}
		fail := func(detail string) { problem("KEY_MAPPING_REQUIRED", fmt.Sprintf("source key %d: %s", k.ID, detail)) }
		if k.Group == "" {
			x.Group = owner.Group
		}
		if x.Group == "auto" {
			fail("automatic groups require an explicit native routing decision")
		}
		groupID := m.GroupIDs[x.Group]
		if groupID <= 0 {
			fail("source group is not in the migrated routing receipt; archive only by explicit disposition")
		}
		status := map[int]string{1: service.StatusActive, 2: service.StatusDisabled, 3: service.StatusAPIKeyExpired, 4: service.StatusAPIKeyQuotaExhausted}[k.Status]
		if status == "" {
			fail("unknown key status")
		}
		credential := k.Key
		if m.ClientKeyFormat == "sk-prefixed" {
			credential = "sk-" + credential // source copy/export prepends exactly once, without normalizing stored data
		}
		if k.Key == "" || len(credential) > service.MaxAPIKeyCredentialBytes || strings.TrimSpace(credential) != credential || credentials[credential] {
			fail("invalid or duplicate client credential")
		}
		credentials[credential] = true
		native := service.APIKey{Key: credential, Name: k.Name, UserID: m.UserIDs[k.UserID], GroupID: &groupID, Status: status, IPWhitelist: []string{}, IPBlacklist: []string{}, CreatedAt: time.Unix(k.CreatedTime, 0).UTC()}
		if k.CreatedTime <= 0 {
			fail("invalid creation timestamp")
		}
		if k.AccessedTime > 0 {
			t := time.Unix(k.AccessedTime, 0).UTC()
			native.LastUsedAt = &t
		}
		if k.ExpiredTime != -1 {
			if k.ExpiredTime < 0 {
				fail("invalid expiry timestamp")
			}
			t := time.Unix(k.ExpiredTime, 0).UTC()
			native.ExpiresAt = &t
		}
		if k.AllowIPs != nil {
			// Match source Token.GetIpLimit exactly; a comma is removed, not a separator.
			clean := strings.ReplaceAll(*k.AllowIPs, " ", "")
			for _, line := range strings.Split(clean, "\n") {
				v := strings.ReplaceAll(strings.TrimSpace(line), ",", "")
				if v != "" {
					native.IPWhitelist = append(native.IPWhitelist, v)
				}
			}
			if invalid := ip.ValidateIPPatterns(native.IPWhitelist); len(invalid) > 0 {
				fail("source IP restrictions are not natively representable")
			}
		}
		if validFX {
			used, usedErr := targetAmount(k.UsedQuota, perCNY, fx)
			remaining, remainingErr := targetAmount(k.RemainQuota, perCNY, fx)
			quota := decimal.Zero
			if k.UsedQuota < 0 || usedErr != nil || (!k.UnlimitedQuota && remainingErr != nil) {
				fail("quota conversion is not exact or usage is negative")
			}
			if !k.UnlimitedQuota {
				quota = used.Add(remaining)
				// Native zero means unlimited. Never turn an exhausted finite source key
				// into an unlimited key, or manufacture a positive historical limit.
				if !quota.IsPositive() || !quota.LessThan(decimal.New(1, 12)) {
					fail("finite total quota must be positive and within native numeric bounds")
				}
				f, _ := quota.Float64()
				if !decimal.NewFromFloat(f).Equal(quota) {
					fail("finite quota cannot survive native float serialization")
				}
				if k.RemainQuota <= 0 && native.Status == service.StatusActive {
					native.Status = service.StatusAPIKeyQuotaExhausted
				}
			}
			native.Quota, _ = quota.Float64()
			native.QuotaUsed, _ = used.Float64()
			x.Quota = quota.StringFixed(8)
			x.QuotaUsed = used.StringFixed(8)
		}
		if k.ModelLimitsEnabled {
			// Store SOURCE matching names. The target resolves these against the
			// native base group's exact public models before creating a scoped group.
			x.Models = strings.Split(k.ModelLimits, ",")
		}
		x.Native = native
		p.Keys = append(p.Keys, x)
	}
	for id, reason := range m.ArchiveKeys {
		if !seenKeys[id] || strings.TrimSpace(reason) == "" {
			return nil, errors.New("archive key dispositions require an existing source ID and a nonempty reason")
		}
	}
	for _, g := range sortedKeys(omitted) {
		p.OmittedGroups = append(p.OmittedGroups, g)
		if strings.TrimSpace(m.RetiredGroups[g]) == "" {
			problem("GROUP_DISPOSITION_REQUIRED", fmt.Sprintf("source usable group %q has no native routing ID; explicit retirement is required", g))
		}
	}
	for g, reason := range m.RetiredGroups {
		if !omitted[g] || strings.TrimSpace(reason) == "" {
			return nil, errors.New("retired group must be an unmapped source usable group with an explicit reason")
		}
	}
	sort.Strings(p.OmittedGroups)
	sort.Slice(p.Users, func(i, j int) bool { return p.Users[i].SourceID < p.Users[j].SourceID })
	sort.Slice(p.Keys, func(i, j int) bool { return p.Keys[i].SourceID < p.Keys[j].SourceID })
	p.Ready = len(p.Findings) == 0
	return p, nil
}

func sourceAccessOptions(b Bundle) (map[string]string, error) {
	rows, err := decodeRows[struct {
		Key   string `json:"key"`
		Value string `json:"value"`
	}](b, "options")
	if err != nil {
		return nil, err
	}
	out := map[string]string{}
	for _, r := range rows {
		out[r.Key] = r.Value
	}
	// Old and registered names write the same source owner. Conflicting stored
	// values do not establish which effective policy was loaded at runtime.
	for _, pair := range [][2]string{{"GroupGroupRatio", "group_ratio_setting.group_group_ratio"}, {"GroupRatio", "group_ratio_setting.group_ratio"}} {
		a, aok := out[pair[0]]
		v, vok := out[pair[1]]
		if aok && vok {
			var x, y any
			if json.Unmarshal([]byte(a), &x) != nil || json.Unmarshal([]byte(v), &y) != nil {
				return nil, errors.New("malformed source group policy")
			}
			xb, _ := json.Marshal(x)
			yb, _ := json.Marshal(y)
			if string(xb) != string(yb) {
				return nil, errors.New("source group policy aliases conflict; export the actual effective policy before migration")
			}
		}
		if !aok && vok {
			out[pair[0]] = v
		}
	}
	return out, nil
}

func accessRate(d decimal.Decimal) (float64, error) {
	f, _ := d.Float64()
	if d.IsNegative() || !d.Equal(d.Round(4)) || !d.LessThan(decimal.New(1, 6)) || !decimal.NewFromFloat(f).Equal(d) {
		return 0, errors.New("rate must preserve native numeric(10,4) and application precision")
	}
	return f, nil
}

// This is the source admission normalization, not native wildcard matching.
// Only currently declared, exact public model names become scoped grants.
func sourceAdmissionModel(model string) string {
	for _, prefix := range []string{"gemini-2.5-flash-lite", "gemini-2.5-flash", "gemini-2.5-pro"} {
		if strings.HasPrefix(model, prefix) {
			if strings.Contains(model, "-thinking-") {
				return prefix + "-thinking-*"
			}
			break
		}
	}
	if strings.HasPrefix(model, "gpt-4-gizmo") {
		return "gpt-4-gizmo-*"
	}
	if strings.HasPrefix(model, "gpt-4o-gizmo") {
		return "gpt-4o-gizmo-*"
	}
	return model
}
