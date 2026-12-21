package unsmeta

import (
	"context"
	"encoding/json"
	"errors"
	"sort"
	"time"

	repo "backend/internal/repo"
	"github.com/zeromicro/go-zero/core/logx"
	"gorm.io/gorm"
)

// 自动索引顾问：每个租户库每 15 分钟一轮（有 $lookup 等待或 QUERY_TIMEOUT 的快速请求时提前）。
// 三类动作——新建、删除、重建成更优的——都只写 index_state 任务；真正的 DDL 仍由 ReconcileQueryIndex 在
// queryIndex 租约下一次做一个，所以一个租户同一时刻只有一个 DDL。

const (
	advisorInterval          = 15 * time.Minute
	advisorCreatesPerRound   = 3
	createMinCallsPerHour    = 20
	createMinP95Ms           = 200
	createMinRows            = 10000
	maxWriteReadRatio        = 50
	reviewAfterReady         = 24 * time.Hour
	reviewImprovementRatio   = 0.9
	unusedDropAfter          = 14 * 24 * time.Hour
	unusedDropDays           = 14
	smallCollectionRows      = 5000
	smallCollectionHideRatio = 10
	nightlyDropLimit         = 100
	autoIndexCooldown        = 7 * 24 * time.Hour
	skippedCooldown          = 24 * time.Hour
	adviseRepeatAfter        = 24 * time.Hour
	constructionEndHour      = 6
	longTransactionAge       = 5 * time.Minute
	maxAutoIndexBytes        = 2 << 30
	countProbeLimit          = 20001
	slowShapeMinP95Ms        = 200
)

// advisor 是一轮顾问的工作状态
type advisor struct {
	ctx         context.Context
	db          *gorm.DB
	mode        string
	now         time.Time
	hypopg      bool
	tasks       map[string]*advisorTask
	byColl      map[string][]*advisorTask
	docs        map[string]*Document
	day         map[string]*shapeStats
	hour        map[string]*shapeStats
	blocks      map[string]map[string]specBlock
	usage       map[string]*indexUsage
	rows        map[string]int64
	conclusions map[string]map[string]any
	changed     bool
	// replacing 是正被某个未退休任务替换的旧任务（由替换流程处理，不走覆盖删除）
	replacing map[string]bool
}

// inTakeoverGrace 接管满 14 天之前，接管的存量任务不参与替换、「被覆盖」和「小集合」两条删除规则
func (a *advisor) inTakeoverGrace(task *advisorTask) bool {
	return task.Task.TakenOverAt > 0 && a.now.Sub(time.UnixMilli(task.Task.TakenOverAt)) < unusedDropAfter
}

// advisorTask 是一个已加载的索引任务
type advisorTask struct {
	ID        string
	Revision  int64
	CreatedAt int64
	Task      queryIndexTask
	Names     []string
	Specs     [][]QueryIndexField
}

func (t *advisorTask) auto() bool { return t.Task.Origin == IndexOriginAuto }
func (t *advisorTask) live() bool {
	return t.Task.Status != "removing" && t.Task.Status != "removed"
}

// IndexAdvisorDue 调度器的轻量检查：开关不是 off、表已就绪，且距上一轮满 15 分钟或有待处理的快速请求。
func IndexAdvisorDue(ctx context.Context) (bool, error) {
	if AutoIndexModeOf(ctx) == AutoIndexModeOff {
		return false, nil
	}
	db := repo.GetUnsConn(ctx).WithContext(ctx).Session(&gorm.Session{NewDB: true})
	ready, err := autoIndexTablesReady(db)
	if err != nil || !ready {
		return false, err
	}
	state, _, err := loadAdvisorState(db, "advisor")
	if err != nil {
		return false, err
	}
	if autoIndexNow().UnixMilli()-state.LastRunAt >= advisorInterval.Milliseconds() {
		return true, nil
	}
	var requested bool
	err = db.Raw("SELECT EXISTS(SELECT 1 FROM public.uns_index_advice WHERE kind='create' AND status='proposed' AND detail->>'request'='1')").Scan(&requested).Error
	return requested, err
}

// RunIndexAdvisor 执行一轮顾问。返回 true 表示写了新的任务或改了任务状态（调用方随后唤醒索引 worker）。
// The same session lock serializes advisor changes with DDL in Enterprise.
func RunIndexAdvisor(ctx context.Context) (changed bool, err error) {
	bounded, cancel := context.WithTimeout(ctx, 2*time.Minute)
	defer cancel()
	err = repo.GetUnsConn(bounded).Connection(func(db *gorm.DB) error {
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
		var runErr error
		changed, runErr = runIndexAdvisor(bounded)
		return runErr
	})
	return changed, err
}
func runIndexAdvisor(ctx context.Context) (bool, error) {
	mode := AutoIndexModeOf(ctx)
	if mode == AutoIndexModeOff {
		return false, nil
	}
	db := repo.GetUnsConn(ctx).WithContext(ctx).Session(&gorm.Session{NewDB: true})
	ready, err := autoIndexTablesReady(db)
	if err != nil || !ready {
		return false, err
	}
	a := &advisor{ctx: ctx, db: db, mode: mode, now: autoIndexNow(), conclusions: map[string]map[string]any{}}
	taken, err := takeOverDeclaredIndexes(db)
	if err != nil {
		return false, err
	}
	a.changed = taken > 0
	if err := a.daily(); err != nil {
		return false, err
	}
	if err := a.load(); err != nil {
		return false, err
	}
	steps := []func() error{a.handleFailures, a.reviewBuilt, a.considerCreates}
	if mode == AutoIndexModeAuto {
		steps = append(steps, a.considerDrops)
	}
	for _, step := range steps {
		if err := step(); err != nil {
			if ctx.Err() != nil {
				return a.changed, err
			}
			logx.WithContext(ctx).Errorf("UNS index advisor: %v", err)
		}
	}
	conclusions := map[string]any{}
	for key, value := range a.conclusions {
		if len(conclusions) >= 2000 {
			break
		}
		conclusions[key] = value
	}
	if err := saveAdvisorState(db, "advisor", advisorState{LastRunAt: a.now.UnixMilli(), Detail: map[string]any{"conclusions": conclusions}}); err != nil {
		return a.changed, err
	}
	return a.changed, nil
}

