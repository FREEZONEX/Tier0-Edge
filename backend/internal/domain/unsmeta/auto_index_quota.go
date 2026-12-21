package unsmeta

import (
	"encoding/json"
	"sort"
	"time"

	repo "backend/internal/repo"
	"gorm.io/gorm"
)

// 配额按物理索引计：每个租户 uns_record / uns_sample 上 App 负责的（唯一、Sample 索引，off 模式下的全部声明）
// 加上平台的自动索引，合计 500，未 removing / removed 的都算；主键等系统索引不算。没有每集合、每 App 的限制。
// 声明优先：App 负责的满了才报 INDEX_QUOTA_EXCEEDED；合计超出时先淘汰收益最低的自动索引。

// autoIndexReplaceSlack 重建期间新旧索引并存，允许临时超出的数量
const autoIndexReplaceSlack = 5

// physicalTask 是一个占配额的任务
type physicalTask struct {
	ID           string
	CollectionID string
	Revision     int64
	Task         queryIndexTask
	Physical     int64
}

func (p physicalTask) auto() bool { return p.Task.Origin == IndexOriginAuto }

// loadPhysicalTasks 读取未退休的索引任务及其物理索引数
func loadPhysicalTasks(tx *gorm.DB) ([]physicalTask, error) {
	var rows []repo.UnsMeta
	if err := tx.Where("kind='index_state' AND data->>'type'='queryIndexTask' AND data->>'status' NOT IN ('removing','removed')").Find(&rows).Error; err != nil {
		return nil, err
	}
	out := make([]physicalTask, 0, len(rows))
	for _, row := range rows {
		var task queryIndexTask
		if err := json.Unmarshal(row.Data, &task); err != nil {
			return nil, err
		}
		out = append(out, physicalTask{ID: row.ID, CollectionID: task.CollectionID, Revision: row.Revision, Task: task, Physical: int64(len(queryIndexNames(row.ID, task.Index)))})
	}
	return out, nil
}

// checkWorkspaceIndexQuota 在声明调度的事务里检查配额：wanted 是该集合调度后 App 负责的任务。
func checkWorkspaceIndexQuota(tx *gorm.DB, collectionID string, wanted map[string]queryIndexTask) error {
	var requested int64
	for id, task := range wanted {
		requested += int64(len(queryIndexNames(id, task.Index)))
	}
	return enforceWorkspaceIndexQuota(tx, collectionID, requested, true)
}

// CheckWorkspaceIndexQuota 供不经过 Save 的预检（如 schema:replace 的 dryRun）使用：只检查，不淘汰。
func CheckWorkspaceIndexQuota(tx *gorm.DB, collectionID string, indexes []IndexSpec) error {
	var requested int64
	mode := AutoIndexModeOf(tx.Statement.Context)
	for _, spec := range indexes {
		if mode != AutoIndexModeOff && IndexManagedBy(spec) == IndexManagedByPlatform {
			continue
		}
		requested += declaredPhysical(spec)
	}
	return enforceWorkspaceIndexQuota(tx, collectionID, requested, false)
}

// declaredPhysical 一条声明会建几个物理索引：唯一、GIN、只含系统列的各 1 个，其余普通声明是 _j / _v 两个
func declaredPhysical(spec IndexSpec) int64 {
	if spec.Unique || spec.EffectiveKind() == "gin" {
		return 1
	}
	for _, path := range spec.AllPaths() {
		parts, _ := ParseFieldPath(path)
		if len(parts) > 0 && parts[0] != "_id" && parts[0] != "_meta" {
			return 2
		}
	}
	return 1
}

// enforceWorkspaceIndexQuota 只管本次保存相对本集合已有 App 索引的净增量：
//   - 净增量 <= 0（没新增、或者变少）直接放行，保存本身不触发淘汰，也不报错；
//   - App 负责的索引（其他集合 + 本集合保存后）超过 500 才报 INDEX_QUOTA_EXCEEDED；
//   - 保存前合计没超 500、保存后超了，才按收益从低到高淘汰非固定的自动索引，最多淘汰到 500；
//   - 保存前已经超过 500 的租户（例如接管了大量存量索引）不淘汰，只是顾问不再新建。
func enforceWorkspaceIndexQuota(tx *gorm.DB, collectionID string, requested int64, evict bool) error {
	tasks, err := loadPhysicalTasks(tx)
	if err != nil {
		return err
	}
	var others, existing, autoTotal int64
	autos := []physicalTask{}
	for _, task := range tasks {
		switch {
		case task.auto():
			autoTotal += task.Physical
			if !task.Task.Pinned {
				autos = append(autos, task)
			}
		case task.CollectionID == collectionID:
			existing += task.Physical
		default:
			others += task.Physical
		}
	}
	delta := requested - existing
	if delta <= 0 {
		return nil
	}
	if others+requested > WorkspaceIndexLimit {
		return &IndexQuotaError{Limit: WorkspaceIndexLimit, Current: others + existing, Requested: delta}
	}
	before := others + existing + autoTotal
	after := others + requested + autoTotal
	if !evict || after <= WorkspaceIndexLimit || before > WorkspaceIndexLimit {
		return nil
	}
	usage, err := loadIndexUsageIfReady(tx)
	if err != nil {
		return err
	}
	sortByBenefit(autos, usage)
	for _, task := range autos {
		if after <= WorkspaceIndexLimit {
			break
		}
		if err := markAutoTaskRemoving(tx, task.ID, task.Revision); err != nil {
			return err
		}
		_ = insertAdviceIfReady(tx, task.CollectionID, autoTaskFields(task.ID, task.Task), adviceDrop, adviceApplied, task.ID, map[string]any{"reason": "quotaEvicted"}, autoIndexNow().Add(autoIndexCooldown).UnixMilli())
		after -= task.Physical
	}
	return nil
}

