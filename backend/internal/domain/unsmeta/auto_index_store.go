package unsmeta

import (
	"context"
	"encoding/json"
	"errors"
	"strconv"
	"strings"
	"time"

	repo "backend/internal/repo"
	"github.com/google/uuid"
	"gorm.io/gorm"
)

// 自动索引四张表（迁移 V3.0.0_063）的读写。表不存在（迁移尚未应用）时读返回空、写直接跳过。

const (
	shapeStatRetention  = 14 * 24 * time.Hour
	indexUsageRetention = 30 * 24 * time.Hour
	adviceRetention     = 30 * 24 * time.Hour
	shapeFlushBatch     = 200
	shapeLoadLimit      = 50000
)

// 顾问记录的类别与状态，和迁移 V3.0.0_063 的 CHECK 一致
const (
	adviceCreate  = "create"
	adviceDrop    = "drop"
	adviceReplace = "replace"
	adviceDisable = "disable"

	adviceProposed = "proposed"
	adviceApplied  = "applied"
	adviceSkipped  = "skipped"
	adviceFailed   = "failed"
	adviceReverted = "reverted"
)

func autoIndexTablesReady(db *gorm.DB) (bool, error) {
	var ready bool
	err := db.Raw(`SELECT to_regclass('public.uns_query_shape_stat') IS NOT NULL AND to_regclass('public.uns_index_usage') IS NOT NULL
 AND to_regclass('public.uns_index_advice') IS NOT NULL AND to_regclass('public.uns_index_advisor_state') IS NOT NULL`).Scan(&ready).Error
	return ready, err
}

// ShapeStatRow 是一个 (集合, 形状, 小时) 的增量；Shape 是 QueryShape 的 JSON，写入次数行没有 Shape。
type ShapeStatRow struct {
	CollectionID string
	ShapeHash    string
	Bucket       int64
	Shape        json.RawMessage
	Calls        int64
	TotalMs      float64
	MaxMs        float64
	Histogram    [ShapeHistogramSize]int64
	Timeouts     int64
	Rows         int64
}

// WritesShapeHash 是写入次数保留行的形状哈希
func WritesShapeHash() string { return shapeWritesHash }

// HourBucket 返回时间所在小时的起点（Unix 毫秒）
func HourBucket(t time.Time) int64 { return t.Truncate(time.Hour).UnixMilli() }

func histogramLiteral(values []int64) string {
	parts := make([]string, len(values))
	for i, value := range values {
		parts[i] = strconv.FormatInt(value, 10)
	}
	return "{" + strings.Join(parts, ",") + "}"
}

func parseHistogram(text string) []int64 {
	out := make([]int64, ShapeHistogramSize)
	text = strings.Trim(text, "{}")
	if text == "" {
		return out
	}
	for i, part := range strings.Split(text, ",") {
		if i >= len(out) {
			break
		}
		out[i], _ = strconv.ParseInt(strings.TrimSpace(part), 10, 64)
	}
	return out
}

// errAutoIndexNoDatabase 后台写回时进程里已经没有 UNS 连接（进程或测试库已关闭）
var errAutoIndexNoDatabase = errors.New("UNS database is not open")

// backgroundAutoIndexDB 是采集写回用的连接。写回在后台循环里执行，可能晚于连接关闭，此时返回错误而不是空连接。
func backgroundAutoIndexDB(ctx context.Context) (*gorm.DB, error) {
	conn := repo.GetUnsConn(ctx)
	if conn == nil {
		return nil, errAutoIndexNoDatabase
	}
	return conn.WithContext(ctx).Session(&gorm.Session{NewDB: true}), nil
}