// daily 每天一次：使用快照与过期清理
func (a *advisor) daily() error {
	state, _, err := loadAdvisorState(a.db, "usage")
	if err != nil {
		return err
	}
	if utcDay(time.UnixMilli(state.LastRunAt)) >= utcDay(a.now) && state.LastRunAt > 0 {
		return nil
	}
	written, err := snapshotIndexUsage(a.db)
	if err != nil {
		return err
	}
	if err := purgeAutoIndexHistory(a.db); err != nil {
		return err
	}
	return saveAdvisorState(a.db, "usage", advisorState{LastRunAt: a.now.UnixMilli(), Detail: map[string]any{"indexes": written}})
}

func (a *advisor) load() error {
	var err error
	if a.hypopg, err = hypopgAvailable(a.db); err != nil {
		return err
	}
	var rows []repo.UnsMeta
	if err := a.db.Where("kind='index_state' AND data->>'type'='queryIndexTask'").Find(&rows).Error; err != nil {
		return err
	}
	a.tasks, a.byColl = map[string]*advisorTask{}, map[string][]*advisorTask{}
	for _, row := range rows {
		var task queryIndexTask
		if err := json.Unmarshal(row.Data, &task); err != nil {
			return err
		}
		item := &advisorTask{ID: row.ID, Revision: row.Revision, CreatedAt: row.CreatedAt, Task: task, Names: queryIndexNames(row.ID, task.Index), Specs: indexSpecFields(row.ID, task.Index)}
		a.tasks[row.ID] = item
		a.byColl[task.CollectionID] = append(a.byColl[task.CollectionID], item)
	}
	a.replacing = map[string]bool{}
	for _, item := range a.tasks {
		if item.live() {
			for _, id := range item.Task.Replaces {
				a.replacing[id] = true
			}
		}
	}
	if a.day, err = loadShapeStats(a.db, nil, a.now.Add(-24*time.Hour).UnixMilli()); err != nil {
		return err
	}
	a.hour = map[string]*shapeStats{}
	cutoff := HourBucket(a.now.Add(-time.Hour))
	if hour, err := loadShapeStats(a.db, nil, cutoff); err == nil {
		a.hour = hour
	} else {
		return err
	}
	if a.blocks, err = loadSpecBlocks(a.db, nil); err != nil {
		return err
	}
	if a.usage, err = loadIndexUsage(a.db, (unusedDropDays+2)*24*time.Hour); err != nil {
		return err
	}
	a.docs, a.rows = map[string]*Document{}, map[string]int64{}
	return nil
}

// doc 读取活动集合的定义；已归档、已删除的集合返回 nil
func (a *advisor) doc(id string) *Document {
	if doc, ok := a.docs[id]; ok {
		return doc
	}
	var row repo.UnsMeta
	a.docs[id] = nil
	if err := a.db.Where("kind='collection' AND id=? AND deleted_at=0", id).Take(&row).Error; err != nil {
		return nil
	}
	var doc Document
	if decodeNumbers(row.Data, &doc) != nil || doc.RecordSchema == nil {
		return nil
	}
	a.docs[id] = &doc
	return &doc
}

// collectionRows 是集合活动记录数，最多数到 20001
func (a *advisor) collectionRows(id string) int64 {
	if n, ok := a.rows[id]; ok {
		return n
	}
	var n int64
	_ = a.db.Raw("SELECT count(*) FROM (SELECT 1 FROM public.uns_record WHERE collection_id=? AND deleted_at IS NULL LIMIT ?) t", id, countProbeLimit).Scan(&n).Error
	a.rows[id] = n
	return n
}

// estimatedIndexBytes 用规划器的行数估算估一个自动索引的体积
func (a *advisor) estimatedIndexBytes(id string, columns int) int64 {
	var raw []byte
	if err := a.db.Raw("EXPLAIN (FORMAT JSON) SELECT 1 FROM public.uns_record WHERE collection_id=" + indexLiteral(id) + " AND deleted_at IS NULL").Row().Scan(&raw); err != nil {
		return 0
	}
	var plans []struct {
		Plan struct {
			Rows float64 `json:"Plan Rows"`
		} `json:"Plan"`
	}
	if json.Unmarshal(raw, &plans) != nil || len(plans) == 0 {
		return 0
	}
	return int64(plans[0].Plan.Rows) * int64(24+16*columns)
}

