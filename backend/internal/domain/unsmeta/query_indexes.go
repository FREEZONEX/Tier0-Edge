package unsmeta

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"strconv"
	"strings"
	"time"

	"backend/internal/fieldpath"
	"backend/internal/repo"
	"github.com/jackc/pgx/v5/pgconn"
	"github.com/zeromicro/go-zero/core/logx"
	"gorm.io/gorm"
	"gorm.io/gorm/clause"
)

// QueryIndex 是持久任务的内部编译结构；公开声明使用 IndexSpec。
type QueryIndex struct {
	Unique bool              `json:"unique,omitempty"`
	Spec   IndexSpec         `json:"spec"`
	Name   string            `json:"name"`
	Kind   string            `json:"kind"`
	Type   string            `json:"type"`
	Fields []QueryIndexField `json:"fields"`
}
type QueryIndexField struct {
	Field     string `json:"field"`
	Direction string `json:"direction"`
	// Form 是自动索引的每列写法（json / scalar）；声明任务省略，沿用 _j / _v 两个物理索引的整体写法。
	// omitempty 保证声明任务的 JSON 不变，queryIndexID 不会因此换 ID 重建。
	Form string `json:"form,omitempty"`
}
type QueryIndexState struct {
	Spec      IndexSpec `json:"spec"`
	Name      string    `json:"name"`
	Kind      string    `json:"kind"`
	Status    string    `json:"status"`
	ErrorCode string    `json:"errorCode,omitempty"`
	Message   string    `json:"message,omitempty"`
	// legacy 为 true 表示租户自动索引关着（off）：声明的普通索引按旧方式建，状态照实报告
	legacy bool
}
type queryIndexTask struct {
	Type         string     `json:"type"`
	CollectionID string     `json:"collectionId"`
	Index        QueryIndex `json:"index"`
	Schema       *Schema    `json:"schema"`
	Status       string     `json:"status"`
	ErrorCode    string     `json:"errorCode,omitempty"`
	Message      string     `json:"message,omitempty"`
	// 以下字段只用于平台管理的任务；缺 Origin 是 App 声明的任务（兼容存量）。
	// Origin=auto 的任务不随集合声明调度：scheduleQueryIndexes 不新建、不标 removing，只由顾问和集合退休处理。
	Origin string `json:"origin,omitempty"`
	// TakenOverAt 存量非唯一声明任务被平台接管的时间（Unix 毫秒），回收规则的 14 天从这里算；新建的自动索引为 0
	TakenOverAt int64 `json:"takenOverAt,omitempty"`
	// Pinned 固定：顾问不删除、不重建
	Pinned bool `json:"pinned,omitempty"`
	// Reason 为哪类查询建的（形状哈希、调用次数、建前 p95、超时次数）；接管的任务为空
	Reason *AutoIndexReason `json:"reason,omitempty"`
	// ReadyAt 物理索引就绪时间（Unix 毫秒），24 小时复核从这里算
	ReadyAt int64 `json:"readyAt,omitempty"`
	// P95AfterMs 就绪 24 小时后同一形状的真实 p95；未复核为空
	P95AfterMs *float64 `json:"p95AfterMs,omitempty"`
	// TTLPending keeps a newly declared TTL from expiring records until the App
	// release that declared it is healthy and committed. Existing/manual tasks
	// omit this field and remain active.
	TTLPending bool `json:"ttlPending,omitempty"`
	// Replaces 重建时被本任务替换的旧任务 ID；新索引就绪且复核通过后旧任务才标 removing
	Replaces []string `json:"replaces,omitempty"`
}

const (
	queryIndexHypertableLockTimeout      = 5 * time.Second
	queryIndexHypertableStatementTimeout = 2 * time.Minute
	// queryIndexBuildTimeout 一次声明索引任务（含 CREATE INDEX CONCURRENTLY）的上限；执行期间持有会话级 advisory lock
	queryIndexBuildTimeout = 5 * time.Minute
	// AutoIndexBuildTimeout 自动索引任务的上限；超时后清掉 INVALID 索引、标 failed，由顾问冷却 7 天，不立即重试
	AutoIndexBuildTimeout = 30 * time.Minute
)

// autoIndexBuildTimeout、autoIndexCleanupDDL 测试可以替换
var (
	autoIndexBuildTimeout = AutoIndexBuildTimeout
	autoIndexCleanupDDL   = queryIndexDDL
)

// FailAutoIndexBuildForTest 让自动索引构建在 timeout 后超时，并让超时后的清理失败；返回恢复函数，只给测试用
func FailAutoIndexBuildForTest(timeout time.Duration) func() {
	previousTimeout, previousDDL := autoIndexBuildTimeout, autoIndexCleanupDDL
	autoIndexBuildTimeout = timeout
	autoIndexCleanupDDL = func(*gorm.DB, bool, string) error { return errors.New("cleanup failed for test") }
	return func() { autoIndexBuildTimeout, autoIndexCleanupDDL = previousTimeout, previousDDL }
}