// FlushQueryShapeStats 批量累加查询形状统计；表不存在时什么也不做。
func FlushQueryShapeStats(ctx context.Context, rows []ShapeStatRow) error {
	if len(rows) == 0 {
		return nil
	}
	db, err := backgroundAutoIndexDB(ctx)
	if err != nil {
		return err
	}
	ready, err := autoIndexTablesReady(db)
	if err != nil || !ready {
		return err
	}
	now := autoIndexNow().UnixMilli()
	for start := 0; start < len(rows); start += shapeFlushBatch {
		end := min(start+shapeFlushBatch, len(rows))
		values := make([]string, 0, end-start)
		args := make([]any, 0, (end-start)*11)
		for _, row := range rows[start:end] {
			shape := string(row.Shape)
			if shape == "" {
				shape = "{}"
			}
			values = append(values, "(?,?,?,?::jsonb,?,?,?,?::bigint[],?,?,?)")
			args = append(args, row.CollectionID, row.ShapeHash, row.Bucket, shape, row.Calls, row.TotalMs, row.MaxMs, histogramLiteral(row.Histogram[:]), row.Timeouts, row.Rows, now)
		}
		statement := `INSERT INTO public.uns_query_shape_stat AS s (collection_id,shape_hash,bucket,shape,calls,total_ms,max_ms,histogram,timeouts,rows_returned,updated_at)
VALUES ` + strings.Join(values, ",") + `
ON CONFLICT (collection_id,shape_hash,bucket) DO UPDATE SET calls=s.calls+excluded.calls,total_ms=s.total_ms+excluded.total_ms,
 max_ms=GREATEST(s.max_ms,excluded.max_ms),histogram=ARRAY(SELECT a+b FROM unnest(s.histogram,excluded.histogram) AS h(a,b)),
 timeouts=s.timeouts+excluded.timeouts,rows_returned=s.rows_returned+excluded.rows_returned,updated_at=excluded.updated_at,
 shape=CASE WHEN excluded.shape='{}'::jsonb THEN s.shape ELSE excluded.shape END`
		if err := db.Exec(statement, args...).Error; err != nil {
			return err
		}
	}
	return nil
}

// shapeWindowStat 是一个形状在统计窗口内的合计
type shapeWindowStat struct {
	CollectionID string
	ShapeHash    string
	Shape        QueryShape
	Calls        int64
	TotalMs      float64
	MaxMs        float64
	Histogram    []int64
	Timeouts     int64
	Rows         int64
	LastBucket   int64
}

func (s *shapeWindowStat) P95() float64 { return shapeP95(s.Histogram, s.MaxMs) }

// shapeStats 是一个集合在窗口内的形状统计和写入次数
type shapeStats struct {
	Shapes map[string]*shapeWindowStat
	Writes int64
}

// loadShapeStats 读取 since（含）之后的统计，按集合、形状合计；collectionIDs 为空表示全部集合。
func loadShapeStats(db *gorm.DB, collectionIDs []string, since int64) (map[string]*shapeStats, error) {
	out := map[string]*shapeStats{}
	ready, err := autoIndexTablesReady(db)
	if err != nil || !ready {
		return out, err
	}
	var rows []struct {
		CollectionID string
		ShapeHash    string
		Bucket       int64
		Shape        string
		Calls        int64
		TotalMs      float64
		MaxMs        float64
		Histogram    string
		Timeouts     int64
		RowsReturned int64
	}
	query := db.Table("public.uns_query_shape_stat").Select("collection_id,shape_hash,bucket,shape::text AS shape,calls,total_ms,max_ms,histogram::text AS histogram,timeouts,rows_returned").Where("bucket>=?", since)
	if len(collectionIDs) > 0 {
		query = query.Where("collection_id IN ?", collectionIDs)
	}
	// 超过上限时丢最旧的小时，保住最近的统计（顾问按最近 1 小时判断要不要快建）
	if err := query.Order("bucket DESC, collection_id, shape_hash").Limit(shapeLoadLimit).Scan(&rows).Error; err != nil {
		return nil, err
	}
	for _, row := range rows {
		stats := out[row.CollectionID]
		if stats == nil {
			stats = &shapeStats{Shapes: map[string]*shapeWindowStat{}}
			out[row.CollectionID] = stats
		}
		if row.ShapeHash == shapeWritesHash {
			stats.Writes += row.Calls
			continue
		}
		item := stats.Shapes[row.ShapeHash]
		if item == nil {
			item = &shapeWindowStat{CollectionID: row.CollectionID, ShapeHash: row.ShapeHash, Histogram: make([]int64, ShapeHistogramSize)}
			stats.Shapes[row.ShapeHash] = item
		}
		var shape QueryShape
		if item.Shape.Op == "" && json.Unmarshal([]byte(row.Shape), &shape) == nil && shape.Op != "" {
			item.Shape = shape // 行按小时倒序，第一条有效的就是最新的
		}
		item.Calls += row.Calls
		item.TotalMs += row.TotalMs
		item.MaxMs = max(item.MaxMs, row.MaxMs)
		item.Timeouts += row.Timeouts
		item.Rows += row.RowsReturned
		item.LastBucket = max(item.LastBucket, row.Bucket)
		for i, n := range parseHistogram(row.Histogram) {
			item.Histogram[i] += n
		}
	}
	return out, nil
}

