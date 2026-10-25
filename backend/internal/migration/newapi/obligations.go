package newapi

import (
	"encoding/hex"
	"errors"
	"fmt"
	"sort"
	"strconv"
	"strings"
	"time"

	"github.com/shopspring/decimal"
)

type sourceMediaAsset struct {
	ID              int64  `json:"id"`
	AssetID         string `json:"asset_id"`
	UserID          int64  `json:"user_id"`
	TaskID          *int64 `json:"task_id"`
	ArtifactKey     string `json:"artifact_key"`
	Kind            string `json:"kind"`
	State           string `json:"state"`
	ObjectKey       string `json:"object_key"`
	Size            int64  `json:"size"`
	SHA256          string `json:"sha256"`
	MimeType        string `json:"mime_type"`
	CreatedAt       int64  `json:"created_at"`
	ObjectCreatedAt int64  `json:"object_created_at"`
	ExpiresAt       int64  `json:"expires_at"`
}

type sourceGeneration struct {
	ID       int64  `json:"id"`
	UserID   int64  `json:"user_id"`
	Status   string `json:"status"`
	Platform string `json:"platform"`
	Quota    int64  `json:"quota"`
	Private  struct {
		BillingSource  string `json:"billing_source"`
		SubscriptionID int64  `json:"subscription_id"`
		TokenID        int64  `json:"token_id"`
		Principal      int64  `json:"wallet_pre_consumed_principal"`
	} `json:"private_data"`
}

type MediaTransfer struct {
	SourceID          int64  `json:"source_id"`
	AssetID           string `json:"asset_id"`
	UserID            int64  `json:"source_user_id"`
	TaskID            *int64 `json:"source_task_id,omitempty"`
	ArtifactKey       string `json:"artifact_key"`
	ObjectKey         string `json:"object_key"`
	Size              int64  `json:"bytes"`
	SHA256            string `json:"sha256"`
	MimeType          string `json:"mime_type"`
	Kind              string `json:"kind"`
	Lifetime          string `json:"retention_semantics"`
	SourceExpiresAt   int64  `json:"source_expires_at"`
	OwnerDeleted      bool   `json:"owner_deleted"`
	TaskRecordPresent bool   `json:"source_task_record_present"`
}

type MediaPlan struct {
	BundleSHA256 string          `json:"bundle_sha256"`
	ObservedAt   time.Time       `json:"source_observed_at"`
	Transfers    []MediaTransfer `json:"objects_requiring_preservation"`
	OtherStates  map[string]int  `json:"other_source_state_counts"`
	Findings     []Finding       `json:"requires_resolution"`
	// This means GET/checksum export can proceed, NOT native ownership import.
	Ready bool `json:"ready_for_read_only_object_export"`
}

