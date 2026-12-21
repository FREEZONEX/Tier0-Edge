package unsv2

import (
	"encoding/json"
	"fmt"
	"reflect"
	"strings"
	"time"

	"backend/internal/domain/unsmeta"
)

const (
	pipelineExpressionMaxDepth = 8
	pipelineExpressionMaxNodes = 512
	maxExpressionStringBytes   = 1 << 20
	maxJSONExtractPathSegments = 32
)

func expressionRuntimeError(message string) error {
	if strings.Contains(message, "expression scalar array required:") {
		return pipelineError("$in second operand must evaluate to an array of scalar values")
	}
	if strings.Contains(message, "expression string budget exceeded:") {
		return &Fault{Code: "EXPRESSION_BUDGET_EXCEEDED", Message: "String expression exceeds its 1 MiB intermediate value budget", Repair: "Reduce concatenated inputs or the number of string transformations"}
	}
	return nil
}

// Bind every child exactly once, in SQL text order. Aliases are local to this
// scalar subquery, including when a child contains another expression.
func expressionSQL(children []pipelineExpr, body, kind string) pipelineExpr {
	if len(children) == 0 {
		return pipelineExpr{sql: body, schema: &unsmeta.Schema{Type: kind}}
	}
	columns := make([]string, len(children))
	args := []any{}
	for i, child := range children {
		columns[i] = "NULLIF(" + child.sql + ",'null'::jsonb) AS v" + fmt.Sprint(i)
		args = append(args, child.args...)
	}
	return pipelineExpr{sql: "(SELECT " + body + " FROM (SELECT " + strings.Join(columns, ",") + " OFFSET 0) AS ex)", args: args, schema: &unsmeta.Schema{Type: kind}}
}

func pipelineExpressionText(e pipelineExpr) string {
	if e.textSQL != "" {
		return e.textSQL
	}
	return "(" + e.sql + " #>> '{}')"
}

// 字符串算子之间传递 text，只有离开字符串路径时才生成 JSONB。
// 与 expressionSQL 一样，每个操作数只求值一次，参数按 SQL 中的出现顺序绑定。
func textExpressionSQL(children []pipelineExpr, body string) pipelineExpr {
	columns := make([]string, len(children))
	var args []any
	for i, child := range children {
		columns[i] = pipelineExpressionText(child) + " AS v" + fmt.Sprint(i)
		args = append(args, child.args...)
	}
	value := "(SELECT " + body + " FROM (SELECT " + strings.Join(columns, ",") + " OFFSET 0) AS ex)"
	return pipelineExpr{sql: "to_jsonb(" + value + ")", textSQL: value, args: args, schema: &unsmeta.Schema{Type: "string"}}
}

func boundedExpressionText(text string) string {
	bytes := "octet_length(" + text + ")"
	return "CASE WHEN " + bytes + ">" + fmt.Sprint(maxExpressionStringBytes) + " THEN (('expression string budget exceeded: ' || " + bytes + "::text)::bigint)::text ELSE " + text + " END"
}

func boundedJSONTextParse(jsonValue string) string {
	// 先检查 UTF-8 字节，再解析 JSON，保持原有超限错误。
	return "(" + boundedExpressionText("("+jsonValue+" #>> '{}')") + ")::jsonb"
}

func jsonExtractPath(value any) ([]string, bool) {
	segments, ok := value.([]any)
	if !ok || len(segments) > maxJSONExtractPathSegments {
		return nil, false
	}
	path := make([]string, len(segments))
	for i, segment := range segments {
		path[i], ok = segment.(string)
		if !ok {
			return nil, false
		}
	}
	return path, true
}

