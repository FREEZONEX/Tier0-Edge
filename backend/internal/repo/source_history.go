package repo

import (
	"context"
	"errors"

	"gorm.io/gorm"
	"gorm.io/gorm/clause"
)

var ErrSourceHistoryForbidden = errors.New("Source history requires current management authority")
var ErrSourceHistoryMounted = errors.New("mounted Source history belongs to its owning node")

type SourceHistoryRevision struct {
	Revision    int64  `json:"revision"`
	Protocol    string `json:"protocol"`
	Origin      string `json:"origin"`
	CreatedTime int64  `json:"createdTime"`
	Integrity   string `json:"integrity"`
}

type SourceHistoryPage struct {
	SourceID             string                  `json:"sourceID"`
	CurrentRevision      int64                   `json:"currentRevision"`
	Deleted              int32                   `json:"deleted"`
	Total                int64                   `json:"total"`
	MissingRevisionCount int64                   `json:"missingRevisionCount"`
	NextBeforeRevision   int64                   `json:"nextBeforeRevision"`
	Revisions            []SourceHistoryRevision `json:"revisions"`
}

type SourceHistoryRepo struct{ db *gorm.DB }

func NewSourceHistoryRepo(in any) *SourceHistoryRepo { return &SourceHistoryRepo{db: GetUnsConn(in)} }

// History locks the current head while counting and paging its real immutable
// revisions. It never backfills on read, and cannot authorize a deleted or
// mounted Source from a historical grant. manage is resolved by the caller's
// current permission layer, never decoded from the public request.
func (r *SourceHistoryRepo) History(ctx context.Context, id string, before int64, size int, manage bool) (*SourceHistoryPage, error) {
	if id == "" || before < 0 || size < 1 || size > 200 {
		return nil, ErrInvalidArgument
	}
	var page *SourceHistoryPage
	err := r.db.WithContext(ctx).Transaction(func(tx *gorm.DB) error {
		var head UnsMeta
		if err := tx.Select("id", "kind", "revision", "deleted_at", "mount_id").Clauses(clause.Locking{Strength: "SHARE"}).Where("kind='source' AND id=?", id).Take(&head).Error; err != nil {
			return normalizeDBError(err)
		}
		if head.MountID != nil {
			return ErrSourceHistoryMounted
		}
		if head.DeletedAt != 0 && !manage {
			return ErrSourceHistoryForbidden
		}
		page = &SourceHistoryPage{SourceID: id, CurrentRevision: head.Revision, Deleted: 2, Revisions: []SourceHistoryRevision{}}
		if head.DeletedAt != 0 {
			page.Deleted = 1
		}
		base := tx.Table("public.uns_source_revision").Where("source_id=? AND revision>0 AND revision<=?", id, head.Revision)
		if err := base.Count(&page.Total).Error; err != nil {
			return normalizeDBError(err)
		}
		page.MissingRevisionCount = head.Revision - page.Total
		if before > 0 {
			base = base.Where("revision<?", before)
		}
		var rows []struct {
			Revision  int64
			Protocol  string
			Origin    string
			CreatedAt int64
			Verified  bool
		}
		err := base.Select(`revision,protocol,origin,created_at,
 format_version=1 AND protocol<>'unknown' AND protocol=public.uns_source_history_protocol(protocol)
 AND origin IN ('create','mutation','backfill_current')
 AND digest=public.uns_source_history_digest(source_id,revision,protocol,origin,created_at,format_version,fingerprint) AS verified`).
			Order("revision DESC").Limit(size + 1).Scan(&rows).Error
		if err != nil {
			return normalizeDBError(err)
		}
		if len(rows) > size {
			rows = rows[:size]
			page.NextBeforeRevision = rows[len(rows)-1].Revision
		}
		for _, row := range rows {
			revision := SourceHistoryRevision{Revision: row.Revision, Protocol: "unknown", Origin: "unknown", CreatedTime: row.CreatedAt, Integrity: "unavailable"}
			if row.Verified {
				revision.Protocol, revision.Origin, revision.Integrity = row.Protocol, row.Origin, "verified"
			}
			page.Revisions = append(page.Revisions, revision)
		}
		return nil
	})
	return page, err
}