// 根据实际存储判断 DDL 能力，安装扩展但尚未转换的普通表仍可并发建索引。
func queryIndexHypertable(db *gorm.DB, table string) (bool, error) {
	var catalogAvailable bool
	if err := db.Raw("SELECT to_regclass('timescaledb_information.hypertables') IS NOT NULL").Scan(&catalogAvailable).Error; err != nil || !catalogAvailable {
		return false, err
	}
	var hypertable bool
	err := db.Raw("SELECT EXISTS(SELECT 1 FROM timescaledb_information.hypertables WHERE hypertable_schema='public' AND hypertable_name=?)", table).Scan(&hypertable).Error
	return hypertable, err
}

// Hypertable 不支持并发创建索引，使用有界事务 DDL，超时设置随事务结束恢复。
func queryIndexDDL(db *gorm.DB, hypertable bool, statement string) error {
	if !hypertable {
		return db.Exec(statement).Error
	}
	return db.Transaction(func(tx *gorm.DB) error {
		if err := tx.Exec("SELECT set_config('lock_timeout', ?, true), set_config('statement_timeout', ?, true)", strconv.FormatInt(queryIndexHypertableLockTimeout.Milliseconds(), 10), strconv.FormatInt(queryIndexHypertableStatementTimeout.Milliseconds(), 10)).Error; err != nil {
			return err
		}
		return tx.Exec(statement).Error
	})
}

func queryIndexSchema(d Document, kind string) *Schema {
	if kind == "records" {
		return d.RecordSchema
	}
	// A physical Sample field index covers every Record in the Table.
	if d.SampleSchemaMode == RecordSampleSchemaMode {
		return nil
	}
	return d.SampleSchema
}
func indexField(schema *Schema, kind, path string) (*Schema, string, error) {
	parts, err := ParseFieldPath(path)
	if err != nil || len(parts) == 0 {
		return nil, "", ErrSchema
	}
	columns := map[string]string{"_id": "id", "_meta.collectionId": "collection_id", "_meta.recordId": "record_id", "_meta.sourceId": "source_id", "_meta.sourceTime": "source_time", "_meta.streamId": "stream_id", "_meta.bindingId": "binding_id", "_meta.quality": "quality", "_meta.revision": "revision", "_meta.createdAt": "created_at", "_meta.updatedAt": "updated_at", "_meta.time": "time", "_meta.receivedAt": "received_at"}
	if column, ok := columns[path]; ok {
		typ := "string"
		if strings.Contains(path, "At") || strings.Contains(path, "Time") || strings.HasSuffix(path, ".time") || strings.HasSuffix(path, ".revision") {
			typ = "integer"
		}
		if kind == "records" && (column == "record_id" || column == "time" || column == "quality" || column == "stream_id" || column == "binding_id" || column == "received_at") {
			return nil, "", ErrSchema
		}
		if kind == "samples" && (column == "revision" || column == "created_at" || column == "updated_at" || column == "source_time") {
			return nil, "", ErrSchema
		}
		return &Schema{Type: typ}, column, nil
	}
	if parts[0] == "_id" || parts[0] == "_meta" {
		return nil, "", ErrSchema
	}
	field, ok := SchemaField(schema, parts)
	if !ok {
		return nil, "", ErrSchema
	}
	return field, "", nil
}
func ValidateQueryIndexes(d Document) error { return ValidateIndexes(d) }
func indexLiteral(s string) string          { return fieldpath.PGTextLiteral(s) }

// queryIndexID 只对影响物理表达式的输入哈希：唯一索引不依赖 schema；普通索引只依赖被索引路径的类型
// （integer 与 number 编译为相同表达式）。无关字段的结构变化不会让索引换 ID 重建。
func queryIndexID(collectionID string, index QueryIndex, schema *Schema) string {
	var types any
	if !index.Unique {
		fieldTypes := make([]string, len(index.Fields))
		for i, field := range index.Fields {
			if s, _, err := indexField(schema, index.Kind, field.Field); err == nil {
				fieldTypes[i] = s.Type
				if s.Type == "integer" {
					fieldTypes[i] = "number"
				}
			}
		}
		types = fieldTypes
	}
	raw, _ := json.Marshal([]any{collectionID, index, types})
	sum := sha256.Sum256(raw)
	return "query-index-" + hex.EncodeToString(sum[:16])
}
func queryIndexNames(id string, index QueryIndex) []string {
	if IsAutoQueryIndexID(id) {
		// 自动索引每列各自选写法，只建一个物理索引
		return []string{AutoIndexNamePrefix + strings.TrimPrefix(id, autoIndexIDPrefix)}
	}
	base := "qi_" + strings.TrimPrefix(id, "query-index-")
	if index.Unique {
		return []string{"ux_" + strings.TrimPrefix(id, "query-index-")}
	}
	if index.Type == "gin" {
		return []string{base + "_g"}
	}
	hasData := false
	for _, field := range index.Fields {
		parts, _ := ParseFieldPath(field.Field)
		if len(parts) > 0 && parts[0] != "_id" && parts[0] != "_meta" {
			hasData = true
			break
		}
	}
	if !hasData {
		return []string{base + "_v"}
	}
	return []string{base + "_j", base + "_v"}
}

