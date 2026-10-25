package newapi

import (
	"context"
	"crypto/sha256"
	"database/sql"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"reflect"
	"strings"

	"entgo.io/ent/dialect"
	entsql "entgo.io/ent/dialect/sql"
	"github.com/Wei-Shaw/sub2api/ent"
	"github.com/Wei-Shaw/sub2api/internal/handler/dto"
	"github.com/Wei-Shaw/sub2api/internal/repository"
	"github.com/Wei-Shaw/sub2api/internal/service"
)

type PagesReceipt struct {
	BundleSHA256  string            `json:"bundle_sha256"`
	PagesSHA256   map[string]string `json:"native_page_sha256"`
	LoginRequired bool              `json:"native_login_required"`
	Verified      bool              `json:"verified"`
	Committed     bool              `json:"committed_by_this_operation"`
}

// ImportPages installs files in the SAME dataDir/pages read by PageHandler,
// then publishes only their menu entries through native SettingRepository.
// Existing menus/files are never replaced. File+DB is not a crash-atomic
// transaction: files precede menu commit, so a crash can leave hidden files,
// never deliberately publishes a menu before its files. Pre-commit errors and
// dry-runs remove only files created here. Once commit is attempted, retain
// files even on error: the database commit outcome may be indeterminate.
func ImportPages(ctx context.Context, db *sql.DB, dataDir string, b Bundle, m PagesMapping, commit bool) (*PagesReceipt, error) {
	p, err := PlanPages(b, m)
	if err != nil {
		return nil, err
	}
	if !p.Ready {
		return nil, errors.New("page plan has unresolved findings; review plan-pages first")
	}
	return importNativePages(ctx, db, dataDir, p, commit)
}

func importNativePages(ctx context.Context, db *sql.DB, dataDir string, p *PagesPlan, commit bool) (*PagesReceipt, error) {
	if dataDir == "" {
		return nil, errors.New("native pricing.data_dir is required; no alternate page location")
	}
	c := ent.NewClient(ent.Driver(entsql.OpenDB(dialect.Postgres, db)))
	tx, err := c.BeginTx(ctx, &sql.TxOptions{Isolation: sql.LevelSerializable})
	if err != nil {
		return nil, err
	}
	defer tx.Rollback()
	ctx = ent.NewTxContext(ctx, tx)
	if _, err = tx.Client().ExecContext(ctx, "LOCK TABLE settings IN SHARE ROW EXCLUSIVE MODE"); err != nil {
		return nil, err
	}
	repo := repository.NewSettingRepository(tx.Client())
	raw, err := nativePageMenus(ctx, repo)
	if err != nil {
		return nil, err
	}
	merged, existing, err := mergeGuideMenus(raw, p.Pages)
	if err != nil {
		return nil, err
	}
	if existing {
		return verifyPages(ctx, repo, dataDir, p)
	}
	dir := filepath.Join(dataDir, "pages")
	if err = os.MkdirAll(dir, 0755); err != nil {
		return nil, err
	}
	created := []string{}
	keep := false
	defer func() {
		if !keep {
			for _, path := range created {
				_ = os.Remove(path)
			}
		}
	}()
	for _, page := range p.Pages {
		path := filepath.Join(dir, page.Menu.PageSlug+".md")
		file, err := os.OpenFile(path, os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0644)
		if err != nil {
			return nil, fmt.Errorf("reserve native page %s without overwrite: %w", page.Menu.PageSlug, err)
		}
		created = append(created, path)
		_, writeErr := file.WriteString(page.Markdown)
		closeErr := file.Close()
		if writeErr != nil || closeErr != nil {
			return nil, errors.Join(writeErr, closeErr)
		}
	}
	if err = repo.Set(ctx, service.SettingKeyCustomMenuItems, merged); err != nil {
		return nil, err
	}
	receipt, err := verifyPages(ctx, repo, dataDir, p)
	if err != nil {
		return nil, err
	}
	if commit {
		// Never remove files after a possibly successful menu commit. On an
		// uncertain connection result, independent verification owns recovery.
		keep = true
		if err = tx.Commit(); err != nil {
			return nil, fmt.Errorf("native menu commit outcome may be unknown; guide files retained for verify-pages/operator reconciliation: %w", err)
		}
		receipt.Committed = true
	}
	return receipt, nil
}

