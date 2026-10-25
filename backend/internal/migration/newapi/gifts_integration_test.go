//go:build integration

package newapi

import (
	"bytes"
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"sort"
	"sync"
	"testing"
	"time"

	"entgo.io/ent/dialect"
	entsql "entgo.io/ent/dialect/sql"
	"github.com/Wei-Shaw/sub2api/ent"
	"github.com/Wei-Shaw/sub2api/internal/handler"
	"github.com/Wei-Shaw/sub2api/internal/repository"
	"github.com/Wei-Shaw/sub2api/internal/server/middleware"
	"github.com/Wei-Shaw/sub2api/internal/service"
	"github.com/gin-gonic/gin"
	"github.com/lib/pq"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestNativeImportedGiftHTTPRedemptionPreservesMoneyWithoutRechargeRebate(t *testing.T) {
	ctx, db := nativeMigrationTarget(t)
	client := ent.NewClient(ent.Driver(entsql.OpenDB(dialect.Postgres, db)))
	tables := []string{"users", "auth_identities", "redeem_codes", "user_affiliates", "user_affiliate_ledger", "settings"}
	before := map[string]int{}
	for _, table := range tables {
		var n int
		require.NoError(t, db.QueryRowContext(ctx, "SELECT count(*) FROM "+table).Scan(&n))
		before[table] = n
	}
	require.Zero(t, before["users"])
	require.Zero(t, before["redeem_codes"])
	var userIDs, codeIDs []int64
	t.Cleanup(func() {
		cleanup := context.Background()
		_, err := db.ExecContext(cleanup, "DELETE FROM redeem_codes WHERE id=ANY($1)", pq.Array(codeIDs))
		require.NoError(t, err)
		_, err = db.ExecContext(cleanup, "DELETE FROM users WHERE id=ANY($1) AND email=ANY($2)", pq.Array(userIDs), pq.Array([]string{"migration-owner@example.test", "migration-disabled@example.test"}))
		require.NoError(t, err)
		for _, table := range tables {
			var n int
			require.NoError(t, db.QueryRowContext(cleanup, "SELECT count(*) FROM "+table).Scan(&n))
			assert.Equal(t, before[table], n, "preserve native %s", table)
		}
	})
	b, m, userMap := giftBundleFixture(t)
	observed := time.Now().UTC().Add(-time.Hour).Truncate(time.Second)
	b.Inventory.ObservedAt = observed.Format(time.RFC3339Nano)
	for i, raw := range b.Tables["redemptions"].rows {
		var r sourceRedemption
		require.NoError(t, json.Unmarshal(raw, &r))
		if r.ID == 4 {
			r.ExpiresAt = observed.Unix() - 1
		}
		if r.ID == 7 {
			r.ExpiresAt = observed.Unix()
		}
		if r.DeletedAt != nil {
			d := observed.Add(-time.Hour)
			r.DeletedAt = &d
		}
		value, err := json.Marshal(r)
		require.NoError(t, err)
		b.Tables["redemptions"].rows[i] = value
	}
	hash, err := b.Fingerprint()
	require.NoError(t, err)
	m.BundleSHA256 = hash
	userMap.BundleSHA256 = m.BundleSHA256
	m.USDPerCNY = "1"
	userMap.USDPerCNY = "1" // fictional fixture units, not approved FX
	users, err := ImportUsers(ctx, db, b, userMap, true)
	require.NoError(t, err)
	for _, id := range users.UserIDs {
		userIDs = append(userIDs, id)
	}
	holderID, inviterID := users.UserIDs[1], users.UserIDs[2]
	checked, err := ImportGifts(ctx, db, b, m, false)
	require.NoError(t, err)
	assert.True(t, checked.Verified)
	assert.False(t, checked.Committed)
	var n int
	require.NoError(t, db.QueryRowContext(ctx, "SELECT count(*) FROM redeem_codes").Scan(&n))
	assert.Zero(t, n)
	imported, err := ImportGifts(ctx, db, b, m, true)
	require.NoError(t, err)
	require.True(t, imported.Committed)
	assert.Len(t, imported.GiftIDs, 4)
	assert.Len(t, imported.Archived, 3)
	for _, id := range imported.GiftIDs {
		codeIDs = append(codeIDs, id)
	}
	verified, err := VerifyGifts(ctx, db, b, m)
	require.NoError(t, err)
	assert.True(t, verified.Verified)
	assert.Equal(t, imported.GiftIDs, verified.GiftIDs)
	_, err = ImportGifts(ctx, db, b, m, true)
	require.ErrorContains(t, err, "not empty")
	var balance string
	require.NoError(t, db.QueryRowContext(ctx, "SELECT balance::text FROM users WHERE id=$1", holderID).Scan(&balance))
	assert.Equal(t, "1.00000200", balance, "import must reserve rights, never precredit issuer/holder")
	// Enable real native affiliate logic only inside an uncommitted settings
	// transaction. It sees the fixture flags; no actual setting is changed.
	configTx, err := client.Tx(ctx)
	require.NoError(t, err)
	defer configTx.Rollback()
	settingRepo := repository.NewSettingRepository(configTx.Client())
	require.NoError(t, settingRepo.SetMultiple(ctx, map[string]string{service.SettingKeyAffiliateEnabled: "true", service.SettingKeyAffiliateRebateRate: "10", service.SettingKeyAffiliateRebateFreezeHours: "0", service.SettingKeyAffiliateRebateDurationDays: "0", service.SettingKeyAffiliateRebatePerInviteeCap: "0"}))
	affiliateRepo := repository.NewAffiliateRepository(client, db)
	bound, err := affiliateRepo.BindInviter(ctx, holderID, inviterID)
	require.NoError(t, err)
	require.True(t, bound)
	affiliates := service.NewAffiliateService(affiliateRepo, service.NewSettingService(settingRepo, nil), nil, nil)
	require.True(t, affiliates.IsEnabled(ctx))
	codeRepo := repository.NewRedeemCodeRepository(client)
	redeem := service.NewRedeemService(codeRepo, repository.NewUserRepository(client, db), nil, nil, nil, client, nil, affiliates)
	api := handler.NewRedeemHandler(redeem)
	engine := gin.New()
	engine.Use(func(c *gin.Context) {
		c.Set(string(middleware.ContextKeyUser), middleware.AuthSubject{UserID: holderID, Concurrency: 1})
	})
	engine.POST("/redeem", api.Redeem)
	engine.GET("/redeem/history", api.GetHistory)
	plan, err := PlanGifts(b, m)
	require.NoError(t, err)
	response := httptest.NewRecorder()
	engine.ServeHTTP(response, httptest.NewRequest(http.MethodPost, "/redeem", bytes.NewBufferString(`{"code":"`+plan.Gifts[0].Native.Code+`"}`)))
	require.Equal(t, http.StatusOK, response.Code, response.Body.String())
	assert.Contains(t, response.Body.String(), `"type":"balance_gift"`)
	require.NoError(t, db.QueryRowContext(ctx, "SELECT balance::text FROM users WHERE id=$1", holderID).Scan(&balance))
	assert.Equal(t, "2.00000200", balance)
	_, err = VerifyGifts(ctx, db, b, m)
	require.ErrorContains(t, err, "amount/state/provenance mismatch", "preactivation verifier must not treat consumed credit as a fresh unused right")
	_, err = redeem.Redeem(ctx, holderID, plan.Gifts[0].Native.Code)
	require.ErrorIs(t, err, service.ErrRedeemCodeUsed)
	_, err = redeem.Redeem(ctx, holderID, plan.Gifts[1].Native.Code)
	require.NoError(t, err)
	require.NoError(t, db.QueryRowContext(ctx, "SELECT balance::text FROM users WHERE id=$1", holderID).Scan(&balance))
	assert.Equal(t, "2.00000400", balance)
	_, err = redeem.Redeem(ctx, holderID, plan.Gifts[2].Native.Code)
	require.ErrorIs(t, err, service.ErrRedeemCodeUsed, "disabled source gift stays unusable")
	_, err = redeem.Redeem(ctx, holderID, plan.Gifts[3].Native.Code)
	require.ErrorIs(t, err, service.ErrRedeemCodeExpired, "snapshot-second boundary is now legitimately expired")
	// Use the existing native 32-character generator/issuance path too.
	generated, err := redeem.GenerateCodes(ctx, service.GenerateCodesRequest{Count: 1, Type: service.RedeemTypeBalanceGift, Value: 0.25})
	require.NoError(t, err)
	require.Len(t, generated, 1)
	assert.Len(t, generated[0].Code, 32)
	concurrent, err := codeRepo.GetByCode(ctx, generated[0].Code)
	require.NoError(t, err)
	codeIDs = append(codeIDs, concurrent.ID)
	start := make(chan struct{})
	statuses := make(chan int, 2)
	var wg sync.WaitGroup
	for i := 0; i < 2; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			<-start
			w := httptest.NewRecorder()
			engine.ServeHTTP(w, httptest.NewRequest(http.MethodPost, "/redeem", bytes.NewBufferString(`{"code":"`+concurrent.Code+`"}`)))
			statuses <- w.Code
		}()
	}
	close(start)
	wg.Wait()
	close(statuses)
	codes := []int{}
	for status := range statuses {
		codes = append(codes, status)
	}
	sort.Ints(codes)
	assert.Equal(t, []int{200, 409}, codes)
	require.NoError(t, db.QueryRowContext(ctx, "SELECT balance::text FROM users WHERE id=$1", holderID).Scan(&balance))
	assert.Equal(t, "2.25000400", balance)
	var rebate string
	require.NoError(t, db.QueryRowContext(ctx, "SELECT aff_history_quota::text FROM user_affiliates WHERE user_id=$1", inviterID).Scan(&rebate))
	assert.Equal(t, "0.00000000", rebate)
	require.NoError(t, db.QueryRowContext(ctx, "SELECT count(*) FROM user_affiliate_ledger WHERE user_id=$1", inviterID).Scan(&n))
	assert.Zero(t, n)
	recharged, err := codeRepo.SumPositiveBalanceByUser(ctx, holderID)
	require.NoError(t, err)
	assert.Zero(t, recharged, "gift is not a paid recharge in native history totals")
	history := httptest.NewRecorder()
	engine.ServeHTTP(history, httptest.NewRequest(http.MethodGet, "/redeem/history?page=1&page_size=20", nil))
	require.Equal(t, http.StatusOK, history.Code)
	assert.Contains(t, history.Body.String(), `"type":"balance_gift"`)
	assert.NotContains(t, history.Body.String(), "newapi gift source=")
	invalid := &service.RedeemCode{Code: "native-invalid-gift", Type: service.RedeemTypeBalanceGift, Value: -1, Status: service.StatusUnused}
	require.Error(t, redeem.CreateCode(ctx, invalid))
	require.NoError(t, codeRepo.Create(ctx, invalid))
	codeIDs = append(codeIDs, invalid.ID)
	_, err = redeem.Redeem(ctx, holderID, invalid.Code)
	require.Error(t, err)
	rejected, err := codeRepo.GetByID(ctx, invalid.ID)
	require.NoError(t, err)
	assert.Equal(t, service.StatusUnused, rejected.Status)
	assert.Nil(t, rejected.UsedBy)
	// A regular native balance code still earns real commission: a zero gift
	// rebate is not merely caused by disabled settings or an inert affiliate stub.
	paid := &service.RedeemCode{Code: "native-paid-control", Type: service.RedeemTypeBalance, Value: 1, Status: service.StatusUnused}
	require.NoError(t, redeem.CreateCode(ctx, paid))
	codeIDs = append(codeIDs, paid.ID)
	_, err = redeem.Redeem(ctx, holderID, paid.Code)
	require.NoError(t, err)
	require.NoError(t, db.QueryRowContext(ctx, "SELECT aff_history_quota::text FROM user_affiliates WHERE user_id=$1", inviterID).Scan(&rebate))
	assert.Equal(t, "0.10000000", rebate)
	recharged, err = codeRepo.SumPositiveBalanceByUser(ctx, holderID)
	require.NoError(t, err)
	assert.Equal(t, 1.0, recharged)
	// Force a genuine late SQL overflow AFTER Use(status='used'). Both code and
	// wallet must roll back; restored same code then succeeds exactly once.
	overflow := &service.RedeemCode{Code: "native-gift-overflow", Type: service.RedeemTypeBalanceGift, Value: 1, Status: service.StatusUnused}
	require.NoError(t, redeem.CreateCode(ctx, overflow))
	codeIDs = append(codeIDs, overflow.ID)
	require.NoError(t, db.QueryRowContext(ctx, "SELECT balance::text FROM users WHERE id=$1", holderID).Scan(&balance))
	assert.Equal(t, "3.25000400", balance)
	_, err = db.ExecContext(ctx, "UPDATE users SET balance=999999999999.99999999 WHERE id=$1", holderID)
	require.NoError(t, err)
	_, err = redeem.Redeem(ctx, holderID, overflow.Code)
	var pgErr *pq.Error
	require.ErrorAs(t, err, &pgErr)
	assert.Equal(t, pq.ErrorCode("22003"), pgErr.Code)
	unused, err := codeRepo.GetByID(ctx, overflow.ID)
	require.NoError(t, err)
	assert.Equal(t, service.StatusUnused, unused.Status)
	assert.Nil(t, unused.UsedBy)
	var failedBalance string
	require.NoError(t, db.QueryRowContext(ctx, "SELECT balance::text FROM users WHERE id=$1", holderID).Scan(&failedBalance))
	assert.Equal(t, "999999999999.99999999", failedBalance)
	_, err = db.ExecContext(ctx, "UPDATE users SET balance=$1::numeric WHERE id=$2", balance, holderID)
	require.NoError(t, err)
	_, err = redeem.Redeem(ctx, holderID, overflow.Code)
	require.NoError(t, err)
	require.NoError(t, db.QueryRowContext(ctx, "SELECT balance::text FROM users WHERE id=$1", holderID).Scan(&balance))
	assert.Equal(t, "4.25000400", balance)
	require.NoError(t, db.QueryRowContext(ctx, "SELECT aff_history_quota::text FROM user_affiliates WHERE user_id=$1", inviterID).Scan(&rebate))
	assert.Equal(t, "0.10000000", rebate)
	require.NoError(t, configTx.Rollback())
}