// PlanMedia follows SOURCE MediaAsset.AvailableAt, not a guessed TTL. Ready
// task artifacts have no expiry even when a legacy expires_at is in the past.
// The source bundle alone proves neither object existence nor successful copy.
func PlanMedia(b Bundle) (*MediaPlan, error) {
	if err := b.Validate(); err != nil {
		return nil, err
	}
	observed, err := time.Parse(time.RFC3339Nano, b.Inventory.ObservedAt)
	if err != nil {
		return nil, errors.New("valid snapshot time is required; media eligibility must not depend on the migration machine clock")
	}
	hash, err := b.Fingerprint()
	if err != nil {
		return nil, err
	}
	assets, err := decodeRows[sourceMediaAsset](b, "media_assets")
	if err != nil {
		return nil, err
	}
	users, err := decodeRows[sourceUser](b, "users")
	if err != nil {
		return nil, err
	}
	tasks, err := decodeRows[sourceGeneration](b, "tasks")
	if err != nil {
		return nil, err
	}
	owners := map[int64]sourceUser{}
	for _, u := range users {
		owners[u.ID] = u
	}
	generations := map[int64]sourceGeneration{}
	for _, t := range tasks {
		generations[t.ID] = t
	}
	p := &MediaPlan{BundleSHA256: hash, ObservedAt: observed, Transfers: []MediaTransfer{}, OtherStates: map[string]int{}}
	ids := map[string]bool{}
	keys := map[string]bool{}
	for _, a := range assets {
		if a.State == "pending" {
			p.OtherStates["pending"]++
			p.Findings = append(p.Findings, Finding{Code: "PENDING_MEDIA_REVIEW", Detail: fmt.Sprintf("media row %d may need source finalization; it is not an available object", a.ID)})
			continue
		}
		if a.State == "deleted" {
			p.OtherStates["deleted"]++
			continue
		}
		if a.State != "ready" {
			p.Findings = append(p.Findings, Finding{Code: "UNKNOWN_MEDIA_STATE", Detail: fmt.Sprintf("media row %d has an unsupported source state", a.ID)})
			continue
		}
		if a.ObjectCreatedAt <= 0 || (a.TaskID == nil && a.ExpiresAt <= observed.Unix()) {
			p.OtherStates["not_available_at_snapshot"]++
			continue
		}
		owner, ok := owners[a.UserID]
		if !ok {
			p.Findings = append(p.Findings, Finding{Code: "MEDIA_OWNER_MISSING", Detail: fmt.Sprintf("media row %d has no source owner", a.ID)})
			continue
		}
		raw, hashErr := hex.DecodeString(a.SHA256)
		if a.ID <= 0 || a.AssetID == "" || ids[a.AssetID] || a.ObjectKey == "" || keys[a.ObjectKey] || hashErr != nil || len(raw) != 32 || a.Size <= 0 || strings.TrimSpace(a.MimeType) == "" || (a.Kind != "image" && a.Kind != "video") {
			p.Findings = append(p.Findings, Finding{Code: "MEDIA_OBJECT_INTEGRITY_REQUIRED", Detail: fmt.Sprintf("media row %d lacks a unique identity/key, valid digest, size, MIME or kind", a.ID)})
			continue
		}
		ids[a.AssetID] = true
		keys[a.ObjectKey] = true
		lifetime := "until-source-expires-at"
		present := false
		if a.TaskID != nil {
			lifetime = "task-owned-no-expiry"
			if task, ok := generations[*a.TaskID]; ok {
				present = true
				if task.UserID != a.UserID {
					p.Findings = append(p.Findings, Finding{Code: "MEDIA_TASK_OWNER_CONFLICT", Detail: fmt.Sprintf("media row %d and its task have different source owners", a.ID)})
					continue
				}
			}
		}
		// A deleted task record does not revoke source asset access: access itself
		// only checks asset owner and TaskID presence. Keep its original reference.
		p.Transfers = append(p.Transfers, MediaTransfer{SourceID: a.ID, AssetID: a.AssetID, UserID: a.UserID, TaskID: a.TaskID, ArtifactKey: a.ArtifactKey, ObjectKey: a.ObjectKey, Size: a.Size, SHA256: strings.ToLower(a.SHA256), MimeType: a.MimeType, Kind: a.Kind, Lifetime: lifetime, SourceExpiresAt: a.ExpiresAt, OwnerDeleted: owner.DeletedAt != nil, TaskRecordPresent: present})
	}
	sort.Slice(p.Transfers, func(i, j int) bool { return p.Transfers[i].SourceID < p.Transfers[j].SourceID })
	// Pending records need review but do not prevent preserving verified ready
	// objects. Identity/integrity conflicts do prevent an automatic export.
	p.Ready = true
	for _, f := range p.Findings {
		if f.Code != "PENDING_MEDIA_REVIEW" {
			p.Ready = false
		}
	}
	return p, nil
}

