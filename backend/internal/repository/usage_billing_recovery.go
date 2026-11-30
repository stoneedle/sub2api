package repository

import (
	"context"
	"crypto/sha256"
	"database/sql"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"math"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"sync"
	"time"

	dbent "github.com/Wei-Shaw/sub2api/ent"
	"github.com/Wei-Shaw/sub2api/internal/service"
)

// pendingUsageBilling stores only frozen accounting facts, never account/API
// credentials or request bodies. PostgreSQL remains the sole authoritative ledger.
type pendingUsageBilling struct {
	Command service.UsageBillingCommand `json:"command"`
	Usage   service.UsageLog            `json:"usage"`
}

// UsageBillingRecovery belongs to the native usage-billing repository. Its
// files are write-ahead intents on the application's existing persistent volume:
// a rolled-back transaction or lost commit acknowledgement is retried with the
// same command/fingerprint, including across an application restart.
type UsageBillingRecovery struct {
	repo   *usageBillingRepository
	cache  service.BillingCache
	dir    string
	locks  [64]sync.Mutex
	mu     sync.RWMutex
	failed map[string]int64
	cancel context.CancelFunc
	done   chan struct{}
}

func NewDurableUsageBillingRepository(client *dbent.Client, db *sql.DB, cache service.BillingCache, dataDir string) (service.UsageBillingRepository, *UsageBillingRecovery, error) {
	repo, _ := NewUsageBillingRepository(client, db).(*usageBillingRepository)
	recovery := &UsageBillingRecovery{
		repo: repo, cache: cache, dir: filepath.Join(dataDir, "usage-billing-pending"),
		failed: make(map[string]int64),
	}
	if err := os.MkdirAll(recovery.dir, 0o700); err != nil {
		return nil, nil, fmt.Errorf("create usage billing journal: %w", err)
	}
	if err := syncUsageBillingDirectory(dataDir); err != nil {
		return nil, nil, fmt.Errorf("sync usage billing journal parent: %w", err)
	}
	if err := recovery.promoteStaged(); err != nil {
		return nil, nil, err
	}
	entries, err := os.ReadDir(recovery.dir)
	if err != nil {
		return nil, nil, err
	}
	for _, entry := range entries {
		if entry.IsDir() || !strings.HasSuffix(entry.Name(), ".json") {
			continue
		}
		pending, err := recovery.read(entry.Name())
		if err != nil {
			return nil, nil, fmt.Errorf("read pending usage billing %s: %w", entry.Name(), err)
		}
		recovery.failed[entry.Name()] = pending.Command.UserID
	}
	repo.recovery = recovery
	return repo, recovery, nil
}

func (r *usageBillingRepository) PendingUsageBilling(userID int64) bool {
	if r.recovery == nil {
		return false
	}
	r.recovery.mu.RLock()
	defer r.recovery.mu.RUnlock()
	for _, owner := range r.recovery.failed {
		if owner == userID {
			return true
		}
	}
	return false
}

func usageBillingPendingName(cmd *service.UsageBillingCommand) string {
	sum := sha256.Sum256([]byte(fmt.Sprintf("%d:%s", cmd.APIKeyID, cmd.RequestID)))
	return hex.EncodeToString(sum[:]) + ".json"
}

func (r *UsageBillingRecovery) lock(name string) func() {
	sum := sha256.Sum256([]byte(name))
	lock := &r.locks[int(sum[0])%len(r.locks)]
	lock.Lock()
	return lock.Unlock
}

func (r *UsageBillingRecovery) read(name string) (*pendingUsageBilling, error) {
	data, err := os.ReadFile(filepath.Join(r.dir, name))
	if err != nil {
		return nil, err
	}
	var pending pendingUsageBilling
	if err := json.Unmarshal(data, &pending); err != nil {
		return nil, err
	}
	if pending.Command.RequestID == "" || usageBillingPendingName(&pending.Command) != name {
		return nil, errors.New("invalid pending usage billing identity")
	}
	return &pending, nil
}

func syncUsageBillingDirectory(dir string) error {
	// Windows does not expose directory fsync through os.File.Sync. Production
	// runs on Linux, where rename/deletion must also be made durable.
	if runtime.GOOS == "windows" {
		return nil
	}
	f, err := os.Open(dir)
	if err != nil {
		return err
	}
	defer func() { _ = f.Close() }()
	return f.Sync()
}