func jsonExtractTextExpression(parsed string, operands []pipelineExpr, path []string, stringOnly bool) pipelineExpr {
	segments := make([]string, len(path))
	for i, segment := range path {
		// 路径是绑定的字面字符串，点、斜杠、引号和美元符号均不解释为字段引用。
		constant, _ := pipelineConstant(segment)
		segments[i] = fmt.Sprintf("(v%d #>> '{}')", len(operands))
		operands = append(operands, constant)
	}
	input := parsed + ", VARIADIC ARRAY[" + strings.Join(segments, ",") + "]::text[]"
	if stringOnly {
		return expressionSQL(operands, "(SELECT CASE WHEN jsonb_typeof(extracted.value)='string' THEN extracted.value END FROM (SELECT jsonb_extract_path("+input+") AS value OFFSET 0) extracted)", "string")
	}
	return expressionSQL(operands, "to_jsonb(jsonb_extract_path_text("+input+"))", "string")
}

func (c *pipelineCompiler) extendedExpression(op string, value any, doc string, schema *unsmeta.Schema, depth int) (pipelineExpr, bool, error) {
	fail := func(message string) (pipelineExpr, bool, error) { return pipelineExpr{}, true, pipelineError(message) }
	compile := func(values []any) ([]pipelineExpr, error) {
		out := make([]pipelineExpr, len(values))
		for i, v := range values {
			e, err := c.expression(v, doc, schema, depth+1)
			if err != nil {
				return nil, err
			}
			out[i] = e
		}
		return out, nil
	}
	result := func(es []pipelineExpr, sql, kind string) (pipelineExpr, bool, error) {
		return expressionSQL(es, sql, kind), true, nil
	}
	if op == "$in" {
		a, ok := value.([]any)
		if !ok || len(a) != 2 {
			return fail("$in requires a scalar expression and an array expression")
		}
		scalar := func(kind string) bool {
			return kind == "string" || kind == "number" || kind == "integer" || kind == "boolean" || kind == "null"
		}
		needle, err := c.expression(a[0], doc, schema, depth+1)
		if err != nil {
			return pipelineExpr{}, true, err
		}
		if !scalar(needle.schema.Type) {
			return fail("$in first operand must be scalar")
		}
		// 仅此操作的数组操作数接受标量字面数组；不扩展全局 literal 或 Schema 类型系统。
		if literal, ok := a[1].(map[string]any); ok && len(literal) == 1 {
			if values, ok := literal["$literal"].([]any); ok {
				c.nodes++
				if depth+1 > pipelineExpressionMaxDepth || c.nodes > pipelineExpressionMaxNodes {
					return fail("expressions exceed complexity limit")
				}
				for _, value := range values {
					switch value.(type) {
					case nil, string, bool, json.Number:
					default:
						return fail("$in literal array elements must be scalar")
					}
				}
				raw, err := json.Marshal(values)
				if err != nil {
					return fail("invalid $in literal array")
				}
				array := pipelineExpr{sql: "?::jsonb", args: []any{string(raw)}, schema: &unsmeta.Schema{Type: "array"}}
				return result([]pipelineExpr{needle, array}, "to_jsonb(v1 @> jsonb_build_array(COALESCE(v0,'null'::jsonb)))", "boolean")
			}
		}
		array, err := c.expression(a[1], doc, schema, depth+1)
		if err != nil {
			return pipelineExpr{}, true, err
		}
		if array.schema.Type != "array" || array.schema.Items == nil || !scalar(array.schema.Items.Type) {
			return fail("$in second operand must be an array of scalar values")
		}
		// 动态数组一次遍历校验并比较；不能让空值或 ifNull 的不同 Items 类型静默变为 false。
		// 错误标记只含 JSON 类型，不包含业务值，统一映射为 INVALID_REQUEST。
		invalidArray := "to_jsonb(('expression scalar array required: '||COALESCE(jsonb_typeof(v1),'null'))::boolean)"
		member := "COALESCE(bool_or(member.value=COALESCE(v0,'null'::jsonb)),FALSE)"
		valid := "COALESCE(bool_and(jsonb_typeof(member.value) IN ('string','number','boolean','null')),TRUE)"
		body := "CASE WHEN jsonb_typeof(v1)='array' THEN (SELECT CASE WHEN " + valid + " THEN to_jsonb(" + member + ") ELSE " + invalidArray + " END FROM jsonb_array_elements(v1) AS member(value)) ELSE " + invalidArray + " END"
		return result([]pipelineExpr{needle, array}, body, "boolean")
	}
	if op == "$jsonExtractText" || op == "$jsonExtractString" {
		stringOnly := op == "$jsonExtractString"
		m, ok := value.(map[string]any)
		if !ok || len(m) < 2 || !stringOnly && len(m) != 2 {
			return fail(op + " requires input and path")
		}
		input, present := m["input"]
		path, valid := m["path"].([]any)
		if !present || !valid || len(path) > maxJSONExtractPathSegments {
			return fail(op + " path requires at most 32 literal string segments")
		}
		es, err := compile([]any{input})
		if err != nil {
			return pipelineExpr{}, true, err
		}
		if es[0].schema.Type != "string" && es[0].schema.Type != "null" {
			return fail(op + " input must be a JSON-encoded string")
		}
		segments, valid := jsonExtractPath(path)
		if !valid {
			return fail(op + " path segments must be literal strings")
		}
		var fallback []string
		if value, present := m["ifParentNull"]; present {
			fallback, valid = jsonExtractPath(value)
			if !valid || len(segments) < 2 {
				return fail(op + " ifParentNull requires a nested path and a literal fallback path")
			}
		}
		encoding := ""
		if value, present := m["encoding"]; present {
			encoding, _ = value.(string)
			if encoding != "hex" {
				return fail(op + " encoding must be hex when specified")
			}
		}
		for key := range m {
			switch key {
			case "input", "path", "ifParentNull", "encoding":
			default:
				return fail(op + " contains an unknown option")
			}
		}
		if encoding != "" || fallback != nil {
			return jsonExtractStringWithOptions(es, segments, fallback, encoding), true, nil
		}
		ref, _ := input.(string)
		if shared := c.projectionJSON.extractedReference(ref, es[0], segments, stringOnly); shared != "" {
			return expressionSQL(nil, shared, "string"), true, nil
		}
		return jsonExtractTextExpression(boundedJSONTextParse("v0"), es, segments, stringOnly), true, nil
	}
	if op == "$toUTF8Hex" {
		es, err := compile([]any{value})
		if err != nil {
			return pipelineExpr{}, true, err
		}
		if es[0].schema.Type != "string" && es[0].schema.Type != "null" {
			return fail("$toUTF8Hex input must be a string")
		}
		return result(es, "(SELECT to_jsonb("+boundedExpressionText("encoded.value")+") FROM (SELECT encode(convert_to("+boundedExpressionText("(v0 #>> '{}')")+",'UTF8'),'hex') AS value OFFSET 0) encoded)", "string")
	}
	if op == "$normalizeUnicode" {
		options, ok := value.(map[string]any)
		if !ok || len(options) != 2 {
			return fail("$normalizeUnicode requires input and form")
		}
		input, present := options["input"]
		form, _ := options["form"].(string)
		if !present {
			return fail("$normalizeUnicode requires input")
		}
		switch form {
		case "NFC", "NFD", "NFKC", "NFKD":
			// 只有固定归一化形式可以进入 PostgreSQL 语法，输入仍通过表达式绑定。
		default:
			return fail("$normalizeUnicode form must be NFC, NFD, NFKC or NFKD")
		}
		es, err := compile([]any{input})
		if err != nil {
			return pipelineExpr{}, true, err
		}
		if es[0].schema.Type != "string" && es[0].schema.Type != "null" {
			return fail("$normalizeUnicode input must be a string")
		}
		normalize := "normalize(" + boundedExpressionText("v0") + "," + form + ")"
		body := "(SELECT " + boundedExpressionText("normalized.value") + " FROM (SELECT " + normalize + " AS value OFFSET 0) normalized)"
		return textExpressionSQL(es, body), true, nil
	}
	if symbol, ok := map[string]string{"$eq": "=", "$ne": "<>", "$gt": ">", "$gte": ">=", "$lt": "<", "$lte": "<="}[op]; ok {
		a, ok := value.([]any)
		if !ok || len(a) != 2 {
			return fail(op + " requires two expressions")
		}
		es, err := compile(a)
		if err != nil {
			return pipelineExpr{}, true, err
		}
		x, y := es[0].schema.Type, es[1].schema.Type
		if x == "object" || x == "array" || y == "object" || y == "array" || (x != y && x != "null" && y != "null" && !(relationalNumeric(x) && relationalNumeric(y))) {
			return fail("comparison requires compatible scalar expressions")
		}
		if (x == "boolean" || y == "boolean") && op != "$eq" && op != "$ne" {
			return fail("boolean expressions support only equality")
		}
		return result(es, "to_jsonb(v0 "+symbol+" v1)", "boolean")
	}
	if op == "$and" || op == "$or" || op == "$not" {
		a, ok := value.([]any)
		if !ok || len(a) < 1 || len(a) > 64 || op == "$not" && len(a) != 1 {
			return fail(op + " requires an array of boolean expressions ($not: exactly one)")
		}
		es, err := compile(a)
		if err != nil {
			return pipelineExpr{}, true, err
		}
		terms, nulls := []string{}, []string{}
		for i, e := range es {
			if e.schema.Type != "boolean" && e.schema.Type != "null" {
				return fail("logical expressions require booleans")
			}
			v := fmt.Sprintf("v%d", i)
			terms = append(terms, "("+v+" #>> '{}')::boolean")
			nulls = append(nulls, v+" IS NULL")
		}
		join := " AND "
		if op == "$or" {
			join = " OR "
		}
		body := strings.Join(terms, join)
		if op == "$not" {
			body = "NOT (" + body + ")"
		}
		return result(es, "CASE WHEN "+strings.Join(nulls, " OR ")+" THEN NULL ELSE to_jsonb("+body+") END", "boolean")
	}
	if op == "$cond" {
		a, ok := value.([]any)
		if m, isObject := value.(map[string]any); isObject {
			if len(m) != 3 {
				return fail("$cond requires if, then and else")
			}
			x, xok := m["if"]
			y, yok := m["then"]
			z, zok := m["else"]
			if !xok || !yok || !zok {
				return fail("$cond requires if, then and else")
			}
			a = []any{x, y, z}
			ok = true
		}
		if !ok || len(a) != 3 {
			return fail("$cond requires three expressions")
		}
		var es [3]pipelineExpr
		var err error
		es[0], err = c.expression(a[0], doc, schema, depth+1)
		if err != nil {
			return pipelineExpr{}, true, err
		}
		for index := 1; index < len(es); index++ {
			es[index], err = c.lazyExpression(a[index], doc, schema, depth+1)
			if err != nil {
				return pipelineExpr{}, true, err
			}
		}
		if es[0].schema.Type != "boolean" && es[0].schema.Type != "null" {
			return fail("$cond condition must be boolean")
		}
		x, y := es[1].schema.Type, es[2].schema.Type
		kind := x
		if x != y && x != "null" && y != "null" && !(relationalNumeric(x) && relationalNumeric(y)) {
			return fail("$cond branches require matching types")
		}
		if x == "null" {
			kind = y
		}
		if relationalNumeric(x) && relationalNumeric(y) && x != y {
			kind = "number"
		}
		outputSchema := pipelineClone(es[1].schema)
		if x == "null" {
			outputSchema = pipelineClone(es[2].schema)
		}
		if (kind == "object" || kind == "array") && x != "null" && y != "null" && !reflect.DeepEqual(es[1].schema, es[2].schema) {
			return fail("$cond object/array branches must have identical declared schemas")
		}
		outputSchema.Type = kind
		// Keep branches inside CASE, not its input relation: unselected branches
		// must not execute invalid conversions or expensive nested expressions.
		args := append([]any{}, es[1].args...)
		args = append(args, es[2].args...)
		args = append(args, es[0].args...)
		return pipelineExpr{sql: "(SELECT CASE WHEN cond IS NULL THEN NULL WHEN (cond #>> '{}')::boolean THEN " + es[1].sql + " ELSE " + es[2].sql + " END FROM (SELECT NULLIF(" + es[0].sql + ",'null'::jsonb) AS cond OFFSET 0) AS condition)", args: args, schema: outputSchema}, true, nil
	}
	if op == "$concat" || op == "$toLower" || op == "$toUpper" || op == "$trim" || op == "$strLenCP" {
		a := []any{value}
		emptyAsNull := false
		if op == "$concat" {
			var ok bool
			a, ok = value.([]any)
			if !ok || len(a) < 1 || len(a) > 64 {
				return fail("$concat requires 1 to 64 expressions")
			}
		}
		if op == "$trim" {
			m, ok := value.(map[string]any)
			if !ok {
				return fail("$trim requires input and optional chars or emptyAsNull")
			}
			for key, option := range m {
				switch key {
				case "input", "chars":
				case "emptyAsNull":
					emptyAsNull, ok = option.(bool)
					if !ok {
						return fail("$trim emptyAsNull must be boolean")
					}
				default:
					return fail("unknown $trim option")
				}
			}
			input, ok := m["input"]
			if !ok {
				return fail("$trim requires input")
			}
			a = []any{input}
			if chars, ok := m["chars"]; ok {
				a = append(a, chars)
			} else {
				a = append(a, " \t\n\r\v\f\u0085\u00a0\u1680\u2000\u2001\u2002\u2003\u2004\u2005\u2006\u2007\u2008\u2009\u200a\u2028\u2029\u202f\u205f\u3000")
			}
		}
		es, err := compile(a)
		if err != nil {
			return pipelineExpr{}, true, err
		}
		terms := []string{}
		for i, e := range es {
			if e.schema.Type != "string" && e.schema.Type != "null" {
				return fail("string operator requires string expressions")
			}
			terms = append(terms, fmt.Sprintf("(v%d #>> '{}')", i))
		}
		body, kind := terms[0], "string"
		switch op {
		case "$concat":
			body = strings.Join(terms, " || ")
			lengths := make([]string, len(terms))
			nulls := make([]string, len(terms))
			for i, term := range terms {
				lengths[i] = "octet_length(" + term + ")::bigint"
				nulls[i] = fmt.Sprintf("v%d IS NULL", i)
			}
			bytes := "(" + strings.Join(lengths, "+") + ")"
			// Check operands before concatenating, including intermediate values
			// produced by earlier $set stages. The error depends on the row so
			// PostgreSQL cannot pre-evaluate it for otherwise valid queries.
			body = "CASE WHEN " + strings.Join(nulls, " OR ") + " THEN NULL WHEN " + bytes + ">" + fmt.Sprint(maxExpressionStringBytes) + " THEN (('expression string budget exceeded: ' || " + bytes + "::text)::bigint)::text ELSE " + body + " END"
		case "$toLower":
			body = "lower(" + body + ")"
		case "$toUpper":
			body = "upper(" + body + ")"
		case "$strLenCP":
			body = "char_length(" + body + ")"
			kind = "integer"
		case "$trim":
			body = "btrim(v0,v1)"
			if emptyAsNull {
				body = "NULLIF(" + body + ",'')"
			}
			return textExpressionSQL(es, body), true, nil
		}
		return result(es, "to_jsonb("+body+")", kind)
	}
	if op == "$convert" || op == "$toString" || op == "$toDecimal" || op == "$toLong" || op == "$toBool" {
		target := map[string]string{"$toString": "string", "$toDecimal": "decimal", "$toLong": "long", "$toBool": "bool"}[op]
		input := value
		if op == "$convert" {
			m, ok := value.(map[string]any)
			if !ok || len(m) != 2 {
				return fail("$convert requires only input and to")
			}
			var present bool
			input, present = m["input"]
			if !present {
				return fail("$convert requires input")
			}
			target, ok = m["to"].(string)
			if !ok {
				return fail("$convert to must be a literal type name")
			}
		}
		if target != "string" && target != "decimal" && target != "long" && target != "bool" {
			return fail("unsupported conversion target")
		}
		es, err := compile([]any{input})
		if err != nil {
			return pipelineExpr{}, true, err
		}
		source := es[0].schema.Type
		if source != "string" && source != "number" && source != "integer" && source != "boolean" && source != "null" {
			return fail("conversion requires scalar input")
		}
		text := "(v0 #>> '{}')"
		body := text
		kind := target
		switch target {
		case "decimal", "long":
			kind = "number"
			body = "(" + text + ")::numeric"
			if source == "boolean" {
				body = "CASE WHEN " + text + "='true' THEN 1::numeric WHEN " + text + "='false' THEN 0::numeric ELSE NULL::numeric END"
			}
			if source == "string" {
				body = "CASE WHEN " + text + " ~ '^[+-]{0,1}([0-9]+([.][0-9]*){0,1}|[.][0-9]+)([eE][+-]{0,1}[0-9]+){0,1}$' THEN (" + text + ")::numeric ELSE ('invalid numeric: ' || " + text + ")::numeric END"
			}
			if target == "long" {
				body = "trunc(" + body + ")::bigint"
				kind = "integer"
			}
		case "bool":
			kind = "boolean"
			body = "(" + text + ")::boolean"
			if relationalNumeric(source) {
				body = "(" + text + ")::numeric<>0"
			}
			if source == "string" {
				body = "CASE WHEN " + text + "='true' THEN TRUE WHEN " + text + "='false' THEN FALSE ELSE ('invalid boolean: ' || " + text + ")::boolean END"
			}
		}
		return result(es, "CASE WHEN v0 IS NULL THEN NULL ELSE to_jsonb("+body+") END", kind)
	}
	if op == "$dateTrunc" {
		m, ok := value.(map[string]any)
		if !ok {
			return fail("$dateTrunc requires an object")
		}
		for k := range m {
			if k != "date" && k != "unit" && k != "timezone" && k != "startOfWeek" && k != "binSize" {
				return fail("unknown $dateTrunc option")
			}
		}
		date, present := m["date"]
		if !present {
			return fail("$dateTrunc requires date")
		}
		unit, ok := m["unit"].(string)
		if !ok {
			return fail("$dateTrunc unit must be a literal string")
		}
		valid := map[string]bool{"millisecond": true, "second": true, "minute": true, "hour": true, "day": true, "week": true, "month": true, "quarter": true, "year": true}
		if !valid[unit] {
			return fail("unsupported $dateTrunc unit")
		}
		binSize := int64(1)
		if bin, ok := m["binSize"]; ok {
			n, err := pipelineInteger(bin)
			if err != nil || n < 1 || n > 1000000 {
				return fail("$dateTrunc binSize must be an integer from 1 to 1000000")
			}
			binSize = int64(n)
		}
		zone := "UTC"
		if z, ok := m["timezone"]; ok {
			zone, ok = z.(string)
			if !ok {
				return fail("timezone must be a literal IANA zone")
			}
		}
		if _, err := time.LoadLocation(zone); err != nil || zone == "Local" || zone == "" {
			return fail("invalid IANA timezone")
		}
		if binSize > 1 && (zone != "UTC" || unit == "week" || unit == "month" || unit == "quarter" || unit == "year") {
			return fail("$dateTrunc binSize greater than one requires UTC and a fixed unit (millisecond through day)")
		}
		weekday := 0
		if w, ok := m["startOfWeek"]; ok {
			s, ok := w.(string)
			if !ok || unit != "week" {
				return fail("startOfWeek requires week and a literal weekday")
			}
			days := map[string]int{"sunday": 0, "monday": 1, "tuesday": 2, "wednesday": 3, "thursday": 4, "friday": 5, "saturday": 6}
			weekday, ok = days[strings.ToLower(s)]
			if !ok {
				return fail("invalid startOfWeek")
			}
		}
		es, err := compile([]any{date})
		if err != nil {
			return pipelineExpr{}, true, err
		}
		if !relationalNumeric(es[0].schema.Type) && es[0].schema.Type != "null" {
			return fail("$dateTrunc date must be Unix milliseconds")
		}
		if alias, directSample := strings.CutPrefix(doc, "sample:"); directSample && date == "$_meta.time" && binSize == 1 && unit != "millisecond" {
			// The field has passed the usual resolver and access checks. For a
			// Sample timestamp use its SQL value directly, keeping the calendar
			// boundary and output conversion from the document path.
			boundary := pipelineDateTruncBoundary(unit, weekday, alias+".time", pipelineLiteral(unit), pipelineLiteral(zone), zone == "UTC")
			return pipelineExpr{sql: pipelineDateTruncOutput(boundary), schema: &unsmeta.Schema{Type: "integer"}}, true, nil
		}
		// Keep the original instant for truncation: a local timestamp loses
		// which occurrence of an overlapping DST hour the input belongs to.
		for _, v := range []any{unit, zone} {
			e, _ := pipelineConstant(v)
			es = append(es, e)
		}
		instant := "to_timestamp((v0 #>> '{}')::numeric/1000)"
		if binSize > 1 {
			widths := map[string]int64{"millisecond": 1, "second": 1000, "minute": 60000, "hour": 3600000, "day": 86400000}
			width := widths[unit] * binSize
			// 多桶固定时长使用 UTC Unix 纪元对齐，避免本地时间和夏令时歧义。
			return result(es, fmt.Sprintf("to_jsonb((floor((v0 #>> '{}')::numeric/%d)*%d)::bigint)", width, width), "integer")
		}
		boundary := pipelineDateTruncBoundary(unit, weekday, instant, "(v1 #>> '{}')", "(v2 #>> '{}')", false)
		return result(es, pipelineDateTruncOutput(boundary), "integer")
	}
	return pipelineExpr{}, false, nil
}