// inConstructionWindow 租户当地 0–6 点
func (a *advisor) inConstructionWindow() bool {
	return a.now.In(autoIndexLocation(a.ctx)).Hour() < constructionEndHour
}

// longTransaction 有超过 5 分钟的事务时推迟所有施工
func (a *advisor) longTransaction() bool {
	var found bool
	_ = a.db.Raw("SELECT EXISTS(SELECT 1 FROM pg_stat_activity WHERE datname=current_database() AND pid<>pg_backend_pid() AND state<>'idle' AND xact_start<now()-make_interval(secs=>?))", longTransactionAge.Seconds()).Scan(&found).Error
	return found
}

func (a *advisor) conclude(collectionID, shapeHash, code, indexID string) {
	if shapeHash == "" {
		return
	}
	value := map[string]any{"code": code}
	if indexID != "" {
		value["indexId"] = indexID
	}
	a.conclusions[collectionID+"/"+shapeHash] = value
}

// coveredBy 返回已能服务候选的任务（未退休的声明或自动任务）
func (a *advisor) coveredBy(collectionID string, fields []QueryIndexField) *advisorTask {
	for _, task := range a.byColl[collectionID] {
		if !task.live() || task.Task.Index.Kind != "records" {
			continue
		}
		for _, spec := range task.Specs {
			if coversCandidate(spec, fields) {
				return task
			}
		}
	}
	return nil
}

// shapesFor 返回集合最近 24 小时的全部可索引形状
func (a *advisor) shapesFor(collectionID string) []QueryShape {
	out := []QueryShape{}
	if stats := a.day[collectionID]; stats != nil {
		hashes := make([]string, 0, len(stats.Shapes))
		for hash := range stats.Shapes {
			hashes = append(hashes, hash)
		}
		sort.Strings(hashes)
		for _, hash := range hashes {
			if shape := stats.Shapes[hash].Shape; shape.Op != "" && shape.Indexable() {
				out = append(out, shape)
			}
		}
	}
	return out
}

// setTask 按 revision 比较更新任务内容
func (a *advisor) setTask(task *advisorTask) error {
	raw, _ := json.Marshal(task.Task)
	res := a.db.Model(&repo.UnsMeta{}).Where("kind='index_state' AND id=? AND revision=?", task.ID, task.Revision).
		Updates(map[string]any{"data": string(raw), "updated_at": a.now.UnixMilli(), "revision": gorm.Expr("revision+1")})
	if res.Error != nil {
		return res.Error
	}
	if res.RowsAffected == 0 {
		return errors.New("index task changed concurrently")
	}
	task.Revision++
	a.changed = true
	return nil
}

func (a *advisor) remove(task *advisorTask, reason string, cooldown bool) error {
	if err := markAutoTaskRemoving(a.db, task.ID, task.Revision); err != nil {
		return err
	}
	task.Revision++
	task.Task.Status = "removing"
	a.changed = true
	expires := int64(0)
	if cooldown {
		expires = a.now.Add(autoIndexCooldown).UnixMilli()
	}
	return insertAdvice(a.db, task.Task.CollectionID, autoTaskFields(task.ID, task.Task), adviceDrop, adviceApplied, task.ID, map[string]any{"reason": reason}, expires)
}

// handleFailures 失败或超时的自动索引：清掉（INVALID 已由 worker 删除），同一规格冷却 7 天，不立即重试。
func (a *advisor) handleFailures() error {
	for _, task := range a.tasks {
		if !task.auto() || task.Task.Status != "failed" {
			continue
		}
		fields := autoTaskFields(task.ID, task.Task)
		if err := markAutoTaskRemoving(a.db, task.ID, task.Revision); err != nil {
			return err
		}
		task.Revision++
		task.Task.Status = "removing"
		a.changed = true
		if err := insertAdvice(a.db, task.Task.CollectionID, fields, adviceCreate, adviceFailed, task.ID, map[string]any{"errorCode": task.Task.ErrorCode}, a.now.Add(autoIndexCooldown).UnixMilli()); err != nil {
			return err
		}
	}
	return nil
}

// reviewBuilt 新建的自动索引就绪满 24 小时后复核：对比同一形状的真实 p95，没改善到 90% 以下就删新的（冷却 7 天）。
// 带 replaces 的（重建）旧索引一直保留到这次复核：新的没改善就删新的、留旧的；改善了再用真实统计隐藏旧索引 EXPLAIN，
// 通过才删旧的，不通过删新的、留旧的。没有使用记录（24 小时内没再出现这个形状）不判没改善。
func (a *advisor) reviewBuilt() error {
	for _, task := range a.tasks {
		if !task.auto() || task.Task.Status != "ready" || task.Task.Reason == nil && len(task.Task.Replaces) == 0 || task.Task.ReadyAt == 0 || task.Task.P95AfterMs != nil || a.now.Sub(time.UnixMilli(task.Task.ReadyAt)) < reviewAfterReady {
			continue
		}
		after, improved := 0.0, true
		if task.Task.Reason != nil {
			if stats := a.day[task.Task.CollectionID]; stats != nil {
				if shape := stats.Shapes[task.Task.Reason.ShapeHash]; shape != nil && shape.Calls > 0 {
					after = shape.P95()
				}
			}
			improved = after == 0 || after < task.Task.Reason.P95BeforeMs*reviewImprovementRatio
		}
		task.Task.P95AfterMs = &after
		if err := a.setTask(task); err != nil {
			return err
		}
		old := a.replacedBy(task)
		if !improved && !task.Task.Pinned {
			if err := a.remove(task, "notImproved", true); err != nil {
				return err
			}
			if len(old) > 0 {
				if err := insertAdvice(a.db, task.Task.CollectionID, autoTaskFields(task.ID, task.Task), adviceReplace, adviceReverted, task.ID, map[string]any{"replaces": task.Task.Replaces, "reason": "notImproved"}, 0); err != nil {
					return err
				}
			}
			continue
		}
		if len(old) > 0 {
			if err := a.finishReplacement(task, old); err != nil {
				return err
			}
		}
	}
	return nil
}