func (r *UsageBillingRecovery) stage(name string, pending *pendingUsageBilling) error {
	data, err := json.Marshal(pending)
	if err != nil {
		return err
	}
	file, err := os.CreateTemp(r.dir, ".pending-*")
	if err != nil {
		return err
	}
	defer func() { _ = os.Remove(file.Name()) }()
	if _, err := file.Write(data); err != nil {
		_ = file.Close()
		return err
	}
	if err := file.Sync(); err != nil {
		_ = file.Close()
		return err
	}
	if err := file.Close(); err != nil {
		return err
	}
	if err := os.Rename(file.Name(), filepath.Join(r.dir, name)); err != nil {
		return err
	}
	return syncUsageBillingDirectory(r.dir)
}

// A crash after writing/fsyncing an intent but before rename must not silently
// discard a completed accounting fact. Incomplete files stop startup for repair.
func (r *UsageBillingRecovery) promoteStaged() error {
	entries, err := os.ReadDir(r.dir)
	if err != nil {
		return err
	}
	for _, entry := range entries {
		if entry.IsDir() || !strings.HasPrefix(entry.Name(), ".pending-") {
			continue
		}
		path := filepath.Join(r.dir, entry.Name())
		data, err := os.ReadFile(path)
		if err != nil {
			return err
		}
		var pending pendingUsageBilling
		if err := json.Unmarshal(data, &pending); err != nil || pending.Command.RequestID == "" {
			return fmt.Errorf("incomplete usage billing journal %s requires reconciliation", entry.Name())
		}
		name := usageBillingPendingName(&pending.Command)
		if existing, err := r.read(name); err == nil {
			if existing.Command.RequestFingerprint != pending.Command.RequestFingerprint {
				return service.ErrUsageBillingRequestConflict
			}
			if err := os.Remove(path); err != nil {
				return err
			}
		} else {
			if !errors.Is(err, os.ErrNotExist) {
				return err
			}
			if err := os.Rename(path, filepath.Join(r.dir, name)); err != nil {
				return err
			}
		}
	}
	return syncUsageBillingDirectory(r.dir)
}

func (r *UsageBillingRecovery) markFailed(name string, userID int64) {
	r.mu.Lock()
	r.failed[name] = userID
	r.mu.Unlock()
}

func (r *UsageBillingRecovery) invalidate(ctx context.Context, pending *pendingUsageBilling) error {
	if r.cache == nil {
		return nil
	}
	cmd := &pending.Command
	err := errors.Join(
		r.cache.InvalidateUserBalance(ctx, cmd.UserID),
		r.cache.InvalidateAPIKeyRateLimit(ctx, cmd.APIKeyID),
	)
	if pending.Usage.GroupID != nil {
		err = errors.Join(err, r.cache.InvalidateSubscriptionCache(ctx, cmd.UserID, *pending.Usage.GroupID))
	}
	if cmd.QuotaPlatform != "" && cmd.BalanceCost > 0 {
		err = errors.Join(err, r.cache.DeleteUserPlatformQuotaCache(ctx, cmd.UserID, cmd.QuotaPlatform))
	}
	return err
}

func (r *UsageBillingRecovery) settle(ctx context.Context, name string, pending *pendingUsageBilling) (*service.UsageBillingApplyResult, error) {
	result, err := r.repo.apply(ctx, &pending.Command, &pending.Usage)
	if err != nil {
		r.markFailed(name, pending.Command.UserID)
		return nil, err
	}
	result.CacheUpdatesHandled = true
	if err := r.invalidate(ctx, pending); err != nil {
		// The ledger already committed. Keep its intent for cache reconciliation,
		// but never report the successful debit as an unpaid/free request.
		r.markFailed(name, pending.Command.UserID)
		slog.Error("usage_billing.cache_recovery_pending", "request_id", pending.Command.RequestID, "error", err)
		return result, nil
	}
	if err := os.Remove(filepath.Join(r.dir, name)); err != nil && !errors.Is(err, os.ErrNotExist) {
		r.markFailed(name, pending.Command.UserID)
		slog.Error("usage_billing.journal_cleanup_pending", "request_id", pending.Command.RequestID, "error", err)
		return result, nil
	}
	if err := syncUsageBillingDirectory(r.dir); err != nil {
		slog.Error("usage_billing.journal_directory_sync_failed", "error", err)
	}
	r.mu.Lock()
	delete(r.failed, name)
	r.mu.Unlock()
	return result, nil
}