// queryIndexExpressions 生成索引列表达式。声明任务由 scalar 选整体写法（_j 为 false、_v 为 true）；
// 列上带 Form 的自动索引按列选写法，忽略 scalar。
func queryIndexExpressions(task queryIndexTask, scalar bool) ([]string, error) {
	terms := []string{}
	for _, field := range task.Index.Fields {
		s, column, err := indexField(task.Schema, task.Index.Kind, field.Field)
		if err != nil {
			return nil, err
		}
		scalar := scalar
		switch field.Form {
		case "":
		case IndexFormJSON:
			scalar = false
		case IndexFormScalar:
			scalar = true
		default:
			return nil, ErrSchema
		}
		expr := column
		if expr == "" {
			parts, _ := ParseFieldPath(field.Field)
			quoted := []string{}
			for _, part := range parts {
				quoted = append(quoted, indexLiteral(part))
			}
			expr = "jsonb_extract_path(data," + strings.Join(quoted, ",") + ")"
			if !scalar && task.Index.Type == "btree" && !task.Index.Unique {
				expr = "COALESCE(" + expr + ",'null'::jsonb)"
			}
			if scalar {
				expr = "(" + expr + " #>> '{}')"
				if s.Type == "number" || s.Type == "integer" {
					expr = "(" + expr + ")::numeric"
				} else if s.Type == "boolean" {
					expr = "(" + expr + ")::boolean"
				}
			}
		}
		term := "(" + expr + ")"
		if task.Index.Type == "btree" && !task.Index.Unique {
			term += " " + strings.ToUpper(field.Direction)
			// 排序编译器对非空系统列不写 NULLS，自动索引按同样写法建，方向才能匹配
			if field.Form == "" || column == "" {
				term += " NULLS LAST"
			}
		}
		terms = append(terms, term)
	}
	return terms, nil
}

// Reconciliation intent is in the same UNS transaction as the collection.
// DDL never runs under the metadata writer lock or the caller's transaction.
func scheduleQueryIndexes(tx *gorm.DB, collectionID string, doc Document, retryFailed bool) error {
	var owner repo.UnsMeta
	mounted, active := false, true
	if err := tx.Select("mount_id", "deleted_at").Where("kind='collection' AND id=?", collectionID).Take(&owner).Error; err == nil {
		mounted, active = owner.MountID != nil, owner.DeletedAt == 0
	} else if !errors.Is(err, gorm.ErrRecordNotFound) {
		return err
	}
	var existing []repo.UnsMeta
	if err := tx.Where("kind='index_state' AND data->>'type'='queryIndexTask' AND data->>'collectionId'=?", collectionID).Find(&existing).Error; err != nil {
		return err
	}
	// off 模式保持旧行为：声明的普通索引照常建任务。其余模式下 Record 上非唯一、非 TTL 的声明只是提示，交给平台。
	mode := AutoIndexModeOf(tx.Statement.Context)
	wanted := map[string]queryIndexTask{}
	for position, index := range queryIndexes(doc) {
		if mounted && (index.Unique || index.Spec.ExpireAfterSeconds > 0) {
			continue
		}
		if mode != AutoIndexModeOff && IndexManagedBy(doc.Indexes[position]) == IndexManagedByPlatform {
			continue
		}
		schema := queryIndexSchema(doc, index.Kind)
		id := queryIndexID(collectionID, index, schema)
		wanted[id] = queryIndexTask{Type: "queryIndexTask", CollectionID: collectionID, Index: index, Schema: schema, Status: "pending"}
	}
	// 配额按调度后该集合将保有的物理索引计；后台补调度已归档集合时不重复报错。
	if active {
		if err := checkWorkspaceIndexQuota(tx, collectionID, wanted); err != nil {
			return err
		}
	}
	for _, row := range existing {
		var task queryIndexTask
		if err := json.Unmarshal(row.Data, &task); err != nil {
			return err
		}
		if pendingTask, ok := wanted[row.ID]; ok && task.TTLPending {
			pendingTask.TTLPending = true
			wanted[row.ID] = pendingTask
		}
	}
	for _, row := range existing {
		var task queryIndexTask
		if err := json.Unmarshal(row.Data, &task); err != nil {
			return err
		}
		if task.Origin == IndexOriginAuto {
			// 平台管理的任务（含接管的存量声明任务）不随声明变化，也不能被声明重排覆盖掉 origin 等字段
			delete(wanted, row.ID)
			continue
		}
		if mode != AutoIndexModeOff && task.Status != "removing" && task.Status != "removed" && isPlatformTask(task, &doc) {
			// 接管（幂等）：存量普通声明任务改由平台管理，不删物理索引
			now := time.Now().UnixMilli()
			if err := tx.Exec(`UPDATE public.uns_meta SET data=data||jsonb_build_object('origin','auto','takenOverAt',?::bigint),revision=revision+1,updated_at=?
WHERE kind='index_state' AND id=? AND COALESCE(data->>'origin','')=''`, now, now, row.ID).Error; err != nil {
				return err
			}
			delete(wanted, row.ID)
			continue
		}
		if _, ok := wanted[row.ID]; ok && (task.Status == "ready" || task.Status == "building" || task.Status == "pending" || task.Status == "failed" && !retryFailed) {
			valid := true
			if task.Status == "ready" {
				for _, name := range queryIndexNames(row.ID, task.Index) {
					if err := tx.Raw("SELECT COALESCE((SELECT indisvalid AND indisready FROM pg_index WHERE indexrelid=to_regclass(?)),false)", "public."+name).Scan(&valid).Error; err != nil {
						return err
					}
					if !valid {
						break
					}
				}
			}
			if valid {
				delete(wanted, row.ID)
				continue
			}
		}
		if _, ok := wanted[row.ID]; ok {
			continue
		}
		if task.Status == "removed" || task.Status == "removing" {
			continue
		}
		task.Status = "removing"
		task.ErrorCode = ""
		task.Message = ""
		raw, _ := json.Marshal(task)
		if err := tx.Model(&repo.UnsMeta{}).Where("kind='index_state' AND id=?", row.ID).Updates(map[string]any{"data": string(raw), "updated_at": time.Now().UnixMilli(), "revision": gorm.Expr("revision+1")}).Error; err != nil {
			return err
		}
	}
	for id, task := range wanted {
		raw, _ := json.Marshal(task)
		now := time.Now().UnixMilli()
		row := repo.UnsMeta{Kind: "index_state", ID: id, Data: raw, Revision: 1, CreatedAt: now, UpdatedAt: now}
		if err := tx.Clauses(clause.OnConflict{Columns: []clause.Column{{Name: "kind"}, {Name: "id"}}, DoUpdates: clause.Assignments(map[string]any{"data": string(raw), "updated_at": now, "revision": gorm.Expr("uns_meta.revision+1")})}).Create(&row).Error; err != nil {
			return err
		}
	}
	return nil
}

