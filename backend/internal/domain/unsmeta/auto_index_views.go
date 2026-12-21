package unsmeta

import (
	"context"
	"encoding/json"
	"errors"
	"sort"
	"time"

	repo "backend/internal/repo"
	"github.com/google/uuid"
	"gorm.io/gorm"
)

// 集合详情、App context 与控制台列表里的自动索引部分，以及固定 / 禁用两个操作。调用方负责集合授权。

// AutoIndexFieldView 是 CloudAutoIndexField：自动索引的一列，form 总是给出。
type AutoIndexFieldView struct {
	Field     string `json:"field"`
	Direction string `json:"direction"`
	Form      string `json:"form"`
}

// AutoIndexSpecView 是 CloudAutoIndexSpec
type AutoIndexSpecView struct {
	Paths  []string             `json:"paths"`
	Fields []AutoIndexFieldView `json:"fields"`
}

// AutoIndexView 是 CloudAutoIndex：一个平台管理的索引任务（新建的或接管的存量任务）。
type AutoIndexView struct {
	ID            string            `json:"id"`
	Name          string            `json:"name"`
	PhysicalNames []string          `json:"physicalNames"`
	Spec          AutoIndexSpecView `json:"spec"`
	State         string            `json:"state"`
	Error         string            `json:"error,omitempty"`
	Origin        string            `json:"origin"`
	TakenOver     int               `json:"takenOver"`
	Pinned        int               `json:"pinned"`
	Reason        *AutoIndexReason  `json:"reason"`
	P95AfterMs    *float64          `json:"p95AfterMs"`
	Replaces      []string          `json:"replaces"`
	CreatedAt     int64             `json:"createdAt"`
	LastUsedAt    *int64            `json:"lastUsedAt"`
}

// SlowQuerySortField 是 CloudSlowQuerySortField
type SlowQuerySortField struct {
	Field     string `json:"field"`
	Direction string `json:"direction"`
}

// SlowQueryAdvice 是 CloudSlowQueryAdvice；Code 取值见合同说明，可能增加新值。
type SlowQueryAdvice struct {
	Code    string `json:"code"`
	IndexID string `json:"indexId,omitempty"`
}

// SlowQueryShapeView 是 CloudSlowQueryShape：只有字段路径和统计，不含查询值。
type SlowQueryShapeView struct {
	ShapeHash   string               `json:"shapeHash"`
	Op          string               `json:"op"`
	Eq          []string             `json:"eq"`
	In          []string             `json:"in"`
	Range       []string             `json:"range"`
	Sort        []SlowQuerySortField `json:"sort"`
	NoIndexable []string             `json:"noIndexable"`
	Calls       int64                `json:"calls"`
	P95Ms       float64              `json:"p95Ms"`
	Timeouts    int64                `json:"timeouts"`
	Advice      SlowQueryAdvice      `json:"advice"`
}

// AutoIndexDisabledSpecView 是 CloudAutoIndexDisabledSpec
type AutoIndexDisabledSpecView struct {
	SpecKey    string            `json:"specKey"`
	Spec       AutoIndexSpecView `json:"spec"`
	DisabledAt int64             `json:"disabledAt"`
}

// CollectionAutoIndexInfo 是一个集合的自动索引、慢查询形状与禁用规格；各列表至少是空数组。
type CollectionAutoIndexInfo struct {
	AutoIndexes   []AutoIndexView
	SlowShapes    []SlowQueryShapeView
	DisabledSpecs []AutoIndexDisabledSpecView
}

// ErrAutoIndexNotFound 集合下没有这个自动索引
var ErrAutoIndexNotFound = errors.New("UnsMeta.autoIndexNotFound")

func specView(fields []QueryIndexField) AutoIndexSpecView {
	view := AutoIndexSpecView{Paths: make([]string, len(fields)), Fields: make([]AutoIndexFieldView, len(fields))}
	for i, field := range fields {
		direction, form := field.Direction, field.Form
		if direction == "" {
			direction = "asc"
		}
		if form == "" {
			form = IndexFormJSON
		}
		view.Paths[i] = field.Field
		view.Fields[i] = AutoIndexFieldView{Field: field.Field, Direction: direction, Form: form}
	}
	return view
}

func autoIndexView(id string, createdAt int64, task queryIndexTask, replacing bool, used map[string]int64) AutoIndexView {
	names := queryIndexNames(id, task.Index)
	state := task.Status
	switch state {
	case "pending", "building", "ready", "removing", "failed":
	default:
		state = "pending"
	}
	if replacing && state == "ready" {
		state = "replacing"
	}
	view := AutoIndexView{ID: id, Name: names[0], PhysicalNames: names, Spec: specView(autoTaskFields(id, task)), State: state, Origin: IndexOriginAuto,
		Reason: task.Reason, P95AfterMs: task.P95AfterMs, Replaces: append([]string{}, task.Replaces...), CreatedAt: createdAt}
	if state == "failed" {
		view.Error = task.ErrorCode
	}
	if task.TakenOverAt > 0 {
		view.TakenOver = 1
	}
	if task.Pinned {
		view.Pinned = 1
	}
	if last, ok := used[id]; ok {
		view.LastUsedAt = &last
	}
	return view
}