// ApplyWithUsageLog commits the native debit/dedup and usage row together. The
// frozen intent is durable before any DB mutation, so retries never re-price it.
func (r *usageBillingRepository) ApplyWithUsageLog(ctx context.Context, cmd *service.UsageBillingCommand, usage *service.UsageLog) (*service.UsageBillingApplyResult, error) {
	if cmd == nil || usage == nil {
		return nil, errors.New("usage billing command and log are required")
	}
	cmd.Normalize()
	if cmd.RequestID == "" {
		return nil, service.ErrUsageBillingRequestIDRequired
	}
	if usage.RequestID != cmd.RequestID || usage.APIKeyID != cmd.APIKeyID || usage.UserID != cmd.UserID || usage.AccountID != cmd.AccountID {
		return nil, errors.New("usage billing command and log identities differ")
	}
	for _, amount := range []float64{cmd.BalanceCost, cmd.SubscriptionCost, cmd.APIKeyQuotaCost, cmd.APIKeyRateLimitCost, cmd.AccountQuotaCost, usage.ActualCost} {
		if amount < 0 || math.IsNaN(amount) || math.IsInf(amount, 0) {
			return nil, errors.New("usage billing amounts must be finite and nonnegative")
		}
	}
	settledUsage := *usage
	settledUsage.ActualCost = service.QuantizeUsageBillingAmount(usage.ActualCost)
	if r.recovery == nil {
		return r.apply(ctx, cmd, &settledUsage)
	}
	name := usageBillingPendingName(cmd)
	unlock := r.recovery.lock(name)
	defer unlock()
	pending, err := r.recovery.read(name)
	if err == nil {
		if pending.Command.RequestFingerprint != cmd.RequestFingerprint {
			return nil, service.ErrUsageBillingRequestConflict
		}
	} else {
		if !errors.Is(err, os.ErrNotExist) {
			return nil, err
		}
		pending = &pendingUsageBilling{Command: *cmd, Usage: settledUsage}
		pending.Usage.User = nil
		pending.Usage.APIKey = nil
		pending.Usage.Account = nil
		pending.Usage.Group = nil
		pending.Usage.Subscription = nil
		if pending.Usage.CreatedAt.IsZero() {
			pending.Usage.CreatedAt = time.Now()
		}
		if err := r.recovery.stage(name, pending); err != nil {
			// If the disk is unavailable, still try the atomic DB operation. If
			// both stores fail, stop this user's further admission and surface the
			// missing durable intent explicitly; do not pretend recovery is assured.
			slog.Error("usage_billing.journal_write_failed", "request_id", cmd.RequestID, "error", err)
			result, dbErr := r.apply(ctx, cmd, &pending.Usage)
			if dbErr != nil {
				r.recovery.markFailed(name, cmd.UserID)
				return nil, errors.Join(err, dbErr)
			}
			return result, nil
		}
	}
	return r.recovery.settle(ctx, name, pending)
}

func (r *UsageBillingRecovery) recoverPending(ctx context.Context) {
	entries, err := os.ReadDir(r.dir)
	if err != nil {
		slog.Error("usage_billing.journal_read_failed", "error", err)
		return
	}
	for _, entry := range entries {
		if ctx.Err() != nil {
			return
		}
		if entry.IsDir() || !strings.HasSuffix(entry.Name(), ".json") {
			continue
		}
		func() {
			unlock := r.lock(entry.Name())
			defer unlock()
			pending, err := r.read(entry.Name())
			if errors.Is(err, os.ErrNotExist) {
				return
			}
			if err == nil {
				jobCtx, cancel := context.WithTimeout(ctx, 10*time.Second)
				defer cancel()
				_, err = r.settle(jobCtx, entry.Name(), pending)
			}
			if err != nil {
				slog.Error("usage_billing.recovery_failed", "journal", entry.Name(), "error", err)
			}
		}()
	}
}

func (r *UsageBillingRecovery) Start() {
	ctx, cancel := context.WithCancel(context.Background())
	r.cancel, r.done = cancel, make(chan struct{})
	go func() {
		defer close(r.done)
		r.recoverPending(ctx)
		ticker := time.NewTicker(5 * time.Second)
		defer ticker.Stop()
		for {
			select {
			case <-ctx.Done():
				return
			case <-ticker.C:
				r.recoverPending(ctx)
			}
		}
	}()
}

func (r *usageBillingRepository) Stop() {
	if r != nil && r.recovery != nil {
		r.recovery.Stop()
	}
}

func (r *UsageBillingRecovery) Stop() {
	if r != nil && r.cancel != nil {
		r.cancel()
		<-r.done
	}
}
