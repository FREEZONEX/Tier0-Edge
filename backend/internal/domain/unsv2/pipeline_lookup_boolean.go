package unsv2

import (
	"fmt"
	"strings"

	"backend/internal/domain/unsmeta"
)

func (c *pipelineCompiler) compileExplicitLookupExists(
	p, foreign pipelinePlan, x pipelineLookup, depth int, outer, where string, bindings map[string]pipelineExpr, rawJSON bool,
) (pipelinePlan, error) {
	if depth+1 > 4 || len(x.Pipeline) > dataPipelineBranchStages {
		return p, pipelineError("lookup nesting exceeds 4 or branch exceeds 32 stages")
	}
	for _, stage := range x.Pipeline {
		if len(stage) != 1 {
			return p, pipelineError("each stage must have exactly one operator")
		}
		for op := range stage {
			switch op {
			case "$match", "$project", "$set":
			default:
				return p, pipelineError("$lookup result exists supports only $match, $project and $set")
			}
		}
	}

	parentVariables, parentInLookup := c.variables, c.inLookup
	c.variables, c.inLookup = bindings, true
	defer func() {
		c.variables, c.inLookup = parentVariables, parentInLookup
	}()

	tail := x.Pipeline
	var args []any
	if len(tail) > 0 && tail[0]["$match"] != nil {
		value, err := pipelineDecode(tail[0]["$match"])
		match, ok := value.(map[string]any)
		if err != nil || !ok {
			return p, pipelineError("$match needs an object")
		}
		// 使用基表字段谓词，让已有的资源、作用域和时间范围索引都可参与定位。
		predicate, err := c.lookupCandidatePredicate(match, foreign.schema)
		if err != nil {
			return p, err
		}
		where += " AND (" + predicate.sql + ")"
		args = predicate.args
		if bound := mandatoryLookupEqualities(match, bindings, rawJSON); bound != "" {
			where += " AND " + bound
		}
		tail = tail[1:]
	}
	from := " FROM public.uns_record b WHERE " + where
	probe := "SELECT 1" + from
	if len(tail) > 0 {
		// 流式子查询边界防止后续投影内联重复构造记录，不缓存或预排序候选。
		foreign.sql = "SELECT " + DataDocumentSQL("records", "b") + " AS doc,1::bigint AS ord" + from + " OFFSET 0"
		foreign.args = args
		foreign.base = false
		projected, err := c.compile(foreign, tail, depth+1)
		if err != nil {
			return p, err
		}
		probe = "SELECT 1 FROM (" + projected.sql + ") candidate"
		args = projected.args
	}

	const present = "matched.present"
	bytes := "octet_length(" + outer + ".doc::text)+octet_length(" + present + "::text)+" + fmt.Sprint(256+6*len(x.As))
	guard := lookupGuard(bytes+">="+fmt.Sprint(lookupByteBudget), "exists row", bytes)
	p.sql = "SELECT " + outer + ".doc || jsonb_build_object(" + pipelineLiteral(x.As) + ",CASE WHEN " + guard + " THEN " + present + " END) AS doc," + outer + ".ord" +
		" FROM (" + p.sql + ") " + outer + " CROSS JOIN LATERAL (SELECT EXISTS (" + probe + ") AS present OFFSET 0) matched OFFSET 0"
	p.args = append(p.args, args...)
	p.schema = pipelineClone(p.schema)
	p.schema.Properties[x.As] = unsmeta.Schema{Type: "boolean"}
	p.base, p.direct = false, false
	return p, nil
}

func (c *pipelineCompiler) lookupCandidatePredicate(match map[string]any, schema *unsmeta.Schema) (pipelineExpr, error) {
	c.stages++
	if c.stages > dataPipelineTotalStages {
		return pipelineExpr{}, pipelineError("at most 64 pipeline stages including nested branches")
	}
	return c.predicate(match, "lookup:b", schema, 0)
}