func RunQueryIndexWorker(ctx context.Context) {
	timer := time.NewTicker(time.Second)
	defer timer.Stop()
	cursor := ""
	nextScan := time.Time{}
	nextAdvisor := time.Time{}
	for {
		select {
		case <-ctx.Done():
			return
		case <-timer.C:
			// Collection declarations may arrive through Fleet/import paths that do
			// not call Save. Page through persisted definitions so local physical
			// indexes converge without replicating their internal runtime tasks.
			var rows []repo.UnsMeta
			if time.Now().Before(nextScan) {
				// Continue queued DDL work between complete declaration scans.
			} else if err := repo.GetUnsConn(ctx).Where("kind='collection' AND id>?", cursor).Order("id").Limit(50).Find(&rows).Error; err != nil {
				if ctx.Err() == nil {
					logx.Errorf("UNS query index declarations: %v", err)
				}
			} else {
				for _, row := range rows {
					cursor = row.ID
					var doc Document
					if decodeNumbers(row.Data, &doc) != nil || ValidateQueryIndexes(doc) != nil {
						continue
					}
					if err := repo.GetUnsConn(ctx).Transaction(func(tx *gorm.DB) error {
						if err := lockMetadata(tx, true); err != nil {
							return err
						}
						var current repo.UnsMeta
						if err := tx.Where("kind='collection' AND id=?", row.ID).Take(&current).Error; err != nil {
							return err
						}
						if current.Revision != row.Revision {
							return nil
						}
						return scheduleQueryIndexes(tx, row.ID, doc, false)
					}); err != nil && ctx.Err() == nil {
						logx.Errorf("UNS query index schedule: %v", err)
					}
				}
				if len(rows) < 50 {
					cursor = ""
					nextScan = time.Now().Add(time.Minute)
				}
			}
			if !time.Now().Before(nextAdvisor) {
				nextAdvisor = time.Now().Add(time.Minute)
				if due, err := IndexAdvisorDue(ctx); err != nil {
					logx.Errorf("UNS index advisor schedule: %v", err)
				} else if due {
					if _, err := RunIndexAdvisor(ctx); err != nil && ctx.Err() == nil {
						logx.Errorf("UNS index advisor: %v", err)
					}
				}
			}
			if err := ReconcileQueryIndex(ctx); err != nil && ctx.Err() == nil {
				logx.Errorf("UNS query index worker: %v", err)
			}
		}
	}
}

func QueryIndexPending(ctx context.Context) (bool, error) {
	var pending bool
	err := repo.GetUnsConn(ctx).Raw("SELECT EXISTS(SELECT 1 FROM public.uns_meta WHERE kind='index_state' AND data->>'type'='queryIndexTask' AND data->>'status' IN ('pending','building','removing'))").Scan(&pending).Error
	return pending, err
}

