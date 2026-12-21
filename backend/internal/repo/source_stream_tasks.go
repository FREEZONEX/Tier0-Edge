package repo

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"time"

	"gorm.io/gorm"
	"gorm.io/gorm/clause"
)

type integrationTaskData struct {
	Type     string          `json:"type"`
	Identity string          `json:"identity,omitempty"`
	Payload  json.RawMessage `json:"payload"`
}

// integrationTaskRecord is a private storage envelope, never an UNS Record.
type integrationTaskRecord struct {
	ID        string          `gorm:"column:id;primaryKey"`
	Data      json.RawMessage `gorm:"column:data;type:jsonb"`
	Revision  int64           `gorm:"column:revision"`
	CreatedAt int64           `gorm:"column:created_at"`
	UpdatedAt int64           `gorm:"column:updated_at"`
}

func runtimeTaskID(typ, id string) string { return typ + ":" + id }

func runtimeTaskTable(typ string) string {
	switch typ {
	case "programCheckpoint":
		return "public.uns_stream_checkpoint"
	case "ingestReceipt", "programMetadataCommit", "programCheckpointCommit", "programSourceCommit":
		return "public.uns_stream_commit_receipt"
	default:
		return ""
	}
}
func taskQuery(db *gorm.DB, typ string) *gorm.DB {
	table := runtimeTaskTable(typ)
	q := db.Model(&integrationTaskRecord{}).Table(table)
	if table == "" {
		q.AddError(ErrInvalidArgument)
		return q
	}
	return q.Where("data->>'type'=?", typ)
}
func newIntegrationTask(typ, id string, payload any) (integrationTaskRecord, error) {
	raw, err := json.Marshal(payload)
	if err != nil {
		return integrationTaskRecord{}, err
	}
	rowID := runtimeTaskID(typ, id)
	envelope := integrationTaskData{Type: typ, Payload: raw}
	// A source receipt carries its full input identity in the primary key.
	if typ != "programSourceCommit" {
		envelope.Identity = rowID
	}
	data, err := json.Marshal(envelope)
	if err != nil {
		return integrationTaskRecord{}, err
	}
	now := time.Now().UnixMilli()
	return integrationTaskRecord{ID: rowID, Data: data, Revision: 1, CreatedAt: now, UpdatedAt: now}, nil
}

func putIntegrationTask(db *gorm.DB, typ, id string, payload any) (bool, error) {
	row, err := newIntegrationTask(typ, id, payload)
	if err != nil {
		return false, err
	}
	q := taskQuery(db, typ).Clauses(clause.OnConflict{DoNothing: true}).Create(&row)
	return q.RowsAffected == 1, q.Error
}
func getIntegrationTask(db *gorm.DB, typ, id string, out any) error {
	var row integrationTaskRecord
	if err := taskQuery(db, typ).Where("id=?", runtimeTaskID(typ, id)).Take(&row).Error; err != nil {
		return err
	}
	return decodeIntegrationTask(row, typ, id, out)
}

func decodeIntegrationTask(row integrationTaskRecord, typ, id string, out any) error {
	var d integrationTaskData
	if err := json.Unmarshal(row.Data, &d); err != nil {
		return err
	}
	if row.ID != runtimeTaskID(typ, id) || d.Type != typ || (d.Identity != "" && d.Identity != row.ID) {
		return ErrConflict
	}
	return json.Unmarshal(d.Payload, out)
}
func patchIntegrationTask(q *gorm.DB, changes any) *gorm.DB {
	raw, err := json.Marshal(changes)
	if err != nil {
		q.AddError(err)
		return q
	}
	return q.Updates(map[string]any{"data": gorm.Expr("jsonb_set(data,'{payload}',(data->'payload') || ?::jsonb)", string(raw)), "revision": gorm.Expr("revision+1"), "updated_at": time.Now().UnixMilli()})
}
func (r *SourceStreamRepo) CreateRun(ctx context.Context, item StreamRun) error {
	if !json.Valid([]byte(item.Summary)) {
		return ErrInvalidArgument
	}
	return streamRuntimeTransaction(ctx, r.db, false, func(tx *gorm.DB) error {
		return tx.Create(&item).Error
	})
}

