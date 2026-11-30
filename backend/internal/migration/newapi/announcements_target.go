package newapi

import (
	"context"
	"database/sql"
	"errors"

	"entgo.io/ent/dialect"
	entsql "entgo.io/ent/dialect/sql"
	"github.com/Wei-Shaw/sub2api/ent"
	"github.com/Wei-Shaw/sub2api/ent/announcement"
	"github.com/Wei-Shaw/sub2api/internal/repository"
	"github.com/Wei-Shaw/sub2api/internal/service"
)

type AnnouncementReceipt struct {
	BundleSHA256    string        `json:"bundle_sha256"`
	AnnouncementIDs map[int]int64 `json:"source_index_to_native_announcement_ids"`
	PublicCount     int           `json:"native_public_count"`
	Verified        bool          `json:"verified"`
	Committed       bool          `json:"committed_by_this_operation"`
}

func ImportAnnouncements(ctx context.Context, db *sql.DB, b Bundle, m AnnouncementMapping, commit bool) (*AnnouncementReceipt, error) {
	p, err := PlanAnnouncements(b, m)
	if err != nil {
		return nil, err
	}
	if !p.Ready {
		return nil, errors.New("announcement mapping has unresolved findings; run plan-announcements first")
	}
	client := ent.NewClient(ent.Driver(entsql.OpenDB(dialect.Postgres, db)))
	tx, err := client.BeginTx(ctx, &sql.TxOptions{Isolation: sql.LevelSerializable})
	if err != nil {
		return nil, err
	}
	defer func() { _ = tx.Rollback() }()
	c, txctx := tx.Client(), ent.NewTxContext(ctx, tx)
	if _, err := c.ExecContext(txctx, "LOCK TABLE announcements, announcement_reads IN SHARE ROW EXCLUSIVE MODE"); err != nil {
		return nil, err
	}
	count, err := c.Announcement.Query().Count(txctx)
	if err != nil {
		return nil, err
	}
	if count != 0 {
		return nil, errors.New("native announcement domain is not empty; refusing takeover, duplicates or visibility changes")
	}
	svc := service.NewAnnouncementService(repository.NewAnnouncementRepository(c), nil, nil, nil)
	for _, item := range p.Announcements {
		input := item.Native
		if _, err := svc.Create(txctx, &input); err != nil {
			return nil, err
		}
	}
	receipt, err := verifyAnnouncements(txctx, c, p)
	if err != nil {
		return nil, err
	}
	if commit && len(p.Announcements) > 0 {
		if err := tx.Commit(); err != nil {
			return nil, errors.New("native announcement commit outcome may be unknown; independently verify-announcements before retry")
		}
		receipt.Committed = true
	}
	return receipt, nil
}

// Verification is a preactivation reconciliation, not permission to overwrite
// notices or restore read states after people have started using the target.
func VerifyAnnouncements(ctx context.Context, db *sql.DB, b Bundle, m AnnouncementMapping) (*AnnouncementReceipt, error) {
	p, err := PlanAnnouncements(b, m)
	if err != nil {
		return nil, err
	}
	if !p.Ready {
		return nil, errors.New("cannot verify unresolved announcements")
	}
	client := ent.NewClient(ent.Driver(entsql.OpenDB(dialect.Postgres, db)))
	tx, err := client.BeginTx(ctx, &sql.TxOptions{Isolation: sql.LevelRepeatableRead, ReadOnly: true})
	if err != nil {
		return nil, err
	}
	defer func() { _ = tx.Rollback() }()
	return verifyAnnouncements(ent.NewTxContext(ctx, tx), tx.Client(), p)
}

func verifyAnnouncements(ctx context.Context, c *ent.Client, p *AnnouncementPlan) (*AnnouncementReceipt, error) {
	rows, err := c.Announcement.Query().Order(ent.Asc(announcement.FieldID)).All(ctx)
	if err != nil {
		return nil, err
	}
	reads, err := c.AnnouncementRead.Query().Count(ctx)
	if err != nil {
		return nil, err
	}
	if len(rows) != len(p.Announcements) || reads != 0 {
		return nil, errors.New("native announcement count/read state differs; preactivation reconciliation required")
	}
	r := &AnnouncementReceipt{BundleSHA256: p.BundleSHA256, AnnouncementIDs: map[int]int64{}}
	for i, row := range rows {
		want := p.Announcements[i]
		if row.Title != want.Native.Title || row.Content != want.Native.Content || row.Status != want.Native.Status || row.NotifyMode != service.AnnouncementNotifyModeSilent || !row.Targeting.Public || len(row.Targeting.AnyOf) != 0 || row.StartsAt != nil || row.EndsAt != nil || row.CreatedBy != nil || row.UpdatedBy != nil || !row.CreatedAt.Equal(want.PublishedAt) {
			return nil, errors.New("native announcement content, audience, lifecycle or publication time differs from source")
		}
		r.AnnouncementIDs[want.SourceIndex] = row.ID
	}
	svc := service.NewAnnouncementService(repository.NewAnnouncementRepository(c), nil, nil, nil)
	public, err := svc.ListPublic(ctx)
	if err != nil {
		return nil, err
	}
	expected := 0
	if p.SourceEnabled {
		expected = len(rows)
	}
	if len(public) != expected {
		return nil, errors.New("native public announcement projection differs from source visibility")
	}
	for i, item := range public {
		if item.ID != rows[len(rows)-1-i].ID {
			return nil, errors.New("native public announcement publication order differs from source")
		}
	}
	r.PublicCount, r.Verified = len(public), true
	return r, nil
}
