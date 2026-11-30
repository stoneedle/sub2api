package newapi

import (
	"encoding/json"
	"fmt"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func obligationRows(t *testing.T, b *Bundle, table string, rows ...any) {
	t.Helper()
	b.Tables[table].rows = []json.RawMessage{}
	for _, row := range rows {
		raw, err := json.Marshal(row)
		require.NoError(t, err)
		b.Tables[table].rows = append(b.Tables[table].rows, raw)
	}
	b.Inventory.RowCounts[table] = int64(len(rows))
}

func TestMediaPlanPreservesTaskArtifactsPastLegacyExpiryWithoutInventingAccess(t *testing.T) {
	b, _ := userBundleFixture(t)
	taskID := int64(7)
	missingTask := int64(999)
	obligationRows(t, &b, "tasks", sourceGeneration{ID: 7, UserID: 1, Status: "SUCCESS"})
	makeAsset := func(id int64, user int64, task *int64, expires int64, state string) sourceMediaAsset {
		return sourceMediaAsset{ID: id, AssetID: "asset-" + strings.Repeat("x", int(id)), UserID: user, TaskID: task, State: state, ObjectKey: "object-" + strings.Repeat("x", int(id)), Size: 4, SHA256: strings.Repeat("a", 64), MimeType: "image/png", Kind: "image", ObjectCreatedAt: 1, ExpiresAt: expires}
	}
	obligationRows(t, &b, "media_assets", makeAsset(1, 1, &taskID, 1, "ready"), makeAsset(2, 1, nil, 1, "ready"), makeAsset(3, 1, nil, 2000000000, "ready"), makeAsset(4, 1, &taskID, 0, "pending"), makeAsset(5, 1, &missingTask, 1, "ready"), makeAsset(6, 3, &missingTask, 1, "ready"))
	plan, err := PlanMedia(b)
	require.NoError(t, err)
	require.True(t, plan.Ready, "pending review does not prevent read-only preservation of already ready objects")
	require.Len(t, plan.Transfers, 4)
	assert.Equal(t, "task-owned-no-expiry", plan.Transfers[0].Lifetime)
	assert.Equal(t, "until-source-expires-at", plan.Transfers[1].Lifetime)
	assert.False(t, plan.Transfers[2].TaskRecordPresent, "missing task history does not revoke an owner-scoped source asset")
	assert.True(t, plan.Transfers[3].OwnerDeleted, "archive retains deleted-owner provenance without restoring runtime access")
	assert.Equal(t, 1, plan.OtherStates["not_available_at_snapshot"])
	require.Len(t, plan.Findings, 1)
	assert.Equal(t, "PENDING_MEDIA_REVIEW", plan.Findings[0].Code)
	// A present task with a different owner is not the same as absent history.
	obligationRows(t, &b, "tasks", sourceGeneration{ID: 7, UserID: 2, Status: "SUCCESS"})
	plan, err = PlanMedia(b)
	require.NoError(t, err)
	assert.False(t, plan.Ready)
	assert.Equal(t, "MEDIA_TASK_OWNER_CONFLICT", plan.Findings[0].Code)
}

func TestRedemptionObligationsPreserveUnclaimedGiftWithoutReplayingUsedCredit(t *testing.T) {
	b, _ := userBundleFixture(t)
	observed, err := time.Parse(time.RFC3339Nano, b.Inventory.ObservedAt)
	require.NoError(t, err)
	row := func(id int, status int, quota, expiry int64) map[string]any {
		return map[string]any{"id": id, "user_id": 1, "key": fmt.Sprintf("SECRET-REDEEM-CODE-%d", id), "name": "SECRET-NAME", "quota": quota, "status": status, "expired_time": expiry, "created_time": 1}
	}
	used := row(5, 3, 500000, 0)
	used["used_user_id"] = 1
	used["redeemed_time"] = observed.Unix() - 1
	deleted := row(6, 1, 500000, 0)
	deleted["deleted_at"] = observed
	obligationRows(t, &b, "redemptions", deleted, used, row(4, 2, 500000, 0), row(3, 1, 500000, observed.Unix()-1), row(2, 1, 1, observed.Unix()), row(1, 1, 500000, 0), row(7, 1, 500000, -1))
	plan, err := PlanObligations(b)
	require.NoError(t, err)
	require.Len(t, plan.Redemptions, 7)
	assert.Equal(t, "1.00000200", plan.RedemptionGiftCNY, "only unredeemed source gift, including exact-expiry-second boundary")
	assert.Equal(t, "preserve-unredeemed-gift-through-reviewed-native-grant-no-recharge-referral", plan.Redemptions[0].Action)
	assert.Equal(t, "0.00000200", plan.Redemptions[1].GiftCNY)
	assert.Equal(t, "archive-only-source-expired-do-not-revive", plan.Redemptions[2].Action)
	assert.Equal(t, "preserve-disabled-code-without-reactivation", plan.Redemptions[3].Action)
	assert.Equal(t, "archive-only-credit-already-in-wallet-do-not-replay", plan.Redemptions[4].Action)
	assert.Equal(t, "archive-only-source-deleted-do-not-revive", plan.Redemptions[5].Action)
	assert.Equal(t, "archive-only-source-expired-do-not-revive", plan.Redemptions[6].Action, "nonzero negative expiry also fails SOURCE Redeem")
	assert.Equal(t, 2, plan.HistoricalCounts["expired_redemptions"])
	assert.Equal(t, 1, plan.HistoricalCounts["used_redemptions"])
	codes := []string{}
	for _, f := range plan.Findings {
		codes = append(codes, f.Code)
	}
	assert.ElementsMatch(t, []string{"UNREDEEMED_GIFT_MAPPING_REQUIRED", "UNREDEEMED_GIFT_MAPPING_REQUIRED", "DISABLED_REDEMPTION_DISPOSITION_REQUIRED"}, codes)
	raw, err := json.Marshal(plan)
	require.NoError(t, err)
	assert.NotContains(t, string(raw), "SECRET-", "codes are bearer credentials, not reporting fields")
	assert.Contains(t, plan.Stage, "NOT an entitlement import")
}

func TestRedemptionObligationsDoNotHideInvalidCodesOrUsedProvenance(t *testing.T) {
	b, _ := userBundleFixture(t)
	obligationRows(t, &b, "redemptions",
		map[string]any{"id": 1, "user_id": 1, "key": "duplicate-secret", "status": 1, "quota": 0},
		map[string]any{"id": 2, "user_id": 1, "key": "duplicate-secret", "status": 1, "quota": 500000},
		map[string]any{"id": 3, "user_id": 1, "key": "used-secret", "status": 3, "quota": 500000},
		map[string]any{"id": 4, "user_id": 1, "key": "unknown-secret", "status": 42, "quota": 500000},
	)
	plan, err := PlanObligations(b)
	require.NoError(t, err)
	codes := []string{}
	for _, f := range plan.Findings {
		codes = append(codes, f.Code)
	}
	for _, code := range []string{"REDEMPTION_CODE_INTEGRITY_REQUIRED", "REDEMPTION_GIFT_VALUE_REQUIRED", "REDEMPTION_USED_PROVENANCE_REQUIRED", "UNKNOWN_REDEMPTION_STATE"} {
		assert.Contains(t, codes, code)
	}
	raw, err := json.Marshal(plan)
	require.NoError(t, err)
	assert.NotContains(t, string(raw), "secret")
	obligationRows(t, &b, "redemptions", map[string]any{"id": 1}, map[string]any{"id": 1})
	_, err = PlanObligations(b)
	require.ErrorContains(t, err, "invalid/duplicate source redemption row identity")
}

func TestObligationPlanDoesNotReplayPaymentsOrHistoricalReferralCredit(t *testing.T) {
	b, _ := userBundleFixture(t)
	for i, state := range []string{"success", "pending", "expired", "failed"} {
		raw, err := json.Marshal(map[string]any{"id": i + 1, "user_id": 1, "trade_no": "source-order-" + state, "payment_provider": "alipay", "amount": 500000, "status": state, "alipay": map[string]any{"amount_cents": 125, "query_until": 1}})
		require.NoError(t, err)
		b.Tables["top_ups"].rows = append(b.Tables["top_ups"].rows, raw)
	}
	b.Inventory.RowCounts["top_ups"] = 4
	obligationRows(t, &b, "tasks", map[string]any{"id": 7, "user_id": 1, "status": "IN_PROGRESS", "platform": "old-plugin", "quota": 100, "private_data": map[string]any{"wallet_pre_consumed_principal": 60, "key": "SECRET-TASK-CREDENTIAL", "result_url": "https://example.test/?secret=DO-NOT-EXPORT"}}, sourceGeneration{ID: 8, UserID: 1, Status: "SUCCESS", Quota: 100})
	obligationRows(t, &b, "system_tasks", map[string]any{"id": 1, "type": "async_task_poll", "status": "running", "payload": "SECRET-PAYLOAD"}, map[string]any{"id": 2, "type": "model_update", "status": "succeeded"})
	var owner map[string]any
	require.NoError(t, json.Unmarshal(b.Tables["users"].rows[0], &owner))
	owner["inviter_id"] = 2
	owner["aff_history"] = 500000
	raw, err := json.Marshal(owner)
	require.NoError(t, err)
	b.Tables["users"].rows[0] = raw
	plan, err := PlanObligations(b)
	require.NoError(t, err)
	require.Len(t, plan.Payments, 4)
	assert.Equal(t, "archive-only-already-in-wallet-do-not-recredit", plan.Payments[0].Action)
	assert.Equal(t, "1.00000000", plan.Payments[0].CreditedCNY)
	assert.Equal(t, int64(125), plan.Payments[0].AmountCents, "provider payment cents and fixed wallet credit are distinct facts")
	assert.Equal(t, "provider-reconciliation-and-callback-owner-required", plan.Payments[2].Action, "expired can still receive source payment success, even after query_until")
	require.Len(t, plan.Inflight, 1)
	assert.Equal(t, "100", plan.Inflight[0].ReservedQuota)
	assert.Equal(t, "60", plan.Inflight[0].ReservedPrincipal)
	assert.Equal(t, 1, plan.ActiveJobs["async_task_poll"])
	require.Len(t, plan.Referral, 1)
	assert.Equal(t, "1.00000000", plan.Referral[0].HistoricalCreditedCNY)
	assert.Equal(t, "1.20000000", plan.Referral[0].PrincipalCNY)
	codes := []string{}
	for _, f := range plan.Findings {
		codes = append(codes, f.Code)
	}
	assert.ElementsMatch(t, []string{"PAYMENT_CALLBACK_OWNERSHIP_REQUIRED", "PAYMENT_CALLBACK_OWNERSHIP_REQUIRED", "GENERATION_DRAIN_REQUIRED", "DURABLE_JOB_DRAIN_REQUIRED", "FUTURE_PRINCIPAL_REFERRAL_POLICY_REQUIRED"}, codes)
	raw, err = json.Marshal(plan)
	require.NoError(t, err)
	assert.NotContains(t, string(raw), "SECRET-")
	assert.NotContains(t, string(raw), "DO-NOT-EXPORT")
	password, ok := owner["password"].(string)
	require.True(t, ok)
	assert.NotContains(t, string(raw), password)
	assert.Contains(t, plan.Stage, "NOT an entitlement import")
}