// ReserveRun commits the intent before any possibly side-effecting operation.
// A duplicate never re-invokes the device, including after a process crash.
func (r *SourceStreamRepo) ReserveRun(ctx context.Context, item StreamRun) (bool, error) {
	if !json.Valid([]byte(item.Summary)) {
		return false, ErrInvalidArgument
	}
	created := false
	err := streamRuntimeTransaction(ctx, r.db, false, func(tx *gorm.DB) error {
		q := insertRuntimeIgnore(tx, &item)
		created = q.RowsAffected == 1
		return q.Error
	})
	return created, err
}

func (r *SourceStreamRepo) AdmitRun(ctx context.Context, item StreamRun, sourceRevision int64) (bool, error) {
	created := false
	err := streamRuntimeTransaction(ctx, r.db, false, func(tx *gorm.DB) error {
		_, data, err := sourceRow(tx, item.SourceID, "SHARE")
		if err != nil {
			return err
		}
		c, ok := data.Config.Streams[sourceKey(item.StreamID)]
		if data.ConfigRevision != sourceRevision || !ok || c.DeletedAt != 0 || c.Status != "enabled" || c.ActiveVersion != item.VersionID {
			return ErrConflict
		}
		created, err = NewSourceStreamRepo(tx).ReserveRun(ctx, item)
		return err
	})
	return created, normalizeDBError(err)
}
func (r *SourceStreamRepo) FinishRun(ctx context.Context, id, status, summary string, durationMs int64) error {
	if !json.Valid([]byte(summary)) {
		return ErrInvalidArgument
	}
	return streamRuntimeTransaction(ctx, r.db, false, func(tx *gorm.DB) error {
		q := tx.Model(&StreamRun{}).Where("id = ? AND status = 'processing'", id).Updates(map[string]any{"status": status, "summary": summary, "duration_ms": durationMs})
		if q.Error != nil {
			return q.Error
		}
		if q.RowsAffected != 1 {
			return ErrConflict
		}
		return nil
	})
}

// Match the minute writer's time and public error category, including unknown aliases.
const streamRunDiagnosticColumns = "*, COALESCE(finished_at,updated_at) AS diagnostic_at, public.stream_diagnostic_error_code(CASE WHEN status='result-unknown' THEN 'unknown' ELSE status END,summary) AS diagnostic_code"

func (r *SourceStreamRepo) Runs(ctx context.Context, f StreamRunFilter) ([]StreamRun, int64, error) {
	page, err := r.RunsPage(ctx, f)
	return page.Items, page.Total, err
}

type StreamRunPage struct {
	Items      []StreamRun
	Total      int64
	NextCursor string
	Page, Size int
	CheckedAt  int64
}

type streamRunCursor struct {
	Version  int    `json:"v"`
	Until    int64  `json:"u"`
	At       int64  `json:"a"`
	ID       string `json:"i"`
	StreamID int64  `json:"s"`
	SourceID int64  `json:"source"`
	TopicID  int64  `json:"topic"`
	Model    string `json:"m"`
	Status   string `json:"status"`
	EntryID  string `json:"entry,omitempty"`
	RunID    string `json:"run,omitempty"`
}