// CollectionAutoIndexes 批量读取集合的自动索引、慢查询形状（最多 slowLimit 条）与禁用规格。
func CollectionAutoIndexes(ctx context.Context, ids []string, slowLimit int) (map[string]CollectionAutoIndexInfo, error) {
	out := make(map[string]CollectionAutoIndexInfo, len(ids))
	for _, id := range ids {
		out[id] = CollectionAutoIndexInfo{AutoIndexes: []AutoIndexView{}, SlowShapes: []SlowQueryShapeView{}, DisabledSpecs: []AutoIndexDisabledSpecView{}}
	}
	if len(ids) == 0 {
		return out, nil
	}
	db := repo.GetUnsConn(ctx).WithContext(ctx).Session(&gorm.Session{NewDB: true})
	var rows []repo.UnsMeta
	if err := db.Where("kind='index_state' AND data->>'type'='queryIndexTask' AND data->>'collectionId' IN ? AND data->>'status'<>'removed'", ids).Order("created_at,id").Find(&rows).Error; err != nil {
		return nil, err
	}
	tasks := map[string]queryIndexTask{}
	replacing := map[string]bool{}
	autoIDs := []string{}
	for _, row := range rows {
		var task queryIndexTask
		if err := json.Unmarshal(row.Data, &task); err != nil {
			return nil, err
		}
		tasks[row.ID] = task
		if task.Origin != IndexOriginAuto {
			continue
		}
		autoIDs = append(autoIDs, row.ID)
		if task.Status != "removing" {
			for _, old := range task.Replaces {
				replacing[old] = true
			}
		}
	}
	ready, err := autoIndexTablesReady(db)
	if err != nil {
		return nil, err
	}
	used := map[string]int64{}
	if ready {
		if used, err = lastUsedAt(db, autoIDs); err != nil {
			return nil, err
		}
	}
	for _, row := range rows {
		task := tasks[row.ID]
		if task.Origin != IndexOriginAuto {
			continue
		}
		info := out[task.CollectionID]
		info.AutoIndexes = append(info.AutoIndexes, autoIndexView(row.ID, row.CreatedAt, task, replacing[row.ID], used))
		out[task.CollectionID] = info
	}
	if !ready {
		return out, nil
	}
	if err := fillSlowShapes(ctx, db, ids, slowLimit, rows, tasks, out); err != nil {
		return nil, err
	}
	var disabled []indexAdvice
	if err := db.Table("public.uns_index_advice").Select("collection_id,spec_key,spec::text AS spec,created_at").Where("kind='disable' AND collection_id IN ?", ids).Order("created_at").Scan(&disabled).Error; err != nil {
		return nil, err
	}
	for _, row := range disabled {
		var spec adviceSpec
		_ = json.Unmarshal([]byte(row.Spec), &spec)
		info := out[row.CollectionID]
		info.DisabledSpecs = append(info.DisabledSpecs, AutoIndexDisabledSpecView{SpecKey: row.SpecKey, Spec: specView(spec.Fields), DisabledAt: row.CreatedAt})
		out[row.CollectionID] = info
	}
	return out, nil
}

