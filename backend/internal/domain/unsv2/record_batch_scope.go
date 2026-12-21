package unsv2

import (
	"context"
	"encoding/json"
	"fmt"
	"strings"

	"backend/internal/domain/unsmeta"
	"backend/internal/repo"
	"gorm.io/gorm"
)

const (
	batchScopeProbeCount = 2
	batchScopeMaxIDs     = 200
	batchRecordIDs       = "$batch.recordIds"
)

type recordBatchScope struct {
	IDsFrom      string `json:"idsFrom"`
	RequireEmpty string `json:"requireEmpty"`
	MinIDs       int    `json:"minIds"`
	MaxIDs       int    `json:"maxIds"`
}

func parseRecordBatchScope(ctx context.Context, request recordBatchRequest) (*recordBatchScope, error) {
	if len(request.Scope) == 0 {
		return nil, nil
	}
	var scope recordBatchScope
	if err := Decode(request.Scope, &scope); err != nil {
		return nil, invalid("scope", "scope requires idsFrom, requireEmpty, minIds and maxIds")
	}
	if len(request.Queries) <= batchScopeProbeCount || scope.IDsFrom == scope.RequireEmpty ||
		!batchQueryID.MatchString(scope.IDsFrom) || !batchQueryID.MatchString(scope.RequireEmpty) ||
		scope.MinIDs < 1 || scope.MaxIDs < scope.MinIDs || scope.MaxIDs > batchScopeMaxIDs {
		return nil, invalid("scope", "scope requires two distinct probe IDs, at least one dependent query and 1 <= minIds <= maxIds <= 200")
	}
	// 保存点不能把调用方事务升级为自己的可重复读只读快照。
	if db := repo.GetUnsConn(ctx); db != nil && db.Statement != nil {
		if _, nested := db.Statement.ConnPool.(gorm.TxCommitter); nested {
			return nil, invalid("scope", "scope requires its own repeatable-read transaction")
		}
	}
	return &scope, nil
}

func (s *recordBatchScope) validQueryPosition(i int, id, op string) bool {
	switch i {
	case 0:
		return id == s.IDsFrom && op == "find"
	case 1:
		return id == s.RequireEmpty && op == "find"
	default:
		return op == "aggregate"
	}
}

func (s *recordBatchScope) validateProbe(i int, q recordBatchQuery) error {
	path := fmt.Sprintf("queries[%d]", i)
	if len(q.Sort) != 0 || q.Cursor != "" || q.Page != nil || q.Count != nil {
		return invalid(path, "scope probes require a first find page without sorting or total")
	}
	filter := map[string]any{}
	if len(q.Filter) != 0 {
		if err := Decode(q.Filter, &filter); err != nil || filter == nil {
			return invalid(path+".filter", "scope probe requires an object filter")
		}
	}
	if i == 0 {
		if len(filter) != 0 || q.Limit != s.MaxIDs {
			return invalid(path, "scope ID probe requires an empty filter and limit equal to maxIds")
		}
		return nil
	}
	predicate, _ := filter["_id"].(map[string]any)
	pattern, _ := predicate["$like"].(string)
	prefix, wildcard := strings.CutSuffix(pattern, "%")
	var projection map[string]any
	if q.Limit != 1 || len(filter) != 1 || len(predicate) != 1 || !wildcard || prefix == "" || strings.ContainsAny(prefix, "%_\\") ||
		Decode(q.Projection, &projection) != nil || len(projection) != 1 || projection["_id"] != json.Number("1") {
		return invalid(path, "scope empty probe requires an ID prefix filter, ID-only projection and limit 1")
	}
	return nil
}

func (s *recordBatchScope) resolve(results map[string]any) ([]string, *Fault) {
	records, complete := completeBatchScopePage(results[s.IDsFrom])
	if !complete {
		return nil, batchScopeFault("The ID probe did not return a complete page")
	}
	if len(records) < s.MinIDs || len(records) > s.MaxIDs {
		return nil, batchScopeFault("The ID probe returned a record count outside the requested scope")
	}
	catalog, complete := completeBatchScopePage(results[s.RequireEmpty])
	if !complete || len(catalog) != 0 {
		return nil, batchScopeFault("The catalog probe did not prove the absence of matching records")
	}
	ids := make([]string, 0, len(records))
	seen := make(map[string]bool, len(records))
	for _, row := range records {
		if row == nil || !unsmeta.ValidID(row.ID) || seen[row.ID] {
			return nil, batchScopeFault("The ID probe did not return distinct valid record IDs")
		}
		seen[row.ID] = true
		ids = append(ids, row.ID)
	}
	return ids, nil
}