// replacedBy 返回 task 要替换、还没退休的旧任务
func (a *advisor) replacedBy(task *advisorTask) []*advisorTask {
	old := []*advisorTask{}
	for _, id := range task.Task.Replaces {
		if previous := a.tasks[id]; previous != nil && previous.live() {
			old = append(old, previous)
		}
	}
	return old
}

// finishReplacement 新索引通过 24 小时复核后：隐藏旧索引，用到旧索引的形状都改用新的且代价不涨才删旧的；
// 没有 hypopg 或验证不过就删新的、留旧的。固定的旧索引不删。
func (a *advisor) finishReplacement(task *advisorTask, old []*advisorTask) error {
	accepted := false
	if a.hypopg {
		hidden := []string{}
		for _, previous := range old {
			hidden = append(hidden, previous.Names...)
		}
		verdict, err := hypoValidateHide(a.db, task.Task.CollectionID, hidden, task.Names, a.shapesFor(task.Task.CollectionID), 1.05)
		if err != nil {
			return err
		}
		accepted = verdict.Accepted
	}
	if !accepted {
		if err := a.remove(task, "replacementRejected", true); err != nil {
			return err
		}
		return insertAdvice(a.db, task.Task.CollectionID, autoTaskFields(task.ID, task.Task), adviceReplace, adviceReverted, task.ID, map[string]any{"replaces": task.Task.Replaces}, 0)
	}
	for _, previous := range old {
		if previous.Task.Pinned {
			continue
		}
		if err := a.remove(previous, "replaced", false); err != nil {
			return err
		}
	}
	return nil
}

// candidate 是一个新建候选
type candidate struct {
	CollectionID string
	Fields       []QueryIndexField
	Shape        QueryShape
	ShapeHash    string
	Benefit      float64
	Fast         bool
	Reason       AutoIndexReason
	Requests     []string
	// skip 是没建时更具体的原因（写进请求的 detail.skipReason）；空时用返回给慢查询报告的结论代替
	skip string
}

// 请求被跳过的原因里，只有这些是「规格本身不行」：24 小时内同规格的 $lookup 不再登记、直接执行。
// 其余（disabled、cooldown、adviseOnly、quotaFull、longTransaction、retiring、collectionMissing、notConsidered 等）
// 是暂时性的，不挡之后重新登记。
var specRejectedSkipReasons = []string{"specRejected", "collectionTooSmall", "tooLarge", "invalidSpec"}

// 暂时性原因里，这些已经由别的检查挡住或放开（disabled、cooldown 由规格封锁，adviseOnly 由模式检查），
// 启用规格时作废的（voided）要能立刻重新登记：它们不进 lookupTransientSkipBackoff 的退避
var unbackedSkipReasons = []string{"voided", "disabled", "cooldown", "adviseOnly"}

