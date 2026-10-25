//go:build integration

package newapi

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"entgo.io/ent/dialect"
	entsql "entgo.io/ent/dialect/sql"
	"github.com/Wei-Shaw/sub2api/ent"
	"github.com/Wei-Shaw/sub2api/internal/repository"
	"github.com/Wei-Shaw/sub2api/internal/service"
	"github.com/shopspring/decimal"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

type migrationModerationRecord struct {
	log service.ContentModerationLog
	err error
}
type migrationModerationRepository struct {
	service.ContentModerationRepository
	recorded chan migrationModerationRecord
}

func (r *migrationModerationRepository) CreateLog(ctx context.Context, log *service.ContentModerationLog) error {
	err := r.ContentModerationRepository.CreateLog(ctx, log)
	r.recorded <- migrationModerationRecord{log: *log, err: err}
	return err
}

type migrationModerationHTTPGuard struct{ calls atomic.Int32 }

func (g *migrationModerationHTTPGuard) RoundTrip(*http.Request) (*http.Response, error) {
	g.calls.Add(1)
	return nil, errors.New("migration moderation HTTP transport is sealed")
}

func verifyNativeModerationHTTP(t *testing.T, b Bundle, m ModerationMapping) {
	t.Helper()
	ctx, db := nativeMigrationTarget(t)
	_, err := VerifyModeration(ctx, db, b, m)
	require.NoError(t, err)
	// The fixture client is constructed first, then the same handlers are wired
	// with the native moderator; no listener or additional application process.
	guard := &migrationModerationHTTPGuard{}
	previousTransport := http.DefaultTransport
	http.DefaultTransport = guard
	t.Cleanup(func() { http.DefaultTransport = previousTransport })
	// Configuration uses the existing target loader. Use the real log repository
	// and signal after each actual PG insert, never sleep/poll for async effects.
	client := ent.NewClient(ent.Driver(entsql.OpenDB(dialect.Postgres, db)))
	regularSettings := repository.NewSettingRepository(client)
	records := &migrationModerationRepository{ContentModerationRepository: repository.NewContentModerationRepository(db), recorded: make(chan migrationModerationRecord, 16)}
	users := repository.NewUserRepository(client, db)
	svc := service.NewContentModerationService(regularSettings, records, nil, repository.NewGroupRepository(client, db), users, nil, nil, nil)
	h := newNativeMigrationHTTPFixture(t, svc)
	h.owner.Role = service.RoleUser
	require.NoError(t, repository.NewUserRepository(h.client, h.db).Update(h.ctx, h.owner, service.UserUpdateFields{Role: true}))
	t.Cleanup(func() {
		_, err := db.ExecContext(context.Background(), "DELETE FROM content_moderation_logs WHERE user_id=$1", h.owner.ID)
		require.NoError(t, err)
	})
	_, err = ImportModeration(h.ctx, h.db, b, m, true)
	require.ErrorContains(t, err, "before users, active accounts or prices")
	paid := 0
	blocked := 0
	for _, tc := range []struct {
		name, path, body string
		status           int
		upstream         bool
	}{
		{"chat-current-user", "/v1/chat/completions", `{"model":"migration-settlement-token","messages":[{"role":"user","content":"TrIpWiRe"}]}`, 422, false},
		{"responses-current-user", "/v1/responses", `{"model":"migration-settlement-token","input":"海棠触发"}`, 422, false},
		{"claude-current-user", "/v1/messages", `{"model":"migration-settlement-token","max_tokens":5,"messages":[{"role":"user","content":"TRIPWIRE"}]}`, 422, false},
		{"images-prompt", "/v1/images/generations", `{"model":"gpt-image-1","prompt":"tripwire","n":1,"size":"1024x1024"}`, 422, false},
		{"model-permission-before-safety", "/v1/responses", `{"model":"not-authorized","input":"tripwire"}`, 404, false},
		// These prove the explicitly selected native boundary. They are not proof
		// that source history/system/tool-schema screening has been preserved.
		{"native-current-user-not-history-or-tools", "/v1/chat/completions", `{"model":"migration-settlement-token","messages":[{"role":"system","content":"TRIPWIRE"},{"role":"assistant","content":"TRIPWIRE"},{"role":"user","content":"controlled"}],"tools":[{"type":"function","function":{"name":"tool","description":"TRIPWIRE","parameters":{"type":"object"}}}]}`, 200, true},
		{"native-input-not-instructions", "/v1/responses", `{"model":"migration-settlement-token","input":"controlled","instructions":"TRIPWIRE"}`, 200, true},
		{"native-claude-user-not-system", "/v1/messages", `{"model":"migration-settlement-token","max_tokens":5,"system":"TRIPWIRE","messages":[{"role":"user","content":"controlled"}]}`, 200, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			before := h.upstream.calls
			req := httptest.NewRequest(http.MethodPost, tc.path, strings.NewReader(tc.body))
			req.Header.Set("Authorization", "Bearer "+h.key.Key)
			req.Header.Set("Content-Type", "application/json")
			w := httptest.NewRecorder()
			h.router.ServeHTTP(w, req)
			require.Equal(t, tc.status, w.Code, w.Body.String())
			if tc.upstream {
				paid++
				assert.Equal(t, before+1, h.upstream.calls)
			} else {
				assert.Equal(t, before, h.upstream.calls)
			}
			if tc.status == 422 {
				blocked++
				select {
				case record := <-records.recorded:
					require.NoError(t, record.err)
					assert.False(t, record.log.AutoBanned)
					assert.False(t, record.log.EmailSent)
					assert.Nil(t, record.log.UpstreamLatencyMS)
					assert.Equal(t, service.ContentModerationActionKeywordBlock, record.log.Action)
				case <-time.After(10 * time.Second):
					t.Fatal("native moderation log worker did not persist the rejection")
				}
			}
		})
	}
	assert.Equal(t, 4, blocked)
	assert.Equal(t, 3, paid)
	assert.Zero(t, guard.calls.Load(), "a keyword non-hit must not call the retained API credential/endpoint")
	user, err := users.GetByID(context.Background(), h.owner.ID)
	require.NoError(t, err)
	assert.Equal(t, service.StatusActive, user.Status, "native threshold=1 must not ban an imported user")
	h.assertNativeHTTPSettlement(t, decimal.RequireFromString("0.00026064"), 3)
}