// Enterprise uses a pinned session advisory lock for one index builder.
func ReconcileQueryIndex(ctx context.Context) error {
	bounded, cancel := context.WithTimeout(ctx, autoIndexBuildTimeout)
	defer cancel()
	return repo.GetUnsConn(ctx).Connection(func(db *gorm.DB) error {
		db = db.Session(&gorm.Session{NewDB: true})
		var locked bool
		if err := db.Raw("SELECT pg_try_advisory_lock(814206112)").Scan(&locked).Error; err != nil || !locked {
			return err
		}
		defer func() {
			clean, stop := context.WithTimeout(context.WithoutCancel(ctx), 5*time.Second)
			defer stop()
			db.WithContext(clean).Exec("SELECT pg_advisory_unlock(814206112)")
		}()
		db = db.WithContext(bounded)
		// 硬删除集合退出声明扫描后清理全部索引。Namespace / App 回收保留历史数据及查询索引；
		// 仅旧版 App 归档墓碑（recordsArchivedAt）退役非唯一索引，保留恢复约束。
		if err := db.Exec(`UPDATE public.uns_meta SET data=jsonb_set(data,'{status}','"removing"'::jsonb),revision=revision+1,updated_at=?
WHERE kind='index_state' AND id IN (SELECT t.id FROM public.uns_meta t WHERE t.kind='index_state' AND t.data->>'type'='queryIndexTask' AND t.data->>'status'<>'removing'
AND NOT EXISTS(SELECT 1 FROM public.uns_meta c WHERE c.kind='collection' AND c.id=t.data->>'collectionId' AND (c.deleted_at=0 OR COALESCE(c.data->>'ownerAppId','')='' OR COALESCE((c.data->>'recordsArchivedAt')::bigint,0)=0 OR COALESCE((t.data->'index'->>'unique')::boolean,false))) LIMIT 50)
`, time.Now().UnixMilli()).Error; err != nil {
			return err
		}
		var row repo.UnsMeta
		err := db.Where("kind='index_state' AND data->>'type'='queryIndexTask' AND data->>'status' IN ('pending','building','removing')").Order("CASE WHEN data->>'status'='removing' THEN 2 WHEN data->>'origin'='auto' THEN 1 ELSE 0 END,updated_at,id").Take(&row).Error
		if errors.Is(err, gorm.ErrRecordNotFound) {
			return nil
		}
		if err != nil {
			return err
		}
		var task queryIndexTask
		if err = json.Unmarshal(row.Data, &task); err != nil {
			return err
		}
		removing := task.Status == "removing"
		auto := task.Origin == IndexOriginAuto
		if !auto {
			declared, cancelDeclared := context.WithTimeout(bounded, queryIndexBuildTimeout)
			defer cancelDeclared()
			bounded = declared
			db = db.WithContext(bounded)
		}

		if removing && task.Index.Unique {
			var current repo.UnsMeta
			// 已归档集合没有替代索引需要等待，直接删除。
			if e := db.Where("kind='collection' AND id=? AND deleted_at=0", task.CollectionID).Take(&current).Error; e == nil {
				var doc Document
				if e = decodeNumbers(current.Data, &doc); e != nil {
					return e
				}
				for _, replacement := range queryIndexes(doc) {
					if replacement.Unique {
						var ready bool
						id := queryIndexID(task.CollectionID, replacement, queryIndexSchema(doc, replacement.Kind))
						if id == row.ID {
							continue
						}
						if e = db.Raw("SELECT EXISTS(SELECT 1 FROM public.uns_meta t JOIN pg_index p ON p.indexrelid=to_regclass(?) WHERE t.kind='index_state' AND t.id=? AND t.data->>'status'='ready' AND p.indisvalid AND p.indisready)", "public."+queryIndexNames(id, replacement)[0], id).Scan(&ready).Error; e != nil {
							return e
						}
						if !ready {
							return db.Model(&repo.UnsMeta{}).Where("kind='index_state' AND id=?", row.ID).Update("updated_at", time.Now().UnixMilli()).Error
						}
					}
				}
			} else if !errors.Is(e, gorm.ErrRecordNotFound) {
				return e
			}
		}
		if !removing {
			task.Status = "building"
			raw, _ := json.Marshal(task)
			res := db.Model(&repo.UnsMeta{}).Where("kind='index_state' AND id=? AND revision=?", row.ID, row.Revision).Updates(map[string]any{"data": string(raw), "updated_at": time.Now().UnixMilli(), "revision": row.Revision + 1})
			if res.Error != nil {
				return res.Error
			}
			if res.RowsAffected == 0 {
				return nil
			}
			row.Revision++
		}
		tableName := "uns_record"
		if task.Index.Kind == "samples" {
			tableName = "uns_sample"
		}
		hypertable, err := queryIndexHypertable(db, tableName)
		if err != nil {
			return err
		}
		concurrently := " CONCURRENTLY"
		if hypertable {
			concurrently = ""
		}
		names := queryIndexNames(row.ID, task.Index)
		for i, name := range names {
			var valid bool
			err = db.Raw("SELECT COALESCE((SELECT indisvalid AND indisready FROM pg_index WHERE indexrelid=to_regclass(?)),false)", "public."+name).Scan(&valid).Error
			if err != nil {
				break
			}
			if removing || !valid {
				err = queryIndexDDL(db, hypertable, "DROP INDEX"+concurrently+" IF EXISTS public."+name)
				if err != nil {
					break
				}
			}
			if removing || valid {
				continue
			}
			var terms []string
			terms, err = queryIndexExpressions(task, i == 1)
			if err != nil {
				break
			}
			predicate := "collection_id=" + indexLiteral(task.CollectionID)
			if task.Index.Kind == "records" {
				predicate += " AND deleted_at IS NULL"
			}
			unique := ""
			if task.Index.Unique {
				unique = "UNIQUE "
			}
			err = queryIndexDDL(db, hypertable, "CREATE "+unique+"INDEX"+concurrently+" "+name+" ON public."+tableName+" USING "+task.Index.Type+" ("+strings.Join(terms, ",")+") WHERE "+predicate)
			if err != nil {
				break
			}
		}

		if err != nil && !removing && bounded.Err() == nil {
			for _, name := range names {
				var valid bool
				if e := db.Raw("SELECT COALESCE((SELECT indisvalid FROM pg_index WHERE indexrelid=to_regclass(?)),false)", "public."+name).Scan(&valid).Error; e != nil {
					return e
				}
				if !valid {
					if e := queryIndexDDL(db, hypertable, "DROP INDEX"+concurrently+" IF EXISTS public."+name); e != nil {
						return e
					}
				}
			}
		}
		if err == nil && !removing {
			for _, name := range names {
				var valid bool
				if checkErr := db.Raw("SELECT COALESCE((SELECT indisvalid AND indisready FROM pg_index WHERE indexrelid=to_regclass(?)),false)", "public."+name).Scan(&valid).Error; checkErr != nil {
					err = checkErr
					break
				}
				if !valid {
					err = errors.New("index build did not produce a valid index")
					break
				}
			}
		}
		if bounded.Err() != nil {
			if auto && !removing && ctx.Err() == nil {
				return failTimedOutAutoIndex(ctx, db, row, task, names, hypertable, concurrently)
			}
			return bounded.Err()
		} // retain building for restart/retry
		if err == nil && removing {
			return db.Where("kind='index_state' AND id=? AND revision=?", row.ID, row.Revision).Delete(&repo.UnsMeta{}).Error
		}
		task.Status = "ready"
		if removing {
			task.Status = "removed"
		} else if err == nil {
			task.ReadyAt = time.Now().UnixMilli()
		}
		if err != nil {
			task.Status = "failed"
			task.ErrorCode = "INDEX_BUILD_FAILED"
			task.Message = "Index construction failed; check declared field types and database resources, then save indexes again to retry"
			var pg *pgconn.PgError
			if errors.As(err, &pg) {
				task.ErrorCode = "INDEX_BUILD_" + pg.Code
			}
		}
		raw, _ := json.Marshal(task)
		return db.Model(&repo.UnsMeta{}).Where("kind='index_state' AND id=? AND revision=?", row.ID, row.Revision).Updates(map[string]any{"data": string(raw), "updated_at": time.Now().UnixMilli(), "revision": gorm.Expr("revision+1")}).Error
	})
}