type PaymentObligation struct {
	SourceID     int64  `json:"source_order_id"`
	UserID       int64  `json:"source_user_id"`
	TradeNo      string `json:"source_trade_no"`
	Provider     string `json:"source_provider"`
	State        string `json:"source_status"`
	StoredAmount string `json:"source_amount_raw"`
	CreditedCNY  string `json:"fixed_alipay_credit_cny,omitempty"`
	AmountCents  int64  `json:"alipay_amount_cents,omitempty"`
	Action       string `json:"required_disposition"`
}

type InflightGeneration struct {
	SourceID          int64  `json:"source_task_id"`
	UserID            int64  `json:"source_user_id"`
	State             string `json:"source_status"`
	Platform          string `json:"source_platform"`
	ReservedQuota     string `json:"source_reserved_quota"`
	ReservedPrincipal string `json:"source_reserved_principal"`
	BillingSource     string `json:"source_billing_source"`
	SubscriptionID    int64  `json:"source_subscription_id,omitempty"`
	TokenID           int64  `json:"source_key_id,omitempty"`
}

type ReferralExposure struct {
	UserID                int64  `json:"source_user_id"`
	InviterID             int64  `json:"source_inviter_id"`
	PrincipalCNY          string `json:"remaining_principal_cny"`
	HistoricalCreditedCNY string `json:"historical_referral_credit_cny_do_not_reapply"`
	LegacyAffQuotaRaw     string `json:"unused_legacy_aff_quota_raw"`
	Deleted               bool   `json:"owner_deleted"`
}

type RedemptionObligation struct {
	SourceID   int64  `json:"source_redemption_id"`
	CreatorID  int64  `json:"source_creator_user_id"`
	UsedUserID int64  `json:"source_used_user_id,omitempty"`
	Status     int    `json:"source_status"`
	Quota      string `json:"source_quota"`
	GiftCNY    string `json:"source_gift_cny"`
	CreatedAt  int64  `json:"source_created_unix"`
	RedeemedAt int64  `json:"source_redeemed_unix,omitempty"`
	ExpiresAt  int64  `json:"source_expiry_unix,omitempty"`
	Deleted    bool   `json:"source_deleted"`
	Action     string `json:"required_disposition"`
}

type ObligationPlan struct {
	BundleSHA256      string                 `json:"bundle_sha256"`
	ObservedAt        time.Time              `json:"source_observed_at"`
	Stage             string                 `json:"stage"`
	Payments          []PaymentObligation    `json:"payments"`
	Redemptions       []RedemptionObligation `json:"redemptions"`
	RedemptionGiftCNY string                 `json:"nominal_available_redemption_gift_cny"`
	Inflight          []InflightGeneration   `json:"inflight_generations"`
	Referral          []ReferralExposure     `json:"principal_referral_exposures"`
	ActiveJobs        map[string]int         `json:"active_durable_jobs_by_type"`
	HistoricalCounts  map[string]int         `json:"terminal_history_counts"`
	Media             *MediaPlan             `json:"media"`
	Findings          []Finding              `json:"requires_resolution"`
}

