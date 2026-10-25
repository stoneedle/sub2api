package newapi

import (
	"encoding/json"
	"fmt"
	"testing"
	"time"

	"github.com/Wei-Shaw/sub2api/internal/service"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func giftBundleFixture(t *testing.T) (Bundle, GiftMapping, UserMapping) {
	t.Helper()
	b, userMap := userBundleFixture(t)
	observed, err := time.Parse(time.RFC3339Nano, b.Inventory.ObservedAt)
	require.NoError(t, err)
	deleted := observed.Add(-time.Hour)
	rows := []sourceRedemption{
		{ID: 1, UserID: 3, Status: 1, Quota: 500000, CreatedAt: 1700000000},
		{ID: 2, UserID: 3, Status: 1, Quota: 1, CreatedAt: 1700000001},
		{ID: 3, UserID: 3, Status: 2, Quota: 500000, CreatedAt: 1700000002},
		{ID: 4, UserID: 3, Status: 1, Quota: 500000, CreatedAt: 1700000003, ExpiresAt: observed.Unix() - 1},
		{ID: 5, UserID: 3, Status: 3, Quota: 500000, CreatedAt: 1700000004, UsedBy: 1, RedeemedAt: observed.Unix() - 1},
		{ID: 6, UserID: 3, Status: 1, Quota: 500000, CreatedAt: 1700000005, DeletedAt: &deleted},
		{ID: 7, UserID: 3, Status: 1, Quota: 500000, CreatedAt: 1700000006, ExpiresAt: observed.Unix()},
	}
	b.Tables["redemptions"].rows = []json.RawMessage{}
	for _, r := range rows {
		r.Key = fmt.Sprintf("%032d", r.ID)
		raw, err := json.Marshal(r)
		require.NoError(t, err)
		b.Tables["redemptions"].rows = append(b.Tables["redemptions"].rows, raw)
	}
	b.Inventory.RowCounts["redemptions"] = int64(len(rows))
	m, err := GiftMappingTemplate(b)
	require.NoError(t, err)
	m.USDPerCNY = "0.14"
	userMap.BundleSHA256 = m.BundleSHA256
	return b, m, userMap
}

func TestGiftPlanPreservesBearerValueDisabledStateAndSourceExpirySecond(t *testing.T) {
	b, m, _ := giftBundleFixture(t)
	p, err := PlanGifts(b, m)
	require.NoError(t, err)
	require.True(t, p.Ready, "%+v", p.Findings)
	require.Len(t, p.Gifts, 4)
	assert.Len(t, p.Archived, 3)
	assert.Equal(t, "0.28000028", p.AvailableAmount)
	assert.Equal(t, service.RedeemTypeBalanceGift, p.Gifts[0].Native.Type)
	assert.Equal(t, int64(3), p.Gifts[0].CreatorID, "source issuer may be deleted; bearer gift is not issuer wallet credit")
	assert.Nil(t, p.Gifts[0].Native.UsedBy)
	assert.Equal(t, fmt.Sprintf("%032d", 1), p.Gifts[0].Native.Code)
	assert.Equal(t, time.Unix(1700000000, 0).UTC(), p.Gifts[0].CreatedAt)
	assert.Equal(t, "0.00000028", p.Gifts[1].Amount)
	assert.Equal(t, service.StatusDisabled, p.Gifts[2].Status)
	observed, err := time.Parse(time.RFC3339Nano, b.Inventory.ObservedAt)
	require.NoError(t, err)
	boundary := p.Gifts[3].Native
	require.NotNil(t, boundary.ExpiresAt)
	assert.Equal(t, observed.Add(time.Second), *boundary.ExpiresAt)
	assert.False(t, boundary.IsExpiredAt(observed.Add(999*time.Millisecond)))
	assert.True(t, boundary.IsExpiredAt(observed.Add(time.Second)))
	report, err := json.Marshal(p)
	require.NoError(t, err)
	for _, g := range p.Gifts {
		assert.NotContains(t, string(report), g.Native.Code)
	}
}

func TestGiftPlanRequiresReviewedExactFXAndRejectsInvalidRights(t *testing.T) {
	for _, tc := range []struct {
		name      string
		change    func(*Bundle, *GiftMapping)
		wantError bool
		want      string
	}{
		{"missing FX", func(_ *Bundle, m *GiftMapping) { m.USDPerCNY = "" }, false, "EXPLICIT_FX_REQUIRED"},
		{"wrong source", func(_ *Bundle, m *GiftMapping) { m.BundleSHA256 = "other" }, true, "fingerprint"},
		{"source quantum lost", func(_ *Bundle, m *GiftMapping) { m.USDPerCNY = "0.00000001" }, true, "exactly representable"},
		{"zero gift", func(b *Bundle, _ *GiftMapping) {
			var r sourceRedemption
			require.NoError(t, json.Unmarshal(b.Tables["redemptions"].rows[0], &r))
			r.Quota = 0
			raw, err := json.Marshal(r)
			require.NoError(t, err)
			b.Tables["redemptions"].rows[0] = raw
		}, false, "REDEMPTION_GIFT_VALUE_REQUIRED"},
		{"invalid creation", func(b *Bundle, _ *GiftMapping) {
			var r sourceRedemption
			require.NoError(t, json.Unmarshal(b.Tables["redemptions"].rows[0], &r))
			r.CreatedAt = 0
			raw, err := json.Marshal(r)
			require.NoError(t, err)
			b.Tables["redemptions"].rows[0] = raw
		}, false, "GIFT_SOURCE_TIME_REQUIRED"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			b, m, _ := giftBundleFixture(t)
			tc.change(&b, &m)
			if tc.name != "wrong source" {
				var err error
				m.BundleSHA256, err = b.Fingerprint()
				require.NoError(t, err)
			}
			p, err := PlanGifts(b, m)
			if tc.wantError {
				require.ErrorContains(t, err, tc.want)
				return
			}
			require.NoError(t, err)
			assert.False(t, p.Ready)
			codes := []string{}
			for _, f := range p.Findings {
				codes = append(codes, f.Code)
			}
			assert.Contains(t, codes, tc.want)
		})
	}
}