func fillSlowShapes(ctx context.Context, db *gorm.DB, ids []string, limit int, rows []repo.UnsMeta, tasks map[string]queryIndexTask, out map[string]CollectionAutoIndexInfo) error {
	stats, err := loadShapeStats(db, ids, autoIndexNow().Add(-24*time.Hour).UnixMilli())
	if err != nil {
		return err
	}
	state, _, err := loadAdvisorState(db, "advisor")
	if err != nil {
		return err
	}
	conclusions, _ := state.Detail["conclusions"].(map[string]any)
	blocks, err := loadSpecBlocks(db, ids)
	if err != nil {
		return err
	}
	mode := AutoIndexModeOf(ctx)
	byColl := map[string][]coveringSpec{}
	building := map[string]map[string]string{}
	for _, row := range rows {
		task := tasks[row.ID]
		if task.Status != "ready" && task.Status != "pending" && task.Status != "building" {
			continue
		}
		for _, spec := range indexSpecFields(row.ID, task.Index) {
			byColl[task.CollectionID] = append(byColl[task.CollectionID], coveringSpec{ID: row.ID, Fields: spec, Ready: task.Status == "ready"})
		}
		if task.Reason != nil && (task.Status == "pending" || task.Status == "building") {
			if building[task.CollectionID] == nil {
				building[task.CollectionID] = map[string]string{}
			}
			building[task.CollectionID][task.Reason.ShapeHash] = row.ID
		}
	}
	for collectionID, collection := range stats {
		shapes := []SlowQueryShapeView{}
		for hash, stat := range collection.Shapes {
			if stat.Shape.Op == "" {
				continue
			}
			p95 := stat.P95()
			if p95 < slowShapeMinP95Ms && stat.Timeouts == 0 {
				continue
			}
			view := SlowQueryShapeView{ShapeHash: hash, Op: stat.Shape.Op, Eq: nonNil(stat.Shape.Eq), In: nonNil(stat.Shape.In), Range: nonNil(stat.Shape.Range), Sort: []SlowQuerySortField{}, NoIndexable: nonNil(stat.Shape.NoIndexable), Calls: stat.Calls, P95Ms: p95, Timeouts: stat.Timeouts}
			for _, item := range stat.Shape.Sort {
				view.Sort = append(view.Sort, SlowQuerySortField{Field: item.Field, Direction: item.Direction})
			}
			view.Advice = slowAdvice(collectionID, hash, stat.Shape, conclusions, byColl[collectionID], building[collectionID], blocks[collectionID], mode)
			shapes = append(shapes, view)
		}
		sort.Slice(shapes, func(i, j int) bool {
			if shapes[i].P95Ms != shapes[j].P95Ms {
				return shapes[i].P95Ms > shapes[j].P95Ms
			}
			return shapes[i].ShapeHash < shapes[j].ShapeHash
		})
		if len(shapes) > limit {
			shapes = shapes[:limit]
		}
		info := out[collectionID]
		info.SlowShapes = shapes
		out[collectionID] = info
	}
	return nil
}

func nonNil(values []string) []string {
	if values == nil {
		return []string{}
	}
	return values
}

// slowAdvice 优先用实时可判定的结论（已有索引、正在建、禁用、冷却、条件不可索引），其余取顾问上一轮的结论。
// coveringSpec 是一个索引任务（未退休、未失败）的一个可用前缀规格
type coveringSpec struct {
	ID     string
	Fields []QueryIndexField
	Ready  bool
}

func slowAdvice(collectionID, hash string, shape QueryShape, conclusions map[string]any, specs []coveringSpec, building map[string]string, blocks map[string]specBlock, mode string) SlowQueryAdvice {
	fields := ShapeCandidate(shape)
	if !shape.Indexable() || len(fields) == 0 {
		return SlowQueryAdvice{Code: "notIndexable"}
	}
	// 已就绪的覆盖索引优先（带上它的 ID），其次是在建的
	for _, spec := range specs {
		if spec.Ready && coversCandidate(spec.Fields, fields) {
			return SlowQueryAdvice{Code: "indexed", IndexID: spec.ID}
		}
	}
	if id := building[hash]; id != "" {
		return SlowQueryAdvice{Code: "building", IndexID: id}
	}
	for _, spec := range specs {
		if !spec.Ready && coversCandidate(spec.Fields, fields) {
			return SlowQueryAdvice{Code: "building", IndexID: spec.ID}
		}
	}
	if block, ok := blocks[AutoIndexSpecKey(fields)]; ok && block.Reason != "skipped" {
		return SlowQueryAdvice{Code: block.Reason}
	}
	if mode == AutoIndexModeAdvise {
		return SlowQueryAdvice{Code: "adviseOnly"}
	}
	if value, ok := conclusions[collectionID+"/"+hash].(map[string]any); ok {
		code, _ := value["code"].(string)
		id, _ := value["indexId"].(string)
		if code != "" && code != "indexed" && code != "building" {
			return SlowQueryAdvice{Code: code, IndexID: id}
		}
	}
	return SlowQueryAdvice{Code: "observing"}
}

// PinAutoIndex 固定或取消固定一个自动索引，返回更新后的视图。
func PinAutoIndex(ctx context.Context, collectionID, indexID string, pinned bool) (AutoIndexView, error) {
	var view AutoIndexView
	err := repo.GetUnsConn(ctx).WithContext(ctx).Transaction(func(tx *gorm.DB) error {
		var row repo.UnsMeta
		if err := tx.Where("kind='index_state' AND id=? AND data->>'collectionId'=? AND data->>'origin'='auto' AND data->>'status'<>'removed'", indexID, collectionID).Take(&row).Error; err != nil {
			if errors.Is(err, gorm.ErrRecordNotFound) {
				return ErrAutoIndexNotFound
			}
			return err
		}
		var task queryIndexTask
		if err := json.Unmarshal(row.Data, &task); err != nil {
			return err
		}
		if task.Pinned != pinned {
			task.Pinned = pinned
			raw, _ := json.Marshal(task)
			res := tx.Model(&repo.UnsMeta{}).Where("kind='index_state' AND id=? AND revision=?", row.ID, row.Revision).Updates(map[string]any{"data": string(raw), "updated_at": autoIndexNow().UnixMilli(), "revision": gorm.Expr("revision+1")})
			if res.Error != nil {
				return res.Error
			}
			if res.RowsAffected == 0 {
				return errors.New("auto index changed concurrently; retry")
			}
		}
		replacing := false
		var count int64
		if err := tx.Model(&repo.UnsMeta{}).Where("kind='index_state' AND data->>'type'='queryIndexTask' AND data->>'status' NOT IN ('removing','removed') AND jsonb_exists(COALESCE(data->'replaces','[]'::jsonb),?)", row.ID).Count(&count).Error; err == nil {
			replacing = count > 0
		}
		used := map[string]int64{}
		if ready, err := autoIndexTablesReady(tx); err == nil && ready {
			used, _ = lastUsedAt(tx, []string{row.ID})
		}
		view = autoIndexView(row.ID, row.CreatedAt, task, replacing, used)
		return nil
	})
	return view, err
}