// PlanObligations inventories outstanding rights. It NEVER replays historical
// payments, refunds reservations, closes provider orders or approves cutover.
func PlanObligations(b Bundle) (*ObligationPlan, error) {
	media, err := PlanMedia(b)
	if err != nil {
		return nil, err
	}
	wallet, err := PlanWallet(b.Inventory)
	if err != nil {
		return nil, err
	}
	per, err := strconv.ParseInt(wallet.QuotaPerCredit, 10, 64)
	if err != nil {
		return nil, err
	}
	p := &ObligationPlan{BundleSHA256: media.BundleSHA256, ObservedAt: media.ObservedAt, Stage: "source obligations only; NOT an entitlement import, payment reconciliation or cutover approval", Payments: []PaymentObligation{}, Inflight: []InflightGeneration{}, Referral: []ReferralExposure{}, ActiveJobs: map[string]int{}, HistoricalCounts: map[string]int{}, Media: media}
	orders, err := decodeRows[struct {
		ID       int64  `json:"id"`
		UserID   int64  `json:"user_id"`
		TradeNo  string `json:"trade_no"`
		Provider string `json:"payment_provider"`
		Amount   int64  `json:"amount"`
		Status   string `json:"status"`
		Alipay   struct {
			AmountCents int64 `json:"amount_cents"`
		} `json:"alipay"`
	}](b, "top_ups")
	if err != nil {
		return nil, err
	}
	for _, o := range orders {
		action := "provider-reconciliation-and-callback-owner-required"
		if o.Status == "success" {
			action = "archive-only-already-in-wallet-do-not-recredit"
			p.HistoricalCounts["successful_topups"]++
		} else if o.Status == "failed" {
			action = "archive-provider-closed-evidence-required"
		} else if o.Status != "pending" && o.Status != "expired" {
			p.Findings = append(p.Findings, Finding{Code: "UNKNOWN_PAYMENT_STATE", Detail: fmt.Sprintf("topup row %d has unrecognized source state", o.ID)})
		}
		x := PaymentObligation{SourceID: o.ID, UserID: o.UserID, TradeNo: o.TradeNo, Provider: o.Provider, State: o.Status, StoredAmount: strconv.FormatInt(o.Amount, 10), Action: action}
		if o.Provider == "alipay" || o.Provider == "alipay_sandbox" {
			x.CreditedCNY, err = QuotaToDecimal(o.Amount, per)
			if err != nil {
				return nil, err
			}
			x.AmountCents = o.Alipay.AmountCents
			if o.Amount <= 0 || o.Alipay.AmountCents <= 0 {
				p.Findings = append(p.Findings, Finding{Code: "ALIPAY_ORDER_INTEGRITY_REQUIRED", Detail: fmt.Sprintf("topup row %d lacks fixed quota or payment cents", o.ID)})
			}
		}
		p.Payments = append(p.Payments, x)
		// Source ApplyAlipayPayment accepts success on expired orders. A database
		// timestamp/status does not prove that the provider has closed the trade.
		if o.Status == "pending" || o.Status == "expired" {
			p.Findings = append(p.Findings, Finding{Code: "PAYMENT_CALLBACK_OWNERSHIP_REQUIRED", Detail: fmt.Sprintf("topup row %d requires provider final evidence and one late-callback owner; expiry is not closure", o.ID)})
		}
	}
	tasks, err := decodeRows[sourceGeneration](b, "tasks")
	if err != nil {
		return nil, err
	}
	for _, t := range tasks {
		if t.Status == "SUCCESS" || t.Status == "FAILURE" {
			p.HistoricalCounts["generation_tasks"]++
			continue
		}
		p.Inflight = append(p.Inflight, InflightGeneration{SourceID: t.ID, UserID: t.UserID, State: t.Status, Platform: t.Platform, ReservedQuota: strconv.FormatInt(t.Quota, 10), ReservedPrincipal: strconv.FormatInt(t.Private.Principal, 10), BillingSource: t.Private.BillingSource, SubscriptionID: t.Private.SubscriptionID, TokenID: t.Private.TokenID})
		p.Findings = append(p.Findings, Finding{Code: "GENERATION_DRAIN_REQUIRED", Detail: fmt.Sprintf("task row %d must finish or settle through the source owner before final wallet snapshot; do not refund twice", t.ID)})
	}
	jobs, err := decodeRows[struct {
		Type   string `json:"type"`
		Status string `json:"status"`
	}](b, "system_tasks")
	if err != nil {
		return nil, err
	}
	for _, j := range jobs {
		switch j.Status {
		case "succeeded", "failed":
			p.HistoricalCounts["system_tasks"]++
		case "pending", "running":
			p.ActiveJobs[j.Type]++
		default:
			p.Findings = append(p.Findings, Finding{Code: "UNKNOWN_DURABLE_JOB_STATE", Detail: "a source durable job has an unrecognized state"})
		}
	}
	for _, kind := range sortedKeys(p.ActiveJobs) {
		p.Findings = append(p.Findings, Finding{Code: "DURABLE_JOB_DRAIN_REQUIRED", Count: int64(p.ActiveJobs[kind]), Detail: fmt.Sprintf("source job type %q is active; recreate recurring work only through the native owner", kind)})
	}
	users, err := decodeRows[struct {
		sourceUser
		LegacyAffQuota int64 `json:"aff_quota"`
	}](b, "users")
	if err != nil {
		return nil, err
	}
	for _, row := range users {
		u := row.sourceUser
		if u.InviterID == 0 && u.AffHistory == 0 && row.LegacyAffQuota == 0 {
			continue
		}
		principal, err := QuotaToDecimal(u.PrincipalQuota, per)
		if err != nil {
			return nil, err
		}
		history, err := QuotaToDecimal(u.AffHistory, per)
		if err != nil {
			return nil, err
		}
		p.Referral = append(p.Referral, ReferralExposure{UserID: u.ID, InviterID: u.InviterID, PrincipalCNY: principal, HistoricalCreditedCNY: history, LegacyAffQuotaRaw: strconv.FormatInt(row.LegacyAffQuota, 10), Deleted: u.DeletedAt != nil})
		if u.InviterID != 0 && u.PrincipalQuota > 0 {
			p.Findings = append(p.Findings, Finding{Code: "FUTURE_PRINCIPAL_REFERRAL_POLICY_REQUIRED", Detail: fmt.Sprintf("source user %d retains principal linked to inviter %d; native recharge commission is not this consumed-principal contract", u.ID, u.InviterID)})
		}
		if row.LegacyAffQuota != 0 {
			p.Findings = append(p.Findings, Finding{Code: "LEGACY_AFF_QUOTA_REVIEW_REQUIRED", Detail: fmt.Sprintf("source user %d has a legacy aff_quota column value not consumed by the current source wallet owner", u.ID)})
		}
	}
	if err := planRedemptionObligations(b, p, per); err != nil {
		return nil, err
	}
	// These domains have no reviewed importer yet. Nonempty rows must not be
	// turned into a green generic archive manifest, even when another test passes.
	for _, table := range []string{"user_subscriptions", "subscription_orders", "subscription_pre_consume_records", "invoice_requests", "midjourneys"} {
		if n := b.rowCount(table); n > 0 {
			p.Findings = append(p.Findings, Finding{Code: "LEGACY_DOMAIN_DISPOSITION_REQUIRED", Count: int64(n), Detail: fmt.Sprintf("%s requires native mapping or reviewed terminal/unsettled disposition; raw bundle archival alone does not settle rights", table)})
		}
	}
	sort.Slice(p.Payments, func(i, j int) bool { return p.Payments[i].SourceID < p.Payments[j].SourceID })
	sort.Slice(p.Inflight, func(i, j int) bool { return p.Inflight[i].SourceID < p.Inflight[j].SourceID })
	sort.Slice(p.Referral, func(i, j int) bool { return p.Referral[i].UserID < p.Referral[j].UserID })
	return p, nil
}