func pipelineDateTruncOutput(boundary string) string {
	return "to_jsonb(floor(extract(epoch from (" + boundary + "))*1000)::bigint)"
}

func pipelineDateTruncBoundary(unit string, weekday int, instant, unitSQL, zoneSQL string, fixedUTC bool) string {
	body := "date_trunc(" + unitSQL + "," + instant + "," + zoneSQL + ")"
	if unit == "week" {
		shift := (8 - weekday) % 7
		interval := fmt.Sprintf("interval '%d days'", shift)
		local := "(" + instant + " AT TIME ZONE " + zoneSQL + ")"
		body = "((date_trunc('week'," + local + "+" + interval + ")-" + interval + ") AT TIME ZONE " + zoneSQL + ")"
	}
	if fixedUTC || (unit != "day" && unit != "week" && unit != "month" && unit != "quarter" && unit != "year") {
		return body
	}
	// Calendar boundaries choose the first occurrence of an overlapping
	// midnight. PostgreSQL otherwise prefers standard time (e.g. Havana)
	// and can return a boundary later than an input in the first hour.
	// Check offsets on both sides and keep only exact wall-time matches;
	// nonexistent boundaries retain PostgreSQL's forward gap resolution.
	candidates := []string{"(boundary)"}
	for _, delta := range []string{"- interval '2 days'", "+ interval '2 days'"} {
		probe := "(boundary " + delta + ")"
		offset := "(" + probe + " AT TIME ZONE " + zoneSQL + ")-(" + probe + " AT TIME ZONE 'UTC')"
		candidates = append(candidates, "(((boundary AT TIME ZONE "+zoneSQL+")-("+offset+")) AT TIME ZONE 'UTC')")
	}
	return "(SELECT min(candidate) FROM (SELECT " + body + " AS boundary OFFSET 0) AS calendar_boundary CROSS JOIN LATERAL (VALUES " + strings.Join(candidates, ",") + ") AS offsets(candidate) WHERE candidate AT TIME ZONE " + zoneSQL + " = boundary AT TIME ZONE " + zoneSQL + ")"
}