func QueryIndexStates(ctx context.Context, collectionID string, doc Document) ([]QueryIndexState, error) {
	states, err := QueryIndexStatesBatch(ctx, map[string]Document{collectionID: doc})
	return states[collectionID], err
}

// QueryIndexStatesBatch 在一次调用内批量读取持久状态和物理索引，不缓存就绪状态。
// 调用方仍负责集合授权；挂载唯一索引和已移除声明沿用单集合查询的规则。
func QueryIndexStatesBatch(ctx context.Context, docs map[string]Document) (map[string][]QueryIndexState, error) {
	result := make(map[string][]QueryIndexState, len(docs))
	if len(docs) == 0 {
		return result, nil
	}
	ids, taskIDs := make([]string, 0, len(docs)), []string{}
	for id, doc := range docs {
		ids = append(ids, id)
		for _, index := range queryIndexes(doc) {
			taskIDs = append(taskIDs, queryIndexID(id, index, queryIndexSchema(doc, index.Kind)))
		}
	}
	db := repo.GetUnsConn(ctx)
	var owners []repo.UnsMeta
	if err := db.Select("id", "mount_id").Where("kind='collection' AND id IN ?", ids).Find(&owners).Error; err != nil {
		return nil, err
	}
	if len(owners) != len(docs) {
		return nil, gorm.ErrRecordNotFound
	}
	mounted := map[string]bool{}
	for _, owner := range owners {
		mounted[owner.ID] = owner.MountID != nil
	}
	var rows []repo.UnsMeta
	if err := db.Where("kind='index_state' AND (id IN ? OR (data->>'type'='queryIndexTask' AND data->>'collectionId' IN ? AND data->>'status' IN ('removing','failed')))", taskIDs, ids).Find(&rows).Error; err != nil {
		return nil, err
	}
	byID := map[string]repo.UnsMeta{}
	for _, row := range rows {
		byID[row.ID] = row
	}
	physicalNames := []string{}
	legacy := AutoIndexModeOf(ctx) == AutoIndexModeOff
	for id, doc := range docs {
		states := make([]QueryIndexState, 0, len(queryIndexes(doc)))
		for _, index := range queryIndexes(doc) {
			taskID := queryIndexID(id, index, queryIndexSchema(doc, index.Kind))
			state := QueryIndexState{Name: index.Name, Kind: index.Kind, Status: "pending", Spec: index.Spec, legacy: legacy}
			if mounted[id] && index.Unique {
				state.Status = "managedAtSource"
			} else if row, ok := byID[taskID]; ok {
				var task queryIndexTask
				if err := json.Unmarshal(row.Data, &task); err != nil {
					return nil, err
				}
				state.Status, state.ErrorCode, state.Message = task.Status, task.ErrorCode, task.Message
			}
			if state.Status == "ready" {
				physicalNames = append(physicalNames, queryIndexNames(taskID, index)...)
			}
			states = append(states, state)
		}
		result[id] = states
	}
	valid := map[string]bool{}
	if len(physicalNames) > 0 {
		var physical []struct {
			Name  string
			Valid bool
		}
		if err := db.Raw("SELECT c.relname AS name, p.indisvalid AND p.indisready AS valid FROM pg_class c JOIN pg_namespace n ON n.oid=c.relnamespace JOIN pg_index p ON p.indexrelid=c.oid WHERE n.nspname='public' AND c.relname IN ?", physicalNames).Scan(&physical).Error; err != nil {
			return nil, err
		}
		for _, index := range physical {
			valid[index.Name] = index.Valid
		}
	}
	for id, doc := range docs {
		for position, index := range queryIndexes(doc) {
			state := &result[id][position]
			if state.Status != "ready" {
				continue
			}
			for _, name := range queryIndexNames(queryIndexID(id, index, queryIndexSchema(doc, index.Kind)), index) {
				if !valid[name] {
					state.Status, state.ErrorCode, state.Message = "failed", "INDEX_NOT_READY", "Physical index is unavailable; save indexes again to rebuild"
					break
				}
			}
		}
	}
	// 已移除声明的清理失败仍需展示；同名旧版本保持隐藏。
	for _, row := range rows {
		var task queryIndexTask
		if err := json.Unmarshal(row.Data, &task); err != nil {
			return nil, err
		}
		doc, ok := docs[task.CollectionID]
		// 平台管理的任务（新建的和接管的）只出现在 autoIndexes 里：混进 indexStatus 会让老 SDK 的 assertIndexesReady 重复匹配
		if !ok || task.Type != "queryIndexTask" || task.Origin == IndexOriginAuto || (task.Status != "removing" && task.Status != "failed") {
			continue
		}
		declared := false
		for _, index := range queryIndexes(doc) {
			if index.Name == task.Index.Name {
				declared = true
				break
			}
		}
		if !declared {
			result[task.CollectionID] = append(result[task.CollectionID], QueryIndexState{Name: task.Index.Name, Kind: task.Index.Kind, Status: task.Status, ErrorCode: task.ErrorCode, Message: task.Message, Spec: task.Index.Spec, legacy: legacy})
		}
	}
	return result, nil
}