// indexAdvice 是 uns_index_advice 的一行
type indexAdvice struct {
	ID           string         `gorm:"column:id"`
	CollectionID string         `gorm:"column:collection_id"`
	SpecKey      string         `gorm:"column:spec_key"`
	Kind         string         `gorm:"column:kind"`
	Status       string         `gorm:"column:status"`
	IndexID      string         `gorm:"column:index_id"`
	Spec         string         `gorm:"column:spec"`
	Detail       string         `gorm:"column:detail"`
	CreatedBy    int64          `gorm:"column:created_by"`
	CreatedAt    int64          `gorm:"column:created_at"`
	UpdatedAt    int64          `gorm:"column:updated_at"`
	ExpiresAt    int64          `gorm:"column:expires_at"`
	detail       map[string]any `gorm:"-"`
}

// adviceSpec 是顾问记录里保存的规格
type adviceSpec struct {
	Fields []QueryIndexField `json:"fields"`
}

func insertAdvice(db *gorm.DB, collectionID string, fields []QueryIndexField, kind, status, indexID string, detail map[string]any, expiresAt int64) error {
	spec, _ := json.Marshal(adviceSpec{Fields: fields})
	if detail == nil {
		detail = map[string]any{}
	}
	rawDetail, _ := json.Marshal(detail)
	now := autoIndexNow().UnixMilli()
	key := ""
	if len(fields) > 0 {
		key = AutoIndexSpecKey(fields)
	}
	return db.Exec(`INSERT INTO public.uns_index_advice (id,collection_id,spec_key,kind,status,index_id,spec,detail,created_at,updated_at,expires_at)
VALUES (?,?,?,?,?,?,?::jsonb,?::jsonb,?,?,?)`, uuid.NewString(), collectionID, key, kind, status, indexID, string(spec), string(rawDetail), now, now, expiresAt).Error
}

// specBlock 是某规格当前不能自动建的原因：disabled 禁用；cooldown 7 天冷却（删过或失败）；skipped 验证不过的短冷却
type specBlock struct {
	Reason    string
	ExpiresAt int64
}