func completeBatchScopePage(item any) ([]*RecordDocument, bool) {
	result, _ := item.(map[string]any)
	data, _ := result["data"].(map[string]any)
	page, _ := data["pageInfo"].(map[string]any)
	hasMore, hasPage := page["hasMore"].(bool)
	records, hasRecords := data["items"].([]*RecordDocument)
	return records, result["ok"] == true && hasPage && !hasMore && hasRecords
}

func batchScopeFault(reason string) *Fault {
	return &Fault{Code: "CONDITION_FAILED", Path: "scope", Message: "Scoped query was skipped", Reason: reason,
		Execution: "notStarted", Repair: "Use the ordinary query path if the scope cannot be confirmed"}
}

// 批处理只绑定显式启用的 $match 字段 $in 槽位。普通请求中的相同字符串仍是字面量。
type recordBatchIDBinding struct {
	stages        []map[string]any
	slots         []map[string]any
	templateBytes int
}

func prepareRecordBatchIDs(pipeline []map[string]json.RawMessage) (*recordBatchIDBinding, error) {
	raw, err := json.Marshal(pipeline)
	if err != nil {
		return nil, err
	}
	binding := recordBatchIDBinding{templateBytes: len(raw)}
	if err := Decode(raw, &binding.stages); err != nil {
		return nil, err
	}
	markerCount := 0
	for _, stage := range binding.stages {
		markerCount += countRecordBatchIDMarkers(stage)
		binding.collectStage(stage)
	}
	if markerCount == 0 || markerCount != len(binding.slots) {
		return nil, invalid("pipeline", "scope IDs require a single $batch.recordIds marker in each bound field $in list")
	}
	return &binding, nil
}

func (b *recordBatchIDBinding) collectStage(stage map[string]any) {
	if len(stage) != 1 {
		return
	}
	for op, value := range stage {
		switch op {
		case "$match":
			filter, _ := value.(map[string]any)
			b.collectFilter(filter)
		case "$lookup", "$unionWith":
			config, _ := value.(map[string]any)
			b.collectStages(config["pipeline"])
		case "$branch":
			branches, _ := value.([]any)
			for _, branch := range branches {
				b.collectStages(branch)
			}
		}
	}
}

func (b *recordBatchIDBinding) collectStages(value any) {
	stages, _ := value.([]any)
	for _, value := range stages {
		stage, _ := value.(map[string]any)
		b.collectStage(stage)
	}
}

func (b *recordBatchIDBinding) collectFilter(filter map[string]any) {
	for field, value := range filter {
		if field == "$and" {
			filters, _ := value.([]any)
			for _, item := range filters {
				term, _ := item.(map[string]any)
				b.collectFilter(term)
			}
			continue
		}
		if strings.HasPrefix(field, "$") {
			continue
		}
		ops, _ := value.(map[string]any)
		list, _ := ops["$in"].([]any)
		if len(list) == 1 && list[0] == batchRecordIDs {
			b.slots = append(b.slots, ops)
		}
	}
}

func countRecordBatchIDMarkers(value any) int {
	count := 0
	switch value := value.(type) {
	case string:
		if value == batchRecordIDs {
			return 1
		}
	case []any:
		for _, item := range value {
			count += countRecordBatchIDMarkers(item)
		}
	case map[string]any:
		for key, item := range value {
			count += countRecordBatchIDMarkers(key) + countRecordBatchIDMarkers(item)
		}
	}
	return count
}

func (b *recordBatchIDBinding) bind(ids []string) ([]map[string]json.RawMessage, error) {
	encodedIDs, err := json.Marshal(ids)
	if err != nil {
		return nil, err
	}
	// 在扩展任何槽位之前检查请求字节预算，避免小标记放大为大文档。
	extra := len(encodedIDs) - len(`["$batch.recordIds"]`)
	if extra > 0 && len(b.slots) > (MaxBodyBytes-b.templateBytes)/extra {
		return nil, problem("REQUEST_TOO_LARGE", "bound scope pipeline exceeds the request size limit")
	}
	for _, slot := range b.slots {
		slot["$in"] = json.RawMessage(encodedIDs)
	}
	encoded, err := json.Marshal(b.stages)
	if err != nil {
		return nil, err
	}
	var stages []map[string]json.RawMessage
	err = json.Unmarshal(encoded, &stages)
	return stages, err
}