// ReadyQueryIndex requires the exact declared configuration and valid physical
// index. A failed/missing build is never advertised as usable for a lookup.
func ReadyQueryIndex(ctx context.Context, collectionID, kind, field string) (bool, error) {
	return readyLeadingQueryIndex(ctx, collectionID, kind, field, false)
}

// ReadyLeadingUniqueQueryIndex 检查可用于首列等值关联的唯一索引，不代表首列本身唯一。
func ReadyLeadingUniqueQueryIndex(ctx context.Context, collectionID, kind, field string) (bool, error) {
	return readyLeadingQueryIndex(ctx, collectionID, kind, field, true)
}

func readyLeadingQueryIndex(ctx context.Context, collectionID, kind, field string, unique bool) (bool, error) {
	_, doc, err := readCollection(ctx, ctx, collectionID)
	if err != nil {
		return false, err
	}
	parts, err := ParseFieldPath(field)
	if err != nil {
		return false, err
	}
	canonical := FormatFieldPath(parts)
	if !unique {
		if ready, err := readyLeadingAutoIndex(ctx, collectionID, kind, canonical); err != nil || ready {
			return ready, err
		}
	}
	for _, index := range queryIndexes(doc) {
		if index.Unique != unique || index.Kind != kind || index.Type != "btree" || len(index.Fields) == 0 {
			continue
		}
		first, _ := ParseFieldPath(index.Fields[0].Field)
		if FormatFieldPath(first) != canonical {
			continue
		}
		id := queryIndexID(collectionID, index, queryIndexSchema(doc, kind))
		names := queryIndexNames(id, index)
		var ready bool
		err := repo.GetUnsConn(ctx).Raw("SELECT EXISTS(SELECT 1 FROM public.uns_meta t JOIN pg_index p ON p.indexrelid=to_regclass(?) WHERE t.kind='index_state' AND t.id=? AND t.data->>'status'='ready' AND p.indisvalid AND p.indisready AND p.indisunique=?)", "public."+names[0], id, unique).Scan(&ready).Error
		if err != nil || ready {
			return ready, err
		}
	}
	return false, nil
}

