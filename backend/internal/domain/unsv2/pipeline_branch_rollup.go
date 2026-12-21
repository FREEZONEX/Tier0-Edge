package unsv2

import (
	"encoding/json"
	"fmt"
	"strings"

	"backend/internal/domain/unsmeta"
)

type branchRollupKey struct {
	name, source string
}

type branchDistinctRollup struct {
	keys           []branchRollupKey
	identity       string
	projection     string
	projectionArgs []any
}

// 调用方先编译原分支，保留字段策略、阶段预算及并集架构校验。这里只替换纯分组的物理执行计划。
func compileDistinctBranchRollup(p pipelinePlan, pipelines [][]map[string]json.RawMessage, input string, schema *unsmeta.Schema) (pipelinePlan, bool) {
	if len(pipelines) != 2 {
		return p, false
	}
	fine, ok := parseBranchDistinctRollup(pipelines[0], false)
	if !ok {
		return p, false
	}
	coarse, ok := parseBranchDistinctRollup(pipelines[1], true)
	if !ok || coarse.identity != fine.identity {
		return p, false
	}
	columns, keyParts, sortTerms := []string{}, []string{}, []string{"dimension"}
	coarseColumn := ""
	dimensionColumn := ""
	for i, key := range fine.keys {
		if field, ok := unsmeta.SchemaField(p.schema, []string{key.source}); !ok || field.Type != "string" {
			return p, false
		}
		column := fmt.Sprintf("key%d", i)
		columns = append(columns, column)
		keyParts = append(keyParts, pipelineLiteral(key.name), column)
		sortTerms = append(sortTerms, "CASE WHEN dimension=0 THEN "+column+" #>> '{}' END ASC NULLS LAST")
		if key.source == coarse.keys[0].source {
			coarseColumn = column
		} else {
			dimensionColumn = column
		}
	}
	if coarseColumn == "" || dimensionColumn == "" {
		return p, false
	}
	if field, ok := unsmeta.SchemaField(p.schema, []string{fine.identity}); !ok || field.Type != "string" {
		return p, false
	}
	sortTerms = append(sortTerms, "CASE WHEN dimension=1 THEN "+coarseColumn+" #>> '{}' END ASC NULLS LAST", "group_key::text")
	// 缺失和 JSON null 都是一个分组键。保留为 JSON null，避免 COUNT(DISTINCT) 忽略 SQL NULL。
	inputs := []string{"COALESCE(doc -> " + pipelineLiteral(fine.identity) + ",'null'::jsonb) AS identity_key"}
	for i, key := range fine.keys {
		inputs = append(inputs, "COALESCE(doc -> "+pipelineLiteral(key.source)+",'null'::jsonb) AS "+columns[i])
	}
	keys := strings.Join(columns, ",")
	projection := "CASE WHEN dimension=0 THEN " + fine.projection + " ELSE " + coarse.projection + " END"
	args := append(append([]any{}, p.args...), fine.projectionArgs...)
	args = append(args, coarse.projectionArgs...)
	return pipelinePlan{schema: schema, args: args, sql: "WITH " + input + " AS MATERIALIZED (" + p.sql + "), " +
		"rollup_keys AS (SELECT " + strings.Join(inputs, ",") + " FROM " + input + "), " +
		"rollup_groups AS (SELECT " + keys + ",GROUPING(" + dimensionColumn + ") AS dimension,count(DISTINCT identity_key) AS total " +
		"FROM rollup_keys GROUP BY GROUPING SETS ((" + keys + "),(" + coarseColumn + "))) " +
		"SELECT " + projection + " AS doc,row_number() OVER (ORDER BY " + strings.Join(sortTerms, ",") + ") AS ord FROM " +
		"(SELECT rollup_groups.*,CASE WHEN dimension=0 THEN jsonb_build_object(" + strings.Join(keyParts, ",") + ") ELSE " + coarseColumn + " END AS group_key FROM rollup_groups) r"}, true
}