// considerCreates 收集候选、按收益排序，每轮最多处理 3 个
func (a *advisor) considerCreates() error {
	candidates := map[string]*candidate{}
	add := func(c *candidate) {
		key := c.CollectionID + "/" + AutoIndexSpecKey(c.Fields)
		if existing := candidates[key]; existing != nil {
			existing.Benefit += c.Benefit
			existing.Fast = existing.Fast || c.Fast
			existing.Requests = append(existing.Requests, c.Requests...)
			return
		}
		candidates[key] = c
	}
	requests, err := a.loadRequests()
	if err != nil {
		return err
	}
	requestedShapes := map[string][]string{}
	for _, request := range requests {
		if hash, _ := request.detail["shapeHash"].(string); hash != "" {
			requestedShapes[request.CollectionID+"/"+hash] = append(requestedShapes[request.CollectionID+"/"+hash], request.ID)
			continue
		}
		var spec adviceSpec
		if json.Unmarshal([]byte(request.Spec), &spec) != nil || len(spec.Fields) == 0 {
			_ = a.finishRequest(request.ID, adviceSkipped, "invalidSpec")
			continue
		}
		add(&candidate{CollectionID: request.CollectionID, Fields: spec.Fields, Fast: true, Benefit: 1e12, Requests: []string{request.ID}})
	}
	for collectionID, stats := range a.day {
		var reads int64
		for _, shape := range stats.Shapes {
			reads += shape.Calls
		}
		for hash, day := range stats.Shapes {
			shape := day.Shape
			if shape.Op == "" {
				continue
			}
			var hour *shapeWindowStat
			if h := a.hour[collectionID]; h != nil {
				hour = h.Shapes[hash]
			}
			requested := requestedShapes[collectionID+"/"+hash]
			fast := len(requested) > 0 || hour != nil && hour.Timeouts > 0
			fields := ShapeCandidate(shape)
			if !shape.Indexable() || len(fields) == 0 {
				if day.P95() >= slowShapeMinP95Ms || day.Timeouts > 0 {
					a.conclude(collectionID, hash, "notIndexable", "")
				}
				continue // 它的请求在本轮末尾按跳过结束
			}
			hinted := a.hinted(collectionID, fields)
			slowHour := hour != nil && hour.Calls >= createMinCallsPerHour && hour.P95() >= createMinP95Ms
			if !slowHour && !fast && !(hinted && day.P95() >= createMinP95Ms) {
				if day.P95() >= slowShapeMinP95Ms {
					a.conclude(collectionID, hash, "observing", "")
				}
				continue
			}
			if covering := a.coveredBy(collectionID, fields); covering != nil {
				code := "indexed"
				if covering.Task.Status == "pending" || covering.Task.Status == "building" {
					code = "building"
				}
				a.conclude(collectionID, hash, code, covering.ID)
				for _, id := range requested {
					_ = a.finishRequest(id, adviceApplied, "")
				}
				continue
			}
			p95 := day.P95()
			if hour != nil {
				p95 = max(p95, hour.P95())
			}
			c := &candidate{CollectionID: collectionID, Fields: fields, Shape: shape, ShapeHash: hash, Benefit: float64(day.Calls) * p95, Fast: fast, Requests: requested,
				Reason: AutoIndexReason{ShapeHash: hash, Calls: day.Calls, P95BeforeMs: p95, Timeouts: day.Timeouts}}
			if reads > 0 && stats.Writes/max(reads, 1) > maxWriteReadRatio {
				a.conclude(collectionID, hash, "writeHeavy", "")
				continue
			}
			add(c)
		}
	}
	list := make([]*candidate, 0, len(candidates))
	for _, c := range candidates {
		list = append(list, c)
	}
	sort.Slice(list, func(i, j int) bool {
		if list[i].Fast != list[j].Fast {
			return list[i].Fast
		}
		if list[i].Benefit != list[j].Benefit {
			return list[i].Benefit > list[j].Benefit
		}
		return list[i].CollectionID+AutoIndexSpecKey(list[i].Fields) < list[j].CollectionID+AutoIndexSpecKey(list[j].Fields)
	})
	longTx := -1
	processed := 0
	// 超出本轮名额的候选，请求留到下一轮；其余请求本轮都要结束，否则 IndexAdvisorDue 每分钟都会再跑一轮
	deferred := map[string]bool{}
	for _, c := range list {
		if processed >= advisorCreatesPerRound {
			a.conclude(c.CollectionID, c.ShapeHash, "observing", "")
			for _, id := range c.Requests {
				deferred[id] = true
			}
			continue
		}
		code, indexID, err := a.create(c, &longTx)
		if err != nil {
			if a.ctx.Err() != nil {
				return err
			}
			// 一个候选出错（规格建不出 DDL、验证查询失败等）不挡整轮：记一条失败，冷却 24 小时，继续下一个
			logx.WithContext(a.ctx).Errorf("UNS index advisor candidate %s %s: %v", c.CollectionID, AutoIndexSpecKey(c.Fields), err)
			a.blockSpec(c.CollectionID, AutoIndexSpecKey(c.Fields), "cooldown")
			if recordErr := insertAdvice(a.db, c.CollectionID, c.Fields, adviceCreate, adviceFailed, "", map[string]any{"reason": "advisorError", "shapeHash": c.ShapeHash}, a.now.Add(skippedCooldown).UnixMilli()); recordErr != nil {
				return recordErr
			}
			a.conclude(c.CollectionID, c.ShapeHash, "observing", "")
			continue
		}
		if code != "observing" {
			processed++
		}
		a.conclude(c.CollectionID, c.ShapeHash, code, indexID)
		status, reason := adviceApplied, ""
		if code != "building" {
			status, reason = adviceSkipped, c.skip
			if reason == "" {
				reason = code
			}
		}
		for _, id := range c.Requests {
			_ = a.finishRequest(id, status, reason)
		}
	}
	for _, request := range requests {
		if !deferred[request.ID] {
			_ = a.finishRequest(request.ID, adviceSkipped, "notConsidered")
		}
	}
	return nil
}

// hinted 老 App 的非唯一声明（平台管理的提示）覆盖了候选的字段
func (a *advisor) hinted(collectionID string, fields []QueryIndexField) bool {
	doc := a.doc(collectionID)
	if doc == nil {
		return false
	}
	for _, spec := range doc.Indexes {
		if IndexManagedBy(spec) != IndexManagedByPlatform {
			continue
		}
		paths := spec.AllPaths()
		if len(paths) == 0 {
			continue
		}
		parts, _ := ParseFieldPath(paths[0])
		if FormatFieldPath(parts) == fields[0].Field {
			return true
		}
	}
	return false
}