// ReadyUniqueIndex 同时验证配置、持久状态和物理索引，不能仅凭已保存的声明准入。
func ReadyUniqueIndex(ctx context.Context, collectionID string, equalities map[string]bool) (bool, error) {
	_, doc, err := collection(ctx, ctx, collectionID)
	if err != nil {
		return false, err
	}
	for _, index := range queryIndexes(doc) {
		if !index.Unique {
			continue
		}
		covered := true
		for _, field := range index.Fields {
			parts, _ := ParseFieldPath(field.Field)
			covered = covered && equalities[FormatFieldPath(parts)]
		}
		if !covered {
			continue
		}
		id := queryIndexID(collectionID, index, queryIndexSchema(doc, "records"))
		name := queryIndexNames(id, index)[0]
		var ready bool
		err := repo.GetUnsConn(ctx).Raw("SELECT EXISTS(SELECT 1 FROM public.uns_meta t JOIN pg_index p ON p.indexrelid=to_regclass(?) WHERE t.kind='index_state' AND t.id=? AND t.data->>'status'='ready' AND p.indisunique AND p.indisvalid AND p.indisready)", "public."+name, id).Scan(&ready).Error
		if err != nil || ready {
			return ready, err
		}
	}
	return false, nil
}

// failTimedOutAutoIndex 自动索引超过 30 分钟：清掉建了一半的 INVALID 索引，标 failed（INDEX_BUILD_TIMEOUT），
// 不保留 building 重试；顾问下一轮把同一规格冷却 7 天。
// 清理失败也照样标 failed：顾问随后把它改成 removing（DROP IF EXISTS 再清一次）并冷却 7 天；
// 留在 building 会让 worker 一轮轮重建。
func failTimedOutAutoIndex(ctx context.Context, db *gorm.DB, row repo.UnsMeta, task queryIndexTask, names []string, hypertable bool, concurrently string) error {
	cleanup, cancel := context.WithTimeout(context.WithoutCancel(ctx), 2*time.Minute)
	defer cancel()
	db = db.WithContext(cleanup).Session(&gorm.Session{NewDB: true})
	var cleanupErr error
	for _, name := range names {
		var valid bool
		if err := db.Raw("SELECT COALESCE((SELECT indisvalid FROM pg_index WHERE indexrelid=to_regclass(?)),false)", "public."+name).Scan(&valid).Error; err != nil {
			cleanupErr = err
			break
		}
		if !valid {
			if err := autoIndexCleanupDDL(db, hypertable, "DROP INDEX"+concurrently+" IF EXISTS public."+name); err != nil {
				cleanupErr = err
				break
			}
		}
	}
	task.Status, task.ErrorCode, task.Message = "failed", "INDEX_BUILD_TIMEOUT", "Automatic index construction exceeded 30 minutes"
	if cleanupErr != nil {
		logx.WithContext(ctx).Errorf("UNS auto index %s timeout cleanup: %v", row.ID, cleanupErr)
		task.Message += "; the unfinished index is removed later"
	}
	raw, _ := json.Marshal(task)
	return db.Model(&repo.UnsMeta{}).Where("kind='index_state' AND id=? AND revision=?", row.ID, row.Revision).Updates(map[string]any{"data": string(raw), "updated_at": time.Now().UnixMilli(), "revision": gorm.Expr("revision+1")}).Error
}

// readyLeadingAutoIndex 平台管理的就绪索引（新建的或接管的）首列是该字段且是 JSON 写法，可用于 $lookup 的等值关联。
func readyLeadingAutoIndex(ctx context.Context, collectionID, kind, canonical string) (bool, error) {
	db := repo.GetUnsConn(ctx)
	var rows []repo.UnsMeta
	if err := db.Where("kind='index_state' AND data->>'type'='queryIndexTask' AND data->>'collectionId'=? AND data->>'origin'='auto' AND data->>'status'='ready'", collectionID).Find(&rows).Error; err != nil {
		return false, err
	}
	for _, row := range rows {
		var task queryIndexTask
		if err := json.Unmarshal(row.Data, &task); err != nil {
			return false, err
		}
		index := task.Index
		if index.Kind != kind || index.Type != "btree" || index.Unique || len(index.Fields) == 0 || index.Fields[0].Form == IndexFormScalar {
			continue
		}
		first, _ := ParseFieldPath(index.Fields[0].Field)
		if FormatFieldPath(first) != canonical {
			continue
		}
		var ready bool
		if err := db.Raw("SELECT COALESCE((SELECT indisvalid AND indisready FROM pg_index WHERE indexrelid=to_regclass(?)),false)", "public."+queryIndexNames(row.ID, index)[0]).Scan(&ready).Error; err != nil || ready {
			return ready, err
		}
	}
	return false, nil
}

// Physical indexes are retired only after permanent data deletion, preserving trash reads.
func retireQueryIndexes(tx *gorm.DB, collectionID string) error {
	return tx.Exec(`UPDATE public.uns_meta SET data=jsonb_set(data,'{status}','"removing"'::jsonb)-'errorCode'-'message',revision=revision+1,updated_at=?
WHERE kind='index_state' AND data->>'type'='queryIndexTask' AND data->>'collectionId'=? AND data->>'status' NOT IN ('removing','removed')`, time.Now().UnixMilli(), collectionID).Error
}