// loadSpecBlocks 读取集合的禁用与冷却；同一规格取最强的原因（disabled > cooldown > skipped）。
func loadSpecBlocks(db *gorm.DB, collectionIDs []string) (map[string]map[string]specBlock, error) {
	out := map[string]map[string]specBlock{}
	var rows []indexAdvice
	now := autoIndexNow().UnixMilli()
	query := db.Table("public.uns_index_advice").Select("collection_id,spec_key,kind,status,expires_at").
		Where("spec_key<>'' AND (kind='disable' OR (kind='drop' AND status='applied' AND expires_at>?) OR (kind='create' AND status IN ('skipped','failed') AND expires_at>?))", now, now)
	if len(collectionIDs) > 0 {
		query = query.Where("collection_id IN ?", collectionIDs)
	}
	if err := query.Scan(&rows).Error; err != nil {
		return nil, err
	}
	rank := map[string]int{"disabled": 3, "cooldown": 2, "skipped": 1}
	for _, row := range rows {
		reason := "skipped"
		switch {
		case row.Kind == adviceDisable:
			reason = "disabled"
		case row.Kind == adviceDrop || row.Status == adviceFailed:
			reason = "cooldown"
		}
		if out[row.CollectionID] == nil {
			out[row.CollectionID] = map[string]specBlock{}
		}
		if current, ok := out[row.CollectionID][row.SpecKey]; !ok || rank[reason] > rank[current.Reason] {
			out[row.CollectionID][row.SpecKey] = specBlock{Reason: reason, ExpiresAt: row.ExpiresAt}
		}
	}
	return out, nil
}

// advisorState 是 uns_index_advisor_state 的一行
type advisorState struct {
	LastRunAt int64
	Detail    map[string]any
}

func loadAdvisorState(db *gorm.DB, scope string) (advisorState, bool, error) {
	var row struct {
		LastRunAt int64
		Detail    string
	}
	err := db.Raw("SELECT last_run_at, detail::text AS detail FROM public.uns_index_advisor_state WHERE scope=?", scope).Take(&row).Error
	if errors.Is(err, gorm.ErrRecordNotFound) {
		return advisorState{Detail: map[string]any{}}, false, nil
	}
	if err != nil {
		return advisorState{}, false, err
	}
	state := advisorState{LastRunAt: row.LastRunAt, Detail: map[string]any{}}
	_ = json.Unmarshal([]byte(row.Detail), &state.Detail)
	return state, true, nil
}

func saveAdvisorState(db *gorm.DB, scope string, state advisorState) error {
	if state.Detail == nil {
		state.Detail = map[string]any{}
	}
	raw, _ := json.Marshal(state.Detail)
	return db.Exec(`INSERT INTO public.uns_index_advisor_state (scope,last_run_at,detail,updated_at) VALUES (?,?,?::jsonb,?)
ON CONFLICT (scope) DO UPDATE SET last_run_at=excluded.last_run_at,detail=excluded.detail,updated_at=excluded.updated_at`, scope, state.LastRunAt, string(raw), autoIndexNow().UnixMilli()).Error
}

// indexIDForName 由物理索引名反推任务 ID
func indexIDForName(name string) string {
	switch {
	case strings.HasPrefix(name, AutoIndexNamePrefix):
		return autoIndexIDPrefix + strings.TrimPrefix(name, AutoIndexNamePrefix)
	case strings.HasPrefix(name, "ux_"):
		return "query-index-" + strings.TrimPrefix(name, "ux_")
	case strings.HasPrefix(name, "qi_"):
		base := strings.TrimPrefix(name, "qi_")
		if i := strings.LastIndexByte(base, '_'); i > 0 {
			base = base[:i]
		}
		return "query-index-" + base
	}
	return ""
}

// utcDay 返回 UTC 当天零点（Unix 毫秒）
func utcDay(t time.Time) int64 {
	t = t.UTC()
	return time.Date(t.Year(), t.Month(), t.Day(), 0, 0, 0, 0, time.UTC).UnixMilli()
}