// 普通关联只提前执行直接绑定等值，以及不需要转换记录值的字符串条件。
func canLowerOrderedLookupMatch(match map[string]any, bindings map[string]pipelineExpr) bool {
	if len(match) == 0 {
		return false
	}
	for field, value := range match {
		switch {
		case field == "$expr":
			node, ok := value.(map[string]any)
			if !ok || len(node) != 1 {
				return false
			}
			terms := []any{node}
			if and, ok := node["$and"].([]any); ok {
				if len(and) < 1 || len(and) > 64 {
					return false
				}
				terms = and
			}
			for _, term := range terms {
				if _, _, ok := directLookupEquality(term, bindings); !ok {
					return false
				}
			}
		case strings.HasPrefix(field, "$"):
			return false
		default:
			if !orderedLookupStringCondition(value) {
				return false
			}
		}
	}
	return true
}

func orderedLookupStringCondition(value any) bool {
	if text, ok := value.(string); ok {
		return !strings.ContainsRune(text, 0)
	}
	comparisons, ok := value.(map[string]any)
	if !ok || len(comparisons) == 0 {
		return false
	}
	for op, operand := range comparisons {
		switch op {
		case "$eq", "$lt", "$lte", "$gt", "$gte", "$like":
		default:
			return false
		}
		text, ok := operand.(string)
		if !ok || strings.ContainsRune(text, 0) {
			return false
		}
	}
	return true
}

// 只加必须成立的直接绑定等值。完整原谓词仍由编译器独立校验和执行。
func mandatoryLookupEqualities(match map[string]any, bindings map[string]pipelineExpr, rawJSON bool) string {
	var terms []string
	var expression func(any)
	expression = func(value any) {
		node, ok := value.(map[string]any)
		if !ok || len(node) != 1 {
			return
		}
		if items, ok := node["$and"].([]any); ok {
			for _, item := range items {
				expression(item)
			}
			return
		}
		path, binding, ok := directLookupEquality(node, bindings)
		if !ok {
			return
		}
		key := lookupEqualityFieldSQL(path)
		if !rawJSON {
			key = "COALESCE(" + key + ",'null'::jsonb)"
		}
		terms = append(terms, key+" = NULLIF("+binding.sql+",'null'::jsonb)")
	}
	var visit func(map[string]any)
	visit = func(node map[string]any) {
		expression(node["$expr"])
		if items, ok := node["$and"].([]any); ok {
			for _, item := range items {
				if condition, ok := item.(map[string]any); ok {
					visit(condition)
				}
			}
		}
	}
	visit(match)
	return strings.Join(terms, " AND ")
}

func directLookupEquality(term any, bindings map[string]pipelineExpr) ([]string, pipelineExpr, bool) {
	equality, ok := term.(map[string]any)
	if !ok || len(equality) != 1 {
		return nil, pipelineExpr{}, false
	}
	operands, ok := equality["$eq"].([]any)
	if !ok || len(operands) != 2 {
		return nil, pipelineExpr{}, false
	}
	field, _ := operands[0].(string)
	variable, _ := operands[1].(string)
	if strings.HasPrefix(field, "$$") {
		field, variable = variable, field
	}
	path, ok := strings.CutPrefix(field, "$")
	name, bound := strings.CutPrefix(variable, "$$")
	binding := bindings[name]
	if !ok || strings.HasPrefix(path, "$") || !bound || variable == "$$NOW" ||
		!binding.directReference || len(binding.args) != 0 {
		return nil, pipelineExpr{}, false
	}
	parts, err := pipelinePath(path)
	if err != nil || parts[0] == "_id" || parts[0] == "_meta" {
		return nil, pipelineExpr{}, false
	}
	return parts, binding, true
}

func lookupEqualityFieldSQL(parts []string) string {
	quoted := make([]string, len(parts))
	for i, part := range parts {
		quoted[i] = pipelineLiteral(part)
	}
	return "jsonb_extract_path(b.data," + strings.Join(quoted, ",") + ")"
}