// Source redemption credits gift quota with principal=0. Native balance codes
// can additionally trigger affiliate credit; neither a raw archive nor the
// existence of native redeem_codes is evidence that this contract is preserved.
type sourceRedemption struct {
	ID         int64      `json:"id"`
	UserID     int64      `json:"user_id"`
	Key        string     `json:"key"`
	Status     int        `json:"status"`
	Quota      int64      `json:"quota"`
	CreatedAt  int64      `json:"created_time"`
	RedeemedAt int64      `json:"redeemed_time"`
	UsedBy     int64      `json:"used_user_id"`
	DeletedAt  *time.Time `json:"deleted_at"`
	ExpiresAt  int64      `json:"expired_time"`
}

func planRedemptionObligations(b Bundle, p *ObligationPlan, per int64) error {
	rows, err := decodeRows[sourceRedemption](b, "redemptions")
	if err != nil {
		return err
	}
	p.Redemptions = []RedemptionObligation{}
	total := decimal.Zero
	ids := map[int64]bool{}
	keys := map[string]bool{}
	for _, r := range rows {
		if r.ID <= 0 || ids[r.ID] {
			return errors.New("invalid/duplicate source redemption row identity")
		}
		ids[r.ID] = true
		if r.Key == "" || len(r.Key) > 32 || strings.TrimSpace(r.Key) != r.Key || keys[r.Key] {
			p.Findings = append(p.Findings, Finding{Code: "REDEMPTION_CODE_INTEGRITY_REQUIRED", Detail: fmt.Sprintf("redemption row %d has an invalid/duplicate presented code; code suppressed", r.ID)})
		}
		keys[r.Key] = true
		gift, err := QuotaToDecimal(r.Quota, per)
		if err != nil {
			return err
		}
		x := RedemptionObligation{SourceID: r.ID, CreatorID: r.UserID, UsedUserID: r.UsedBy, Status: r.Status, Quota: strconv.FormatInt(r.Quota, 10), GiftCNY: gift, CreatedAt: r.CreatedAt, RedeemedAt: r.RedeemedAt, ExpiresAt: r.ExpiresAt, Deleted: r.DeletedAt != nil}
		switch {
		case x.Deleted:
			x.Action = "archive-only-source-deleted-do-not-revive"
			p.HistoricalCounts["deleted_redemptions"]++
		case r.Status == 3:
			x.Action = "archive-only-credit-already-in-wallet-do-not-replay"
			p.HistoricalCounts["used_redemptions"]++
			if r.UsedBy <= 0 || r.RedeemedAt <= 0 {
				p.Findings = append(p.Findings, Finding{Code: "REDEMPTION_USED_PROVENANCE_REQUIRED", Detail: fmt.Sprintf("used redemption row %d lacks original redeemer/time", r.ID)})
			}
		case r.Status == 2:
			x.Action = "preserve-disabled-code-without-reactivation"
			p.Findings = append(p.Findings, Finding{Code: "DISABLED_REDEMPTION_DISPOSITION_REQUIRED", Detail: fmt.Sprintf("redemption row %d must remain unusable unless explicitly reviewed", r.ID)})
		case r.Status == 1 && r.ExpiresAt != 0 && r.ExpiresAt < p.ObservedAt.Unix():
			x.Action = "archive-only-source-expired-do-not-revive"
			p.HistoricalCounts["expired_redemptions"]++
		case r.Status == 1:
			x.Action = "preserve-unredeemed-gift-through-reviewed-native-grant-no-recharge-referral"
			// This is nominal SOURCE gift value, not target currency or approval.
			amount, err := decimal.NewFromString(gift)
			if err != nil {
				return err
			}
			total = total.Add(amount)
			p.Findings = append(p.Findings, Finding{Code: "UNREDEEMED_GIFT_MAPPING_REQUIRED", Detail: fmt.Sprintf("redemption row %d is still usable at the source snapshot; preserve exact gift and expiry, do not precredit or add native recharge affiliate reward", r.ID)})
			if r.Quota <= 0 {
				p.Findings = append(p.Findings, Finding{Code: "REDEMPTION_GIFT_VALUE_REQUIRED", Detail: fmt.Sprintf("available redemption row %d has nonpositive quota", r.ID)})
			}
		default:
			x.Action = "manual-source-state-review"
			p.Findings = append(p.Findings, Finding{Code: "UNKNOWN_REDEMPTION_STATE", Detail: fmt.Sprintf("redemption row %d has unrecognized source state", r.ID)})
		}
		p.Redemptions = append(p.Redemptions, x)
	}
	p.RedemptionGiftCNY = total.StringFixed(8)
	sort.Slice(p.Redemptions, func(i, j int) bool { return p.Redemptions[i].SourceID < p.Redemptions[j].SourceID })
	return nil
}