// 游标绑定原查询条件和创建时间上界；使用不可变的(created_at,id)边界，
// 新执行插入或先前行删除不会把续页变成偏移分页。权限过滤始终重新应用。
func (r *SourceStreamRepo) RunsPage(ctx context.Context, f StreamRunFilter) (StreamRunPage, error) {
	out := StreamRunPage{Items: []StreamRun{}}
	if len(f.Cursor) > 1024 || f.Page < 0 || f.Page > 1000000 || f.Cursor != "" && f.Page > 0 {
		return out, ErrInvalidArgument
	}
	offset, size := sourceStreamPage(f.Page, f.Size)
	out.Page, out.Size = f.Page, size
	if out.Page < 1 {
		out.Page = 1
	}
	if err := r.db.WithContext(ctx).Raw("SELECT floor(extract(epoch FROM clock_timestamp())*1000)::bigint").Scan(&out.CheckedAt).Error; err != nil {
		return out, err
	}
	c := streamRunCursor{Version: 1, Until: out.CheckedAt, StreamID: f.StreamID, SourceID: f.SourceID, TopicID: f.TopicID, Model: f.Model, Status: f.Status, EntryID: f.EntryID, RunID: f.RunID}
	if f.Cursor != "" {
		c = streamRunCursor{}
		raw, err := base64.RawURLEncoding.DecodeString(f.Cursor)
		if err != nil || json.Unmarshal(raw, &c) != nil || c.Version != 1 || c.Until <= 0 || c.Until > out.CheckedAt || c.At < 0 || c.At >= c.Until || c.ID == "" || len(c.ID) > 512 ||
			c.StreamID != f.StreamID || c.SourceID != f.SourceID || c.TopicID != f.TopicID || c.Model != f.Model || c.Status != f.Status || c.EntryID != f.EntryID || c.RunID != f.RunID {
			return out, ErrInvalidArgument
		}
	}
	q := r.db.WithContext(ctx).Model(&StreamRun{})
	if ids := HiddenStreams(ctx); len(ids) > 0 {
		q = q.Where("stream_id NOT IN ?", ids)
	}
	if f.SourceID > 0 {
		manifest, _ := json.Marshal([]map[string]int64{{"sourceId": f.SourceID}})
		q = q.Where("(source_id = ? OR version_id IN (SELECT id FROM public.program_version_projection WHERE source_manifest @> ?::jsonb))", f.SourceID, string(manifest))
	}
	if f.StreamID > 0 {
		q = q.Where("stream_id = ?", f.StreamID)
	}
	if f.TopicID > 0 {
		ref, _ := json.Marshal([]int64{f.TopicID})
		legacy := streamQuery(r.db.WithContext(ctx)).Where(streamTopicPredicate, string(ref), string(ref)).Select("stream.key")
		q = q.Where("(stream_id IN (SELECT stream_id FROM public.uns_stream_topic WHERE topic_id=?) OR stream_id::text IN (?))", f.TopicID, legacy)
	}
	if f.Model != "" {
		q = q.Where("model = ?", f.Model)
	}
	if f.Status != "" {
		q = q.Where("status = ?", f.Status)
	}
	if f.EntryID != "" {
		q = q.Where("entry_id = ?", f.EntryID)
	}
	if f.RunID != "" {
		q = q.Where("id = ?", f.RunID)
	}
	q = q.Where("created_at < ?", c.Until)
	if f.Cursor == "" {
		if err := q.Count(&out.Total).Error; err != nil {
			return out, err
		}
	}
	if f.Cursor != "" {
		q = q.Where("(created_at,id) < (?,?)", c.At, c.ID)
		offset = 0
	}
	err := q.Select(streamRunDiagnosticColumns).Order("created_at DESC, id DESC").Offset(offset).Limit(size + 1).Find(&out.Items).Error
	if err != nil {
		return out, err
	}
	if len(out.Items) > size {
		out.Items = out.Items[:size]
		last := out.Items[len(out.Items)-1]
		c.At, c.ID = last.CreatedAt, last.ID
		raw, _ := json.Marshal(c)
		out.NextCursor = base64.RawURLEncoding.EncodeToString(raw)
	}
	return out, nil
}
func (r *SourceStreamRepo) Run(ctx context.Context, id string) (StreamRun, error) {
	var item StreamRun
	err := r.db.WithContext(ctx).Select(streamRunDiagnosticColumns).Where("id = ?", id).Take(&item).Error
	return item, err
}