// snapshotIndexUsage 每天一次读取 uns_record 上平台和声明索引的 idx_scan，写入与上一次快照的增量；
// 读数比上次小（统计被重置）时增量为 NULL。当天已有快照的索引不重复写。
func snapshotIndexUsage(db *gorm.DB) (int, error) {
	now := autoIndexNow()
	day := utcDay(now)
	var current []struct {
		Name    string
		IdxScan int64
		Size    int64
	}
	if err := db.Raw(`SELECT c.relname AS name, s.idx_scan, pg_relation_size(c.oid) AS size FROM pg_stat_user_indexes s JOIN pg_class c ON c.oid=s.indexrelid
WHERE s.schemaname='public' AND s.relname='uns_record' AND (c.relname LIKE 'qa\_%' OR c.relname LIKE 'qi\_%' OR c.relname LIKE 'ux\_%')`).Scan(&current).Error; err != nil {
		return 0, err
	}
	if len(current) == 0 {
		return 0, nil
	}
	var previous []struct {
		IndexName string
		IdxScan   int64
	}
	if err := db.Raw(`SELECT DISTINCT ON (index_name) index_name, idx_scan FROM public.uns_index_usage WHERE day<? ORDER BY index_name, day DESC`, day).Scan(&previous).Error; err != nil {
		return 0, err
	}
	last := map[string]int64{}
	for _, row := range previous {
		last[row.IndexName] = row.IdxScan
	}
	collections := map[string]string{}
	var tasks []struct{ ID, CollectionID string }
	if err := db.Raw("SELECT id, data->>'collectionId' AS collection_id FROM public.uns_meta WHERE kind='index_state' AND data->>'type'='queryIndexTask'").Scan(&tasks).Error; err != nil {
		return 0, err
	}
	for _, task := range tasks {
		collections[task.ID] = task.CollectionID
	}
	written := 0
	for _, index := range current {
		var delta any
		if before, ok := last[index.Name]; !ok {
			delta = index.IdxScan
		} else if index.IdxScan >= before {
			delta = index.IdxScan - before
		}
		id := indexIDForName(index.Name)
		res := db.Exec(`INSERT INTO public.uns_index_usage (index_name,day,index_id,collection_id,idx_scan,scan_delta,size_bytes,captured_at) VALUES (?,?,?,?,?,?,?,?)
ON CONFLICT (index_name,day) DO NOTHING`, index.Name, day, id, collections[id], index.IdxScan, delta, index.Size, now.UnixMilli())
		if res.Error != nil {
			return written, res.Error
		}
		written += int(res.RowsAffected)
	}
	return written, nil
}

// indexUsage 是一个任务（全部物理索引合计）的使用情况
type indexUsage struct {
	// ZeroDays 最近窗口内有效（非 NULL）且增量为 0 的天数；Used 窗口内有增量 > 0 的快照
	ZeroDays   int
	Used       bool
	LastUsedAt int64
	Scans7d    int64
}

// loadIndexUsage 读取最近 window 内各物理索引的使用情况，按任务 ID 合并。
func loadIndexUsage(db *gorm.DB, window time.Duration) (map[string]*indexUsage, error) {
	out := map[string]*indexUsage{}
	var rows []struct {
		IndexID    string
		IndexName  string
		Day        int64
		ScanDelta  *int64
		CapturedAt int64
	}
	since := utcDay(autoIndexNow()) - window.Milliseconds()
	if err := db.Raw("SELECT index_id, index_name, day, scan_delta, captured_at FROM public.uns_index_usage WHERE day>=? AND index_id<>''", since).Scan(&rows).Error; err != nil {
		return nil, err
	}
	zero := map[string]map[int64]bool{}
	used := map[string]map[int64]bool{}
	week := utcDay(autoIndexNow()) - (7 * 24 * time.Hour).Milliseconds()
	for _, row := range rows {
		usage := out[row.IndexID]
		if usage == nil {
			usage = &indexUsage{}
			out[row.IndexID] = usage
			zero[row.IndexID], used[row.IndexID] = map[int64]bool{}, map[int64]bool{}
		}
		if row.ScanDelta == nil {
			continue
		}
		if *row.ScanDelta > 0 {
			used[row.IndexID][row.Day] = true
			usage.Used = true
			usage.LastUsedAt = max(usage.LastUsedAt, row.CapturedAt)
			if row.Day >= week {
				usage.Scans7d += *row.ScanDelta
			}
		} else {
			zero[row.IndexID][row.Day] = true
		}
	}
	for id, days := range zero {
		for day := range days {
			if !used[id][day] {
				out[id].ZeroDays++
			}
		}
	}
	return out, nil
}

