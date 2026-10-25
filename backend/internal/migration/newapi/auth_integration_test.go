//go:build integration

package newapi

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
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
	"github.com/tidwall/gjson"
)

func TestNativeLocalAuthTransactionAndVerifiedHTTPPasswordLifecycle(t *testing.T) {
	ctx, db := nativeMigrationTarget(t)
	cfg := nativeMigrationTargetConfig(t)
	client := ent.NewClient(ent.Driver(entsql.OpenDB(dialect.Postgres, db)))
	repo := repository.NewSettingRepository(client)
	before, err := repo.GetAll(ctx)
	require.NoError(t, err)
	require.Empty(t, before[service.SettingKeySMTPHost], "no synthetic mail fixture may replace an active development service")
	original := map[string]*service.Setting{}
	for _, key := range append(append(authSettingKeys(), smtpSettingKeys()...), service.SettingKeyDefaultBalance, service.SettingKeyAuthSourceDefaultEmailGrantOnFirstBind) {
		row, err := repo.Get(ctx, key)
		if !errors.Is(err, service.ErrSettingNotFound) {
			require.NoError(t, err)
		}
		original[key] = row
	}
	rdb := repository.InitRedis(cfg)
	require.NoError(t, rdb.Ping(ctx).Err())
	require.Equal(t, 2, cfg.Redis.DB)
	mailCache := repository.NewEmailCache(rdb)
	refreshCache := repository.NewRefreshTokenCache(rdb)
	var userIDs []int64
	var families []string
	emails := []string{"migration.auth@example.test", "migration.auth+alias@example.test", "migration.denied@outside.test"}
	var existingFixtures int
	require.NoError(t, db.QueryRowContext(ctx, "SELECT count(*) FROM users WHERE email=ANY($1)", pq.Array(emails)).Scan(&existingFixtures))
	require.Zero(t, existingFixtures)
	t.Cleanup(func() {
		ctx := context.Background()
		for _, family := range families {
			require.NoError(t, refreshCache.DeleteTokenFamily(ctx, family))
		}
		for _, id := range userIDs {
			require.NoError(t, refreshCache.DeleteUserRefreshTokens(ctx, id))
		}
		for _, email := range emails {
			require.NoError(t, mailCache.DeleteVerificationCode(ctx, email))
			require.NoError(t, mailCache.DeletePasswordResetToken(ctx, email))
		}
		require.NoError(t, rdb.Close())
		_, err := db.ExecContext(ctx, "DELETE FROM users WHERE email=ANY($1)", pq.Array(emails))
		require.NoError(t, err)
		for key, row := range original {
			if row == nil {
				require.NoError(t, repo.Delete(ctx, key))
			} else {
				_, err := db.ExecContext(ctx, "UPDATE settings SET value=$1,updated_at=$2 WHERE id=$3 AND key=$4", row.Value, row.UpdatedAt, row.ID, key)
				require.NoError(t, err)
			}
		}
		after, err := repo.GetAll(ctx)
		require.NoError(t, err)
		assert.Equal(t, before, after, "restore original auth, grants and mail rows; no synthetic SMTP credentials or registration settings remain")
	})
	b, m := authBundleFixture(t, map[string]string{
		"EmailVerificationEnabled": "true", "EmailDomainRestrictionEnabled": "true", "EmailDomainWhitelist": "example.test",
		"SMTPServer": "mail.example.test", "SMTPPort": "587", "SMTPAccount": "fixture@example.test", "SMTPFrom": "fixture@example.test",
		"SMTPToken": "synthetic-auth-mail-password", "SMTPStartTLSEnabled": "true",
	})
	prepared, err := PrepareAuthMapping(ctx, db, b, cfg)
	require.NoError(t, err)
	assert.Empty(t, prepared.AccountPolicy, "fact capture does not auto-approve account lifecycle changes")
	m = *prepared
	m.AccountPolicy = nativeEmailLifecyclePolicy
	_, err = ImportAuth(ctx, db, b, m, cfg, true)
	require.ErrorContains(t, err, "reviewed configured SMTP")
	after, err := repo.GetAll(ctx)
	require.NoError(t, err)
	assert.Equal(t, before, after, "late SMTP dependency failure rolls back all seven auth writes")
	// Install only a configured synthetic mail record through its real owner.
	// No send/probe function or network mail transport is invoked anywhere.
	smtpMap, err := PrepareSMTPMapping(ctx, db, b)
	require.NoError(t, err)
	smtpMap.AuthenticationPolicy = "native-plain"
	_, err = ImportSMTP(ctx, db, b, *smtpMap, true)
	require.NoError(t, err)
	prepared, err = PrepareAuthMapping(ctx, db, b, cfg)
	require.NoError(t, err)
	m = *prepared
	m.AccountPolicy = nativeEmailLifecyclePolicy
	mailOnly, err := repo.GetAll(ctx)
	require.NoError(t, err)
	checked, err := ImportAuth(ctx, db, b, m, cfg, false)
	require.NoError(t, err)
	assert.False(t, checked.Committed)
	assert.True(t, checked.MailChecked)
	assert.False(t, checked.DeliveryTested)
	after, err = repo.GetAll(ctx)
	require.NoError(t, err)
	assert.Equal(t, mailOnly, after)
	// Drift even from an absent key to explicit false must not be overwritten.
	drift := "true"
	if mailOnly[service.SettingKeyRegistrationEnabled] == "true" {
		drift = "false"
	}
	require.NoError(t, repo.Set(ctx, service.SettingKeyRegistrationEnabled, drift))
	_, err = ImportAuth(ctx, db, b, m, cfg, true)
	require.ErrorContains(t, err, "changed after mapping preparation")
	if value, exists := mailOnly[service.SettingKeyRegistrationEnabled]; exists {
		require.NoError(t, repo.Set(ctx, service.SettingKeyRegistrationEnabled, value))
	} else {
		require.NoError(t, repo.Delete(ctx, service.SettingKeyRegistrationEnabled))
	}
	// A separate native gift/default owner is never reset to make auth fit.
	require.NoError(t, repo.Set(ctx, service.SettingKeyDefaultBalance, "1"))
	_, err = ImportAuth(ctx, db, b, m, cfg, true)
	require.ErrorContains(t, err, "signup credit/subscription/concurrency")
	if value, exists := mailOnly[service.SettingKeyDefaultBalance]; exists {
		require.NoError(t, repo.Set(ctx, service.SettingKeyDefaultBalance, value))
	} else {
		require.NoError(t, repo.Delete(ctx, service.SettingKeyDefaultBalance))
	}
	after, err = repo.GetAll(ctx)
	require.NoError(t, err)
	assert.Equal(t, mailOnly, after, "no partial auth rows survive the late grant dependency failure")
	committed, err := ImportAuth(ctx, db, b, m, cfg, true)
	require.NoError(t, err)
	assert.True(t, committed.Committed)
	verified, err := VerifyAuth(ctx, db, b, m, cfg)
	require.NoError(t, err)
	assert.Equal(t, committed.AuthSHA256, verified.AuthSHA256)
	repeated, err := ImportAuth(ctx, db, b, m, cfg, true)
	require.NoError(t, err)
	assert.False(t, repeated.Committed)
	p, err := PlanAuth(b, m)
	require.NoError(t, err)
	expected := map[string]string{}
	for key, value := range mailOnly {
		expected[key] = value
	}
	for key, value := range authValues(p) {
		expected[key] = value
	}
	after, err = repo.GetAll(ctx)
	require.NoError(t, err)
	assert.Equal(t, expected, after, "write only seven local auth settings, not brand/routing/default-grant/payment settings")
	settings := service.NewSettingService(repo, cfg)
	users := repository.NewUserRepository(client, db)
	userService := service.NewUserService(users, repo, nil, nil)
	auth := service.NewAuthService(client, users, nil, refreshCache, cfg, settings, service.NewEmailService(repo, mailCache), nil, nil, nil, nil, nil, nil)
	h := handler.NewAuthHandler(cfg, auth, userService, settings, nil, nil, nil, nil)
	gin.SetMode(gin.TestMode)
	router := gin.New()
	router.POST("/api/v1/auth/register", h.Register)
	router.POST("/api/v1/auth/login", h.Login)
	router.POST("/api/v1/auth/reset-password", h.ResetPassword)
	router.GET("/api/v1/settings/public", handler.NewSettingHandler(settings, "migration-fixture").GetPublicSettings)
	router.GET("/session", gin.HandlerFunc(middleware.NewJWTAuthMiddleware(auth, userService, settings, nil)), func(c *gin.Context) { c.Status(204) })
	const password = "Synthetic-auth-password-42!"
	// HTTP inputs and code/cache state are explicit. These codes were seeded,
	// not delivered: no verification-code or password-reset send endpoint.
	for _, tc := range []struct {
		name, email, code, seed string
		want                    int
	}{
		{"missing verification", emails[0], "", "", 400},
		{"wrong verification", emails[0], "000000", "734291", 400},
		{"outside exact domain", emails[2], "734291", "734291", 400},
		{"verified signup", emails[0], "734291", "734291", 200},
		{"native alias uniqueness", emails[1], "734291", "734291", 409},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if tc.seed != "" {
				require.NoError(t, mailCache.SetVerificationCode(ctx, tc.email, &service.VerificationCodeData{Code: tc.seed, CreatedAt: time.Now(), ExpiresAt: time.Now().Add(time.Minute)}, time.Minute))
			}
			body, err := json.Marshal(map[string]string{"email": tc.email, "password": password, "verify_code": tc.code})
			require.NoError(t, err)
			req := httptest.NewRequest(http.MethodPost, "/api/v1/auth/register", strings.NewReader(string(body)))
			req.Header.Set("Content-Type", "application/json")
			response := httptest.NewRecorder()
			router.ServeHTTP(response, req)
			require.Equal(t, tc.want, response.Code, response.Body.String())
			if response.Code == 200 {
				userID := gjson.Get(response.Body.String(), "data.user.id").Int()
				userIDs = append(userIDs, userID)
				claims, err := auth.ValidateToken(gjson.Get(response.Body.String(), "data.access_token").String())
				require.NoError(t, err)
				assert.Equal(t, userID, claims.UserID)
				families = append(families, claims.SessionID)
				assert.NotEmpty(t, gjson.Get(response.Body.String(), "data.refresh_token").String())
			}
		})
	}
	require.Len(t, userIDs, 1)
	owner, err := users.GetByID(ctx, userIDs[0])
	require.NoError(t, err)
	assert.Zero(t, owner.Balance)
	assert.Equal(t, m.NativeConcurrency, owner.Concurrency)
	assert.False(t, owner.RestrictPublicGroups)
	assert.Empty(t, owner.AllowedGroups)
	var keys int
	require.NoError(t, db.QueryRowContext(ctx, "SELECT count(*) FROM api_keys WHERE user_id=$1", owner.ID).Scan(&keys))
	assert.Zero(t, keys, "manual Key creation is the reviewed native lifecycle")
	response := httptest.NewRecorder()
	router.ServeHTTP(response, httptest.NewRequest(http.MethodGet, "/api/v1/settings/public", nil))
	require.Equal(t, 200, response.Code)
	assert.True(t, gjson.Get(response.Body.String(), "data.registration_enabled").Bool())
	assert.True(t, gjson.Get(response.Body.String(), "data.email_verify_enabled").Bool())
	assert.True(t, gjson.Get(response.Body.String(), "data.password_reset_enabled").Bool())
	assert.NotContains(t, response.Body.String(), "synthetic-auth-mail-password")
	loginBody, err := json.Marshal(map[string]string{"email": owner.Email, "password": password})
	require.NoError(t, err)
	loginRequest := httptest.NewRequest(http.MethodPost, "/api/v1/auth/login", strings.NewReader(string(loginBody)))
	loginRequest.Header.Set("Content-Type", "application/json")
	response = httptest.NewRecorder()
	router.ServeHTTP(response, loginRequest)
	require.Equal(t, 200, response.Code)
	oldJWT := gjson.Get(response.Body.String(), "data.access_token").String()
	claims, err := auth.ValidateToken(oldJWT)
	require.NoError(t, err)
	families = append(families, claims.SessionID)
	request := httptest.NewRequest(http.MethodGet, "/session", nil)
	request.Header.Set("Authorization", "Bearer "+oldJWT)
	response = httptest.NewRecorder()
	router.ServeHTTP(response, request)
	require.Equal(t, 204, response.Code)
	const resetToken = "synthetic-one-time-reset-token"
	sum := sha256.Sum256([]byte(resetToken))
	require.NoError(t, mailCache.SetPasswordResetToken(ctx, owner.Email, &service.PasswordResetTokenData{Token: hex.EncodeToString(sum[:]), CreatedAt: time.Now()}, time.Minute))
	resetBody, err := json.Marshal(map[string]string{"email": owner.Email, "token": resetToken, "new_password": password + "changed"})
	require.NoError(t, err)
	for i, want := range []int{200, 400} {
		req := httptest.NewRequest(http.MethodPost, "/api/v1/auth/reset-password", strings.NewReader(string(resetBody)))
		req.Header.Set("Content-Type", "application/json")
		response = httptest.NewRecorder()
		router.ServeHTTP(response, req)
		require.Equal(t, want, response.Code, "one-time native reset attempt %d: %s", i, response.Body.String())
	}
	request = httptest.NewRequest(http.MethodGet, "/session", nil)
	request.Header.Set("Authorization", "Bearer "+oldJWT)
	response = httptest.NewRecorder()
	router.ServeHTTP(response, request)
	assert.Equal(t, 401, response.Code, "password reset invalidates the previous native JWT fingerprint")
	for _, tc := range []struct {
		password string
		want     int
	}{{password, 401}, {password + "changed", 200}} {
		body, err := json.Marshal(map[string]string{"email": owner.Email, "password": tc.password})
		require.NoError(t, err)
		req := httptest.NewRequest(http.MethodPost, "/api/v1/auth/login", strings.NewReader(string(body)))
		req.Header.Set("Content-Type", "application/json")
		response = httptest.NewRecorder()
		router.ServeHTTP(response, req)
		require.Equal(t, tc.want, response.Code)
		if tc.want == 200 {
			claims, err := auth.ValidateToken(gjson.Get(response.Body.String(), "data.access_token").String())
			require.NoError(t, err)
			assert.Equal(t, owner.ID, claims.UserID)
			families = append(families, claims.SessionID)
		}
	}
	require.NoError(t, repo.Set(ctx, service.SettingKeyAuthSourceDefaultEmailGrantOnFirstBind, "true"))
	_, err = VerifyAuth(ctx, db, b, m, cfg)
	require.ErrorContains(t, err, "first-bind grants")
	if value, exists := mailOnly[service.SettingKeyAuthSourceDefaultEmailGrantOnFirstBind]; exists {
		require.NoError(t, repo.Set(ctx, service.SettingKeyAuthSourceDefaultEmailGrantOnFirstBind, value))
	} else {
		require.NoError(t, repo.Delete(ctx, service.SettingKeyAuthSourceDefaultEmailGrantOnFirstBind))
	}
	require.NoError(t, repo.Set(ctx, service.SettingKeySMTPPassword, "drift-synthetic-auth-mail"))
	_, err = VerifyAuth(ctx, db, b, m, cfg)
	require.ErrorContains(t, err, "reviewed configured SMTP")
	assert.NotContains(t, err.Error(), "drift-synthetic-auth-mail")
	closed, _ := authBundleFixture(t, map[string]string{"RegisterEnabled": "false"})
	closedMap, err := PrepareAuthMapping(ctx, db, closed, cfg)
	require.NoError(t, err)
	closedMap.AccountPolicy = nativeEmailLifecyclePolicy
	_, err = ImportAuth(ctx, db, closed, *closedMap, cfg, true)
	require.NoError(t, err)
	req := httptest.NewRequest(http.MethodPost, "/api/v1/auth/register", strings.NewReader(`{"email":"migration.denied@outside.test","password":"synthetic-password"}`))
	req.Header.Set("Content-Type", "application/json")
	response = httptest.NewRecorder()
	router.ServeHTTP(response, req)
	assert.Equal(t, 403, response.Code, "source registration-disabled policy reaches the native HTTP gate")
}
