package newapi

import (
	"encoding/json"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func obligationRows(t *testing.T, b *Bundle, table string, rows ...any) {
	t.Helper()
	b.Tables[table] = []json.RawMessage{}
	for _, row := range rows {
		raw, err := json.Marshal(row)
		require.NoError(t, err)
		b.Tables[table] = append(b.Tables[table], raw)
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

func TestObligationPlanDoesNotReplayPaymentsOrHistoricalReferralCredit(t *testing.T) {
	b, _ := userBundleFixture(t)
	for i, state := range []string{"success", "pending", "expired", "failed"} {
		raw, err := json.Marshal(map[string]any{"id": i + 1, "user_id": 1, "trade_no": "source-order-" + state, "payment_provider": "alipay", "amount": 500000, "status": state, "alipay": map[string]any{"amount_cents": 125, "query_until": 1}})
		require.NoError(t, err)
		b.Tables["top_ups"] = append(b.Tables["top_ups"], raw)
	}
	b.Inventory.RowCounts["top_ups"] = 4
	obligationRows(t, &b, "tasks", map[string]any{"id": 7, "user_id": 1, "status": "IN_PROGRESS", "platform": "old-plugin", "quota": 100, "private_data": map[string]any{"wallet_pre_consumed_principal": 60, "key": "SECRET-TASK-CREDENTIAL", "result_url": "https://example.test/?secret=DO-NOT-EXPORT"}}, sourceGeneration{ID: 8, UserID: 1, Status: "SUCCESS", Quota: 100})
	obligationRows(t, &b, "system_tasks", map[string]any{"id": 1, "type": "async_task_poll", "status": "running", "payload": "SECRET-PAYLOAD"}, map[string]any{"id": 2, "type": "model_update", "status": "succeeded"})
	var owner map[string]any
	require.NoError(t, json.Unmarshal(b.Tables["users"][0], &owner))
	owner["inviter_id"] = 2
	owner["aff_history"] = 500000
	raw, err := json.Marshal(owner)
	require.NoError(t, err)
	b.Tables["users"][0] = raw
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
	assert.NotContains(t, string(raw), owner["password"].(string))
	assert.Contains(t, plan.Stage, "NOT an entitlement import")
}