func parseBranchDistinctRollup(stages []map[string]json.RawMessage, coarse bool) (branchDistinctRollup, bool) {
	var rollup branchDistinctRollup
	if len(stages) != 4 || len(stages[0]) != 1 || len(stages[1]) != 1 || len(stages[2]) != 1 || len(stages[3]) != 1 {
		return rollup, false
	}
	var dedup, grouped, project map[string]any
	if !decodeBranchRollupObject(stages[0]["$group"], &dedup) || !decodeBranchRollupObject(stages[1]["$group"], &grouped) || !decodeBranchRollupObject(stages[3]["$project"], &project) {
		return rollup, false
	}
	dedupKeys, ok := dedup["_id"].(map[string]any)
	if !ok || len(dedupKeys) < 2 || len(dedupKeys) > 9 {
		return rollup, false
	}
	groupKeys, isObject := grouped["_id"].(map[string]any)
	if coarse {
		if len(dedup) != 2 || len(grouped) != 3 || len(dedupKeys) != 2 || isObject {
			return rollup, false
		}
		groupKeys = map[string]any{"_id": grouped["_id"]}
	} else if len(dedup) != 1 || len(grouped) != 2 || !isObject || len(groupKeys) < 2 || len(groupKeys) != len(dedupKeys)-1 {
		return rollup, false
	}
	var order []RecordOrder
	if Decode(stages[2]["$sort"], &order) != nil || len(order) != len(groupKeys) {
		return rollup, false
	}
	usedKeys, usedSources := map[string]bool{}, map[string]bool{}
	for _, term := range order {
		key := term.Field
		if !coarse {
			key, _ = strings.CutPrefix(key, "_id.")
			if term.Field == key || branchRollupField("$"+key, "$") != key {
				return rollup, false
			}
		}
		dedupName := branchRollupField(groupKeys[key], "$_id.")
		source := branchRollupField(dedupKeys[dedupName], "$")
		if term.Direction != "asc" || dedupName == "" || source == "" || usedKeys[dedupName] || usedSources[source] {
			return rollup, false
		}
		usedKeys[dedupName] = true
		usedSources[source] = true
		rollup.keys = append(rollup.keys, branchRollupKey{name: key, source: source})
	}
	for key, value := range dedupKeys {
		if branchRollupField("$"+key, "$") != key {
			return rollup, false
		}
		if !usedKeys[key] {
			rollup.identity = branchRollupField(value, "$")
		}
	}
	if rollup.identity == "" || usedSources[rollup.identity] {
		return rollup, false
	}
	fields := map[string]string{"_id": "group_key"}
	counted, selected := false, false
	for name, accumulator := range grouped {
		if name == "_id" {
			continue
		}
		value := branchRollupAccumulator(accumulator, "$sum")
		switch {
		case !counted && branchRollupOne(value):
			counted = true
		case coarse && !selected && branchRollupOne(branchRollupAccumulator(dedup[branchRollupField(value, "$")], "$max")):
			selected = true
		default:
			return rollup, false
		}
		fields[name] = "total"
	}
	if !counted || selected != coarse {
		return rollup, false
	}
	rollup.projection, rollup.projectionArgs, ok = branchRollupProjection(project, fields)
	return rollup, ok
}

func decodeBranchRollupObject(raw json.RawMessage, target *map[string]any) bool {
	value, err := pipelineDecode(raw)
	if err != nil {
		return false
	}
	var ok bool
	*target, ok = value.(map[string]any)
	return ok
}

func branchRollupField(v any, prefix string) string {
	text, ok := v.(string)
	name, hasPrefix := strings.CutPrefix(text, prefix)
	parts, err := pipelinePath(name)
	if !ok || !hasPrefix || err != nil || len(parts) != 1 || parts[0] != name || strings.HasPrefix(name, "$") {
		return ""
	}
	return name
}

func branchRollupAccumulator(v any, operator string) any {
	if accumulator, ok := v.(map[string]any); ok && len(accumulator) == 1 {
		return accumulator[operator]
	}
	return nil
}

func branchRollupOne(v any) bool {
	n, ok := v.(json.Number)
	return ok && n.String() == "1"
}

func branchRollupProjection(project map[string]any, fields map[string]string) (string, []any, bool) {
	if len(project) > 16 {
		return "", nil, false
	}
	parts, args := []string{}, []any{}
	for _, key := range pipelineKeys(project) {
		if branchRollupField("$"+key, "$") != key {
			return "", nil, false
		}
		value := project[key]
		if n, ok := value.(json.Number); ok && n.String() == "0" && key == "_id" {
			continue
		}
		var expression string
		if literal, ok := value.(map[string]any); ok && len(literal) == 1 {
			v, exists := literal["$literal"]
			if !exists {
				return "", nil, false
			}
			constant, err := pipelineConstant(v)
			if err != nil {
				return "", nil, false
			}
			args = append(args, constant.args...)
			expression = constant.sql
		} else if branchRollupOne(value) {
			expression = fields[key]
		} else {
			expression = fields[branchRollupField(value, "$")]
		}
		if expression == "" {
			return "", nil, false
		}
		parts = append(parts, pipelineLiteral(key), expression)
	}
	return "jsonb_build_object(" + strings.Join(parts, ",") + ")", args, len(parts) > 0
}