// create 处理一个候选，返回给慢查询报告的结论
func (a *advisor) create(c *candidate, longTx *int) (string, string, error) {
	doc := a.doc(c.CollectionID)
	if doc == nil {
		c.skip = "collectionMissing"
		return "observing", "", nil
	}
	key := AutoIndexSpecKey(c.Fields)
	if block, ok := a.blocks[c.CollectionID][key]; ok {
		switch block.Reason {
		case "disabled":
			return "disabled", "", nil
		case "cooldown":
			return "cooldown", "", nil
		}
		// 24 小时内 hypopg 验证没过
		c.skip = "specRejected"
		return "observing", "", nil
	}
	if a.collectionRows(c.CollectionID) < createMinRows {
		return "collectionTooSmall", "", nil
	}
	if a.mode == AutoIndexModeAdvise {
		return "adviseOnly", "", a.propose(c, "adviseOnly")
	}
	if a.estimatedIndexBytes(c.CollectionID, len(c.Fields)) > maxAutoIndexBytes {
		c.skip = "tooLarge"
		return "deferred", "", a.propose(c, "tooLarge")
	}
	if !c.Fast && !a.inConstructionWindow() {
		c.skip = "outsideWindow"
		return "observing", "", nil
	}
	if *longTx < 0 {
		*longTx = 0
		if a.longTransaction() {
			*longTx = 1
		}
	}
	if *longTx == 1 {
		c.skip = "longTransaction"
		return "observing", "", nil
	}
	shape := c.Shape
	if shape.Op == "" {
		shape = QueryShape{Op: ShapeOpLookup, Eq: []string{c.Fields[0].Field}, Types: map[string]string{}}
		if field, ok := SchemaField(doc.RecordSchema, mustParse(c.Fields[0].Field)); ok {
			shape.Types[c.Fields[0].Field] = field.Type
		}
	}
	replaces, err := a.replacementTargets(c, doc)
	if err != nil {
		return "", "", err
	}
	if a.hypopg {
		// 能替换旧自动索引的候选（换写法、合并前缀、重排）不新增索引数，只要求主形状用上新索引且代价更低；
		// 纯新建按 hypoCostRatio 要求降幅
		ratio := hypoCostRatio(shape)
		if len(replaces) > 0 {
			ratio = 1
		}
		verdict, err := hypoValidateCreate(a.db, c.CollectionID, c.Fields, doc.RecordSchema, shape, ratio)
		if err != nil {
			return "", "", err
		}
		if !verdict.Accepted {
			c.skip = "specRejected"
			a.blockSpec(c.CollectionID, key, "skipped")
			return "observing", "", insertAdvice(a.db, c.CollectionID, c.Fields, adviceCreate, adviceSkipped, "", map[string]any{"reason": verdict.Reason, "costBefore": verdict.CostBefore, "costAfter": verdict.CostAfter, "shapeHash": c.ShapeHash}, a.now.Add(skippedCooldown).UnixMilli())
		}
	}
	app, auto, err := countPhysicalIndexes(a.db)
	if err != nil {
		return "", "", err
	}
	limit := int64(WorkspaceIndexLimit)
	if len(replaces) > 0 {
		limit += autoIndexReplaceSlack
	}
	if app+auto+1 > limit {
		// 已经超出的存量租户照常运行，只是不再新建；正好满时收益更高才替换最差的自动索引
		if app+auto > limit || !a.evictFor(c) {
			return "quotaFull", "", a.propose(c, "quotaFull")
		}
	}
	id, err := a.insertTask(c, doc, replaces)
	if err != nil || id == "" {
		// 同规格的旧任务还在删除中，下一次请求再建
		c.skip = "retiring"
		return "observing", "", err
	}
	kind := adviceCreate
	if len(replaces) > 0 {
		kind = adviceReplace
	}
	return "building", id, insertAdvice(a.db, c.CollectionID, c.Fields, kind, adviceApplied, id, map[string]any{"shapeHash": c.ShapeHash, "replaces": replaces, "fast": c.Fast}, 0)
}

func mustParse(path string) []string {
	parts, _ := ParseFieldPath(path)
	return parts
}

func (a *advisor) blockSpec(collectionID, key, reason string) {
	if a.blocks[collectionID] == nil {
		a.blocks[collectionID] = map[string]specBlock{}
	}
	a.blocks[collectionID][key] = specBlock{Reason: reason}
}

// propose 写一条只建议不执行的记录；同一规格 24 小时内只写一次
func (a *advisor) propose(c *candidate, reason string) error {
	var exists bool
	if err := a.db.Raw("SELECT EXISTS(SELECT 1 FROM public.uns_index_advice WHERE collection_id=? AND spec_key=? AND kind='create' AND status='proposed' AND COALESCE(detail->>'request','')='' AND created_at>?)",
		c.CollectionID, AutoIndexSpecKey(c.Fields), a.now.Add(-adviseRepeatAfter).UnixMilli()).Scan(&exists).Error; err != nil || exists {
		return err
	}
	return insertAdvice(a.db, c.CollectionID, c.Fields, adviceCreate, adviceProposed, "", map[string]any{"reason": reason, "shapeHash": c.ShapeHash, "calls": c.Reason.Calls, "p95BeforeMs": c.Reason.P95BeforeMs}, 0)
}