func VerifyPages(ctx context.Context, db *sql.DB, dataDir string, b Bundle, m PagesMapping) (*PagesReceipt, error) {
	p, err := PlanPages(b, m)
	if err != nil {
		return nil, err
	}
	if !p.Ready {
		return nil, errors.New("cannot verify unresolved native pages")
	}
	c := ent.NewClient(ent.Driver(entsql.OpenDB(dialect.Postgres, db)))
	tx, err := c.BeginTx(ctx, &sql.TxOptions{Isolation: sql.LevelRepeatableRead, ReadOnly: true})
	if err != nil {
		return nil, err
	}
	defer tx.Rollback()
	return verifyPages(ctx, repository.NewSettingRepository(tx.Client()), dataDir, p)
}

func verifyPages(ctx context.Context, repo service.SettingRepository, dataDir string, p *PagesPlan) (*PagesReceipt, error) {
	raw, err := nativePageMenus(ctx, repo)
	if err != nil {
		return nil, err
	}
	_, existing, err := mergeGuideMenus(raw, p.Pages)
	if err != nil {
		return nil, err
	}
	if !existing {
		return nil, errors.New("native guide menus are missing")
	}
	receipt := &PagesReceipt{BundleSHA256: p.BundleSHA256, PagesSHA256: map[string]string{}, LoginRequired: true}
	for _, page := range p.Pages {
		data, err := os.ReadFile(filepath.Join(dataDir, "pages", page.Menu.PageSlug+".md"))
		if err != nil {
			return nil, err
		}
		digest := sha256.Sum256(data)
		if hex.EncodeToString(digest[:]) != page.SHA256 || string(data) != page.Markdown {
			return nil, fmt.Errorf("native page %s differs from reviewed content; no automatic overwrite", page.Menu.PageSlug)
		}
		receipt.PagesSHA256[page.Menu.PageSlug] = page.SHA256
	}
	receipt.Verified = true
	return receipt, nil
}

func nativePageMenus(ctx context.Context, repo service.SettingRepository) (string, error) {
	raw, err := repo.GetValue(ctx, service.SettingKeyCustomMenuItems)
	if errors.Is(err, service.ErrSettingNotFound) {
		return "[]", nil
	}
	return raw, err
}

func mergeGuideMenus(raw string, pages []NativePage) (string, bool, error) {
	var entries []json.RawMessage
	if strings.TrimSpace(raw) == "" {
		raw = "[]"
	}
	if err := json.Unmarshal([]byte(raw), &entries); err != nil {
		return "", false, errors.New("native custom menus are invalid; refusing replacement")
	}
	found := map[string]bool{}
	for _, entry := range entries {
		var item dto.CustomMenuItem
		if err := json.Unmarshal(entry, &item); err != nil {
			return "", false, err
		}
		slug := item.PageSlug
		if slug == "" && strings.HasPrefix(item.URL, "md:") {
			slug = strings.TrimPrefix(item.URL, "md:")
		}
		for _, page := range pages {
			expected := page.Menu
			if item.ID != expected.ID && slug != expected.PageSlug {
				continue
			}
			if found[expected.ID] || !reflect.DeepEqual(item, expected) {
				return "", false, fmt.Errorf("native menu ID/slug collision for %s; refusing to take over an existing page", expected.ID)
			}
			found[expected.ID] = true
		}
	}
	if len(found) != 0 {
		if len(found) != len(pages) {
			return "", false, errors.New("native guide menu state is partial; explicit operator repair is required")
		}
		return raw, true, nil
	}
	for _, page := range pages {
		entry, err := json.Marshal(page.Menu)
		if err != nil {
			return "", false, err
		}
		entries = append(entries, entry)
	}
	result, err := json.Marshal(entries)
	return string(result), false, err
}
