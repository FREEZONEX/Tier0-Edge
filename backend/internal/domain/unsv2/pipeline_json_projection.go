package unsv2

import (
	"encoding/json"
	"fmt"
	"strings"

	"backend/internal/domain/unsmeta"
)

type projectionJSONReuse struct {
	inputs map[string]*projectionJSONInput
	next   int
	joins  []pipelineExpr
}

type projectionJSONInput struct {
	uses  int
	alias string
	paths []projectionJSONPath
	index map[string]int
}

type projectionJSONPath struct {
	segments   []string
	stringOnly bool
}

func newProjectionJSONReuse(fields map[string]any, keys []string) *projectionJSONReuse {
	values := make([]any, 0, len(keys))
	for _, key := range keys {
		values = append(values, fields[key])
	}
	return newProjectionJSONOperandReuse(values)
}

func newGroupJSONReuse(key any, fields map[string]any) *projectionJSONReuse {
	values := make([]any, 0, len(fields))
	if parts, ok := key.(map[string]any); ok && len(parts) <= 16 {
		keys := pipelineKeys(parts)
		for _, name := range keys {
			if strings.HasPrefix(name, "$") {
				keys = nil
				values = append(values, key)
				break
			}
		}
		for _, name := range keys {
			values = append(values, parts[name])
		}
	} else {
		values = append(values, key)
	}
	for _, name := range pipelineKeys(fields) {
		if name == "_id" {
			continue
		}
		if acc, ok := fields[name].(map[string]any); ok && len(acc) == 1 {
			for op, value := range acc {
				if op != "$count" {
					values = append(values, value)
				}
			}
		}
	}
	return newProjectionJSONOperandReuse(values)
}

func newProjectionJSONOperandReuse(values []any) *projectionJSONReuse {
	inputs := make(map[string]*projectionJSONInput)
	budget := pipelineExpressionMaxNodes
	for _, value := range values {
		collectProjectionJSONInputs(value, 0, &budget, inputs)
		if budget == 0 {
			break
		}
	}
	for _, input := range inputs {
		if input.uses > 1 {
			return &projectionJSONReuse{inputs: inputs}
		}
	}
	return nil
}

// 只统计已知会执行的操作数。新运算符默认走原编译路径，惰性分支不单独触发解析。
func collectProjectionJSONInputs(value any, depth int, budget *int, inputs map[string]*projectionJSONInput) {
	if depth > pipelineExpressionMaxDepth || *budget <= 0 {
		return
	}
	*budget--
	m, ok := value.(map[string]any)
	if !ok || len(m) != 1 {
		return
	}
	for op, value := range m {
		if op == "$jsonExtractText" || op == "$jsonExtractString" {
			stringOnly := op == "$jsonExtractString"
			options, _ := value.(map[string]any)
			ref, _ := options["input"].(string)
			path, valid := jsonExtractPath(options["path"])
			if len(options) == 2 && valid && strings.HasPrefix(ref, "$") && !strings.HasPrefix(ref, "$$") {
				input := inputs[ref]
				if input == nil {
					input = &projectionJSONInput{index: make(map[string]int)}
					inputs[ref] = input
				}
				input.uses++
				key := jsonExtractPathKey(path, stringOnly)
				if _, exists := input.index[key]; !exists {
					input.index[key] = len(input.paths)
					input.paths = append(input.paths, projectionJSONPath{segments: path, stringOnly: stringOnly})
				}
			}
			return
		}
		for _, operand := range eagerProjectionOperands(op, value) {
			collectProjectionJSONInputs(operand, depth+1, budget, inputs)
			if *budget == 0 {
				break
			}
		}
	}
}

func eagerProjectionOperands(op string, value any) []any {
	switch op {
	case "$cond", "$ifNull":
		if args, ok := value.([]any); ok && len(args) > 0 {
			return args[:1]
		}
		if op == "$cond" {
			options, _ := value.(map[string]any)
			return []any{options["if"]}
		}
	case "$trim", "$convert", "$normalizeUnicode":
		options, _ := value.(map[string]any)
		if op == "$trim" {
			return []any{options["input"], options["chars"]}
		}
		return []any{options["input"]}
	case "$dateTrunc":
		options, _ := value.(map[string]any)
		return []any{options["date"]}
	case "$toLower":
		if options, ok := value.(map[string]any); ok {
			if _, specified := options["collation"]; specified {
				return []any{options["input"]}
			}
		}
		return []any{value}
	case "$toUpper", "$strLenCP", "$toString", "$toDecimal", "$toLong", "$toBool":
		return []any{value}
	case "$in", "$eq", "$ne", "$gt", "$gte", "$lt", "$lte", "$and", "$or", "$not", "$concat":
		args, _ := value.([]any)
		return args
	}
	return nil
}

func jsonExtractPathKey(path []string, stringOnly bool) string {
	raw, _ := json.Marshal(path)
	if stringOnly {
		return "string:" + string(raw)
	}
	return string(raw)
}

func (reuse *projectionJSONReuse) extractedReference(ref string, source pipelineExpr, path []string, stringOnly bool) string {
	if reuse == nil || !source.directReference || source.schema.Type != "string" || len(source.args) != 0 {
		return ""
	}
	input := reuse.inputs[ref]
	if input == nil || input.uses < 2 {
		return ""
	}
	index, exists := input.index[jsonExtractPathKey(path, stringOnly)]
	if !exists {
		return ""
	}
	if input.alias == "" {
		input.alias = fmt.Sprintf("projection_json_%d", reuse.next)
		reuse.next++
		// 保留单行解析边界，只向后续投影提供提取的值。
		// 若将整个解析结果传入各投影，Memoize 会为每个字段单独哈希大对象。
		parse := expressionSQL([]pipelineExpr{source}, boundedJSONTextParse("v0"), "object")
		columns := make([]string, len(input.paths))
		var args []any
		for i, path := range input.paths {
			extract := jsonExtractTextExpression("parsed.value", nil, path.segments, path.stringOnly)
			columns[i] = fmt.Sprintf("%s AS value_%d", extract.sql, i)
			args = append(args, extract.args...)
		}
		reuse.joins = append(reuse.joins, pipelineExpr{
			sql:  " CROSS JOIN LATERAL (SELECT " + strings.Join(columns, ",") + " FROM (SELECT " + parse.sql + " AS value OFFSET 0) parsed OFFSET 0) " + input.alias,
			args: args,
		})
	}
	return fmt.Sprintf("%s.value_%d", input.alias, index)
}

func (reuse *projectionJSONReuse) takeJoins() (string, []any) {
	if reuse == nil {
		return "", nil
	}
	var joins strings.Builder
	var args []any
	for _, join := range reuse.joins {
		joins.WriteString(join.sql)
		args = append(args, join.args...)
	}
	reuse.joins = nil
	return joins.String(), args
}

func (c *pipelineCompiler) lazyExpression(v any, doc string, schema *unsmeta.Schema, depth int) (pipelineExpr, error) {
	reuse := c.projectionJSON
	c.projectionJSON = nil
	value, err := c.expression(v, doc, schema, depth)
	c.projectionJSON = reuse
	return value, err
}