// replacementTargets 找出新候选能替换的旧自动索引：换写法（同字段）、合并前缀（旧的字段是新的前缀）、调字段顺序（同一组字段）。
// 有 hypopg 时先验证：用到旧索引的每个形状都改用新的且代价不涨，不过就只新建、不替换。
// 没有 hypopg 时只新建、不替换；GIN、固定的、接管不满 14 天的不被替换。
func (a *advisor) replacementTargets(c *candidate, doc *Document) ([]string, error) {
	if !a.hypopg {
		return nil, nil
	}
	old := []*advisorTask{}
	names := []string{}
	for _, task := range a.byColl[c.CollectionID] {
		if !task.auto() || task.Task.Status != "ready" || task.Task.Pinned || task.Task.Index.Type != "btree" || len(task.Task.Index.Fields) == 0 || a.inTakeoverGrace(task) || a.replacing[task.ID] {
			continue
		}
		fields := autoTaskFields(task.ID, task.Task)
		if fieldNamesPrefix(fields, c.Fields) || sameFieldNames(fields, c.Fields) {
			old = append(old, task)
			names = append(names, task.Names...)
		}
	}
	if len(old) == 0 {
		return nil, nil
	}
	if a.hypopg {
		verdict, err := hypoValidateReplace(a.db, c.CollectionID, c.Fields, doc.RecordSchema, names, a.shapesFor(c.CollectionID))
		if err != nil {
			return nil, err
		}
		if !verdict.Accepted {
			return nil, nil
		}
	}
	ids := make([]string, len(old))
	for i, task := range old {
		ids[i] = task.ID
	}
	sort.Strings(ids)
	return ids, nil
}

// evictFor 配额满时，新候选收益高于收益最低的自动索引才替换它
func (a *advisor) evictFor(c *candidate) bool {
	tasks, err := loadPhysicalTasks(a.db)
	if err != nil {
		return false
	}
	autos := []physicalTask{}
	for _, task := range tasks {
		if task.auto() && !task.Task.Pinned && task.Task.Status == "ready" {
			autos = append(autos, task)
		}
	}
	if len(autos) == 0 {
		return false
	}
	sortByBenefit(autos, a.usage)
	worst := autos[0]
	if autoTaskBenefit(worst.Task, worst.ID, a.usage) >= c.Benefit {
		return false
	}
	if task := a.tasks[worst.ID]; task != nil {
		return a.remove(task, "quotaReplaced", true) == nil
	}
	return false
}

// insertTask 写入自动索引任务；任务 ID 只由集合、列、写法、列类型决定
func (a *advisor) insertTask(c *candidate, doc *Document, replaces []string) (string, error) {
	paths := make([]string, len(c.Fields))
	for i, field := range c.Fields {
		paths[i] = field.Field
	}
	index := QueryIndex{Kind: "records", Type: "btree", Name: AutoIndexSpecKey(c.Fields), Fields: c.Fields, Spec: IndexSpec{Paths: paths}}
	id := autoQueryIndexID(c.CollectionID, index, doc.RecordSchema)
	task := queryIndexTask{Type: "queryIndexTask", CollectionID: c.CollectionID, Index: index, Schema: doc.RecordSchema, Status: "pending", Origin: IndexOriginAuto, Replaces: replaces}
	if c.ShapeHash != "" {
		reason := c.Reason
		task.Reason = &reason
	}
	raw, _ := json.Marshal(task)
	now := a.now.UnixMilli()
	res := a.db.Exec(`INSERT INTO public.uns_meta (kind,id,data,revision,created_at,updated_at,deleted_at) VALUES ('index_state',?,?::jsonb,1,?,?,0)
ON CONFLICT (kind,id) DO UPDATE SET data=excluded.data,revision=uns_meta.revision+1,updated_at=excluded.updated_at WHERE uns_meta.data->>'status' IN ('removed','failed')`, id, string(raw), now, now)
	if res.Error != nil {
		return "", res.Error
	}
	if res.RowsAffected == 0 {
		// 同一规格的旧任务还在删除中，下一轮再建
		return "", nil
	}
	a.changed = true
	item := &advisorTask{ID: id, Revision: 1, CreatedAt: now, Task: task, Names: queryIndexNames(id, index), Specs: indexSpecFields(id, index)}
	a.tasks[id] = item
	a.byColl[c.CollectionID] = append(a.byColl[c.CollectionID], item)
	return id, nil
}

// considerDrops 删除规则（只在 auto 模式、施工窗口内、没有长事务时；每晚最多 100 个）：
// 连续 14 天未使用；集合 < 5000 条且隐藏后代价涨不到 10 倍；被另一个索引完全覆盖。
func (a *advisor) considerDrops() error {
	if !a.inConstructionWindow() || a.longTransaction() {
		return nil
	}
	night := a.now.In(autoIndexLocation(a.ctx)).Format("2006-01-02")
	state, _, err := loadAdvisorState(a.db, "drops")
	if err != nil {
		return err
	}
	count := 0
	if day, _ := state.Detail["day"].(string); day == night {
		if n, ok := state.Detail["count"].(float64); ok {
			count = int(n)
		}
	}
	ids := make([]string, 0, len(a.tasks))
	for id := range a.tasks {
		ids = append(ids, id)
	}
	sort.Strings(ids)
	for _, id := range ids {
		if count >= nightlyDropLimit {
			break
		}
		task := a.tasks[id]
		if !task.auto() || task.Task.Status != "ready" || task.Task.Pinned {
			continue
		}
		reason, err := a.dropReason(task)
		if err != nil {
			return err
		}
		if reason == "" {
			continue
		}
		if err := a.remove(task, reason, true); err != nil {
			return err
		}
		count++
	}
	return saveAdvisorState(a.db, "drops", advisorState{LastRunAt: a.now.UnixMilli(), Detail: map[string]any{"day": night, "count": count}})
}