// autoTaskBenefit 估算一个自动索引每天省下的毫秒数：最近 7 天扫描次数 / 7 × 建前 p95（没有记录按 1 ms）
func autoTaskBenefit(task queryIndexTask, id string, usage map[string]*indexUsage) float64 {
	p95 := 1.0
	if task.Reason != nil && task.Reason.P95BeforeMs > 0 {
		p95 = task.Reason.P95BeforeMs
	}
	var scans int64
	if u := usage[id]; u != nil {
		scans = u.Scans7d
	}
	return float64(scans) / 7 * p95
}

// sortByBenefit 收益低的在前；固定的排最后。没有使用快照时（收益都是 0）按建前估算（调用次数 × p95）排，
// 接管的存量索引排在新建的后面（它们原本就在用），最后按 ID 定序，不随机。
func sortByBenefit(tasks []physicalTask, usage map[string]*indexUsage) {
	estimate := func(task queryIndexTask) float64 {
		if task.Reason == nil {
			return 0
		}
		return float64(task.Reason.Calls) * task.Reason.P95BeforeMs
	}
	sort.SliceStable(tasks, func(i, j int) bool {
		a, b := tasks[i], tasks[j]
		if a.Task.Pinned != b.Task.Pinned {
			return !a.Task.Pinned
		}
		if x, y := autoTaskBenefit(a.Task, a.ID, usage), autoTaskBenefit(b.Task, b.ID, usage); x != y {
			return x < y
		}
		if (a.Task.TakenOverAt > 0) != (b.Task.TakenOverAt > 0) {
			return a.Task.TakenOverAt == 0
		}
		if x, y := estimate(a.Task), estimate(b.Task); x != y {
			return x < y
		}
		return a.ID < b.ID
	})
}

func loadIndexUsageIfReady(tx *gorm.DB) (map[string]*indexUsage, error) {
	ready, err := autoIndexTablesReady(tx)
	if err != nil || !ready {
		return map[string]*indexUsage{}, err
	}
	return loadIndexUsage(tx, 8*24*time.Hour)
}

func insertAdviceIfReady(tx *gorm.DB, collectionID string, fields []QueryIndexField, kind, status, indexID string, detail map[string]any, expiresAt int64) error {
	ready, err := autoIndexTablesReady(tx)
	if err != nil || !ready {
		return err
	}
	return insertAdvice(tx, collectionID, fields, kind, status, indexID, detail, expiresAt)
}

// autoTaskFields 自动索引任务的规格列（接管的声明任务按 json 写法给出前导规格）
func autoTaskFields(id string, task queryIndexTask) []QueryIndexField {
	specs := indexSpecFields(id, task.Index)
	if len(specs) == 0 {
		return task.Index.Fields
	}
	return specs[0]
}

// markAutoTaskRemoving 把平台任务标成 removing（按 revision 比较更新），由索引 worker 删物理索引
func markAutoTaskRemoving(tx *gorm.DB, id string, revision int64) error {
	return tx.Exec(`UPDATE public.uns_meta SET data=jsonb_set(data,'{status}','"removing"'::jsonb)-'errorCode'-'message',revision=revision+1,updated_at=?
WHERE kind='index_state' AND id=? AND revision=? AND data->>'status' NOT IN ('removing','removed')`, autoIndexNow().UnixMilli(), id, revision).Error
}

// countPhysicalIndexes 合计未退休的物理索引数（App 负责的与自动的）
func countPhysicalIndexes(tx *gorm.DB) (app, auto int64, err error) {
	tasks, err := loadPhysicalTasks(tx)
	if err != nil {
		return 0, 0, err
	}
	for _, task := range tasks {
		if task.auto() {
			auto += task.Physical
		} else {
			app += task.Physical
		}
	}
	return app, auto, nil
}

// WorkspaceIndexLimit counts physical declared and platform indexes in this installation.
const WorkspaceIndexLimit = 500

type IndexQuotaError struct {
	Limit              int
	Current, Requested int64
}

func (e *IndexQuotaError) Error() string { return "INDEX_QUOTA_EXCEEDED" }