// DisableResult 是禁用 / 启用的结果
type DisableResult struct {
	CollectionID     string            `json:"collectionId"`
	SpecKey          string            `json:"specKey"`
	Spec             AutoIndexSpecView `json:"spec"`
	State            string            `json:"state"`
	RemovingIndexIDs []string          `json:"removingIndexIds"`
}

// SetAutoIndexSpecDisabled 禁用或启用一个规格。禁用时同规格的自动索引（含固定的）开始删除，以后不再自动建；启用只删掉禁用记录。
func SetAutoIndexSpecDisabled(ctx context.Context, collectionID string, fields []QueryIndexField, disabled bool, userID int64) (DisableResult, error) {
	normalized := make([]QueryIndexField, len(fields))
	for i, field := range fields {
		parts, _ := ParseFieldPath(field.Field)
		normalized[i] = QueryIndexField{Field: FormatFieldPath(parts), Direction: field.Direction, Form: field.Form}
	}
	key := AutoIndexSpecKey(normalized)
	out := DisableResult{CollectionID: collectionID, SpecKey: key, Spec: specView(normalized), State: "enabled", RemovingIndexIDs: []string{}}
	if disabled {
		out.State = "disabled"
	}
	err := repo.GetUnsConn(ctx).WithContext(ctx).Transaction(func(tx *gorm.DB) error {
		ready, err := autoIndexTablesReady(tx)
		if err != nil {
			return err
		}
		if !ready {
			return errors.New("auto index tables are not installed for this workspace")
		}
		if !disabled {
			if err := tx.Exec("DELETE FROM public.uns_index_advice WHERE kind='disable' AND collection_id=? AND spec_key=?", collectionID, key).Error; err != nil {
				return err
			}
			// 启用后之前被跳过的同规格请求不再生效：$lookup 可以重新登记
			return tx.Exec(`UPDATE public.uns_index_advice SET detail=detail||'{"skipReason":"voided"}'::jsonb,updated_at=? WHERE kind='create' AND status='skipped' AND detail->>'request'='1' AND collection_id=? AND spec_key=?`,
				autoIndexNow().UnixMilli(), collectionID, key).Error
		}
		var exists bool
		if err := tx.Raw("SELECT EXISTS(SELECT 1 FROM public.uns_index_advice WHERE kind='disable' AND collection_id=? AND spec_key=?)", collectionID, key).Scan(&exists).Error; err != nil {
			return err
		}
		if !exists {
			spec, _ := json.Marshal(adviceSpec{Fields: normalized})
			now := autoIndexNow().UnixMilli()
			if err := tx.Exec(`INSERT INTO public.uns_index_advice (id,collection_id,spec_key,kind,status,spec,detail,created_by,created_at,updated_at) VALUES (?,?,?,'disable','applied',?::jsonb,'{}'::jsonb,?,?,?)
ON CONFLICT DO NOTHING`, uuid.NewString(), collectionID, key, string(spec), userID, now, now).Error; err != nil {
				return err
			}
		}
		var rows []repo.UnsMeta
		if err := tx.Where("kind='index_state' AND data->>'type'='queryIndexTask' AND data->>'collectionId'=? AND data->>'origin'='auto' AND data->>'status' NOT IN ('removing','removed')", collectionID).Find(&rows).Error; err != nil {
			return err
		}
		for _, row := range rows {
			var task queryIndexTask
			if err := json.Unmarshal(row.Data, &task); err != nil {
				return err
			}
			if AutoIndexSpecKey(autoTaskFields(row.ID, task)) != key {
				continue
			}
			if err := markAutoTaskRemoving(tx, row.ID, row.Revision); err != nil {
				return err
			}
			out.RemovingIndexIDs = append(out.RemovingIndexIDs, row.ID)
		}
		return nil
	})
	return out, err
}