func (a *advisor) dropReason(task *advisorTask) (string, error) {
	base := max(task.CreatedAt, task.Task.ReadyAt, task.Task.TakenOverAt)
	usage := a.usage[task.ID]
	if a.now.Sub(time.UnixMilli(base)) >= unusedDropAfter && usage != nil && !usage.Used && usage.ZeroDays >= unusedDropDays {
		return "unused", nil
	}
	// 「被覆盖」「小集合」要靠 hypopg 隐藏验证；接管不满 14 天、正被替换的任务也不走这两条
	if !a.hypopg || a.inTakeoverGrace(task) || a.replacing[task.ID] {
		return "", nil
	}
	fields := autoTaskFields(task.ID, task.Task)
	for _, other := range a.byColl[task.Task.CollectionID] {
		if other.ID == task.ID || !other.live() || other.Task.Status != "ready" {
			continue
		}
		for _, spec := range other.Specs {
			if len(task.Specs) == 0 {
				break
			}
			covered := true
			for _, own := range task.Specs {
				covered = covered && coversCandidate(spec, own)
			}
			if covered && (len(spec) > len(fields) || other.ID < task.ID) {
				return "covered", nil
			}
		}
	}
	if a.collectionRows(task.Task.CollectionID) < smallCollectionRows {
		verdict, err := hypoValidateHide(a.db, task.Task.CollectionID, task.Names, nil, a.shapesFor(task.Task.CollectionID), smallCollectionHideRatio)
		if err != nil {
			return "", err
		}
		if verdict.Accepted {
			return "smallCollection", nil
		}
	}
	return "", nil
}

func (a *advisor) loadRequests() ([]indexAdvice, error) {
	var rows []indexAdvice
	if err := a.db.Table("public.uns_index_advice").Select("id,collection_id,spec_key,spec::text AS spec,detail::text AS detail").Where("kind='create' AND status='proposed' AND detail->>'request'='1'").Order("created_at").Limit(200).Scan(&rows).Error; err != nil {
		return nil, err
	}
	for i := range rows {
		rows[i].detail = map[string]any{}
		_ = json.Unmarshal([]byte(rows[i].Detail), &rows[i].detail)
	}
	return rows, nil
}

// finishRequest 结束一条登记的请求；跳过时把原因写进 detail.skipReason（LookupIndexOutlook 只认规格本身不行的原因）
func (a *advisor) finishRequest(id, status, reason string) error {
	detail := map[string]any{}
	if reason != "" {
		detail["skipReason"] = reason
	}
	raw, _ := json.Marshal(detail)
	return a.db.Exec("UPDATE public.uns_index_advice SET status=?,detail=detail||?::jsonb,updated_at=? WHERE id=? AND status='proposed'", status, string(raw), a.now.UnixMilli(), id).Error
}

// isPlatformTask 声明任务里由平台接管的：Record、btree/gin、非唯一
func isPlatformTask(task queryIndexTask, doc *Document) bool {
	if task.Index.Unique || task.Index.Kind != "records" {
		return false
	}

	return true
}

// takeOverDeclaredIndexes 接管迁移（幂等）：存量非唯一 的 Record 声明任务改成 origin=auto 并记 takenOverAt，
// 不删任何物理索引；14 天后进入回收和重建。读不到集合定义的任务先不动。
func takeOverDeclaredIndexes(db *gorm.DB) (int, error) {
	var rows []repo.UnsMeta
	if err := db.Where("kind='index_state' AND data->>'type'='queryIndexTask' AND COALESCE(data->>'origin','')='' AND data->>'status' NOT IN ('removing','removed') AND data->'index'->>'kind'='records' AND COALESCE((data->'index'->>'unique')::boolean,false)=false").Find(&rows).Error; err != nil {
		return 0, err
	}
	docs := map[string]*Document{}
	taken := 0
	now := autoIndexNow().UnixMilli()
	for _, row := range rows {
		var task queryIndexTask
		if err := json.Unmarshal(row.Data, &task); err != nil {
			return taken, err
		}
		doc, ok := docs[task.CollectionID]
		if !ok {
			var collection repo.UnsMeta
			doc = nil
			if err := db.Where("kind='collection' AND id=?", task.CollectionID).Take(&collection).Error; err == nil {
				var decoded Document
				if decodeNumbers(collection.Data, &decoded) == nil {
					doc = &decoded
				}
			} else if !errors.Is(err, gorm.ErrRecordNotFound) {
				return taken, err
			}
			docs[task.CollectionID] = doc
		}
		if doc == nil || !isPlatformTask(task, doc) {
			continue
		}
		res := db.Exec(`UPDATE public.uns_meta SET data=data||jsonb_build_object('origin','auto','takenOverAt',?::bigint),revision=revision+1,updated_at=?
WHERE kind='index_state' AND id=? AND revision=? AND COALESCE(data->>'origin','')=''`, now, now, row.ID, row.Revision)
		if res.Error != nil {
			return taken, res.Error
		}
		taken += int(res.RowsAffected)
	}
	if taken > 0 {
		logx.Infof("UNS index advisor took over %d declared indexes", taken)
	}
	return taken, nil
}