// lastUsedAt 读取一批任务最近一次被使用的快照时间
func lastUsedAt(db *gorm.DB, ids []string) (map[string]int64, error) {
	out := map[string]int64{}
	if len(ids) == 0 {
		return out, nil
	}
	var rows []struct {
		IndexID string
		Last    int64
	}
	if err := db.Raw("SELECT index_id, max(captured_at) AS last FROM public.uns_index_usage WHERE index_id IN ? AND scan_delta>0 GROUP BY index_id", ids).Scan(&rows).Error; err != nil {
		return nil, err
	}
	for _, row := range rows {
		out[row.IndexID] = row.Last
	}
	return out, nil
}

// purgeAutoIndexHistory 清理过了保留期的统计、快照与顾问记录（禁用和未过期的冷却保留）。
func purgeAutoIndexHistory(db *gorm.DB) error {
	now := autoIndexNow()
	if err := db.Exec("DELETE FROM public.uns_query_shape_stat WHERE bucket<?", now.Add(-shapeStatRetention).UnixMilli()).Error; err != nil {
		return err
	}
	if err := db.Exec("DELETE FROM public.uns_index_usage WHERE day<?", now.Add(-indexUsageRetention).UnixMilli()).Error; err != nil {
		return err
	}
	return db.Exec("DELETE FROM public.uns_index_advice WHERE kind<>'disable' AND created_at<? AND expires_at<?", now.Add(-adviceRetention).UnixMilli(), now.UnixMilli()).Error
}

// RequestAutoIndex 登记一个需要尽快建的索引（$lookup 等着它）：写一条 detail.request=1 的提议，
// 由顾问在下一轮处理。ctx 必须是租户根连接（不能是请求里可能只读的事务）；已有未处理的同规格请求时不重复写。
func RequestAutoIndex(ctx context.Context, collectionID string, fields []QueryIndexField, reason string) error {
	db := repo.GetUnsConn(ctx).WithContext(ctx).Session(&gorm.Session{NewDB: true})
	ready, err := autoIndexTablesReady(db)
	if err != nil || !ready {
		return err
	}
	var pending bool
	key := AutoIndexSpecKey(fields)
	if err := db.Raw("SELECT EXISTS(SELECT 1 FROM public.uns_index_advice WHERE collection_id=? AND spec_key=? AND kind='create' AND status='proposed' AND detail->>'request'='1')", collectionID, key).Scan(&pending).Error; err != nil || pending {
		return err
	}
	return insertAdvice(db, collectionID, fields, adviceCreate, adviceProposed, "", map[string]any{"request": "1", "reason": reason}, 0)
}

// RequestAutoIndexForShape 登记一个出现 QUERY_TIMEOUT 的形状，顾问下一轮直接验证（不等小时累计）。
func RequestAutoIndexForShape(ctx context.Context, collectionID, shapeHash string) error {
	db, err := backgroundAutoIndexDB(ctx)
	if err != nil {
		return err
	}
	ready, err := autoIndexTablesReady(db)
	if err != nil || !ready {
		return err
	}
	var pending bool
	if err := db.Raw("SELECT EXISTS(SELECT 1 FROM public.uns_index_advice WHERE collection_id=? AND kind='create' AND status='proposed' AND detail->>'request'='1' AND detail->>'shapeHash'=?)", collectionID, shapeHash).Scan(&pending).Error; err != nil || pending {
		return err
	}
	return insertAdvice(db, collectionID, nil, adviceCreate, adviceProposed, "", map[string]any{"request": "1", "reason": "timeout", "shapeHash": shapeHash}, 0)
}
