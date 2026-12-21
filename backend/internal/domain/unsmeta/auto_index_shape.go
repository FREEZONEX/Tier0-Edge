package unsmeta

import (
	"crypto/sha256"
	"encoding/hex"
	"math"
	"sort"
	"strconv"
	"strings"
)

// 查询形状：只记字段路径、条件类别、排序和 schema 类型，不记任何查询值。
// 同一个形状由过滤编译器与顾问共用：顾问据此生成候选索引和 EXPLAIN 用的代表语句。

// 形状里的查询类型
const (
	ShapeOpFind       = "find"
	ShapeOpCount      = "count"
	ShapeOpAggregate  = "aggregate"
	ShapeOpLookup     = "lookup"
	ShapeOpUpdateMany = "updateMany"
	ShapeOpDeleteMany = "deleteMany"
	// shapeWritesHash 是 uns_query_shape_stat 的保留行：只记集合写入次数
	shapeWritesHash = "writes"
)

// ShapeSort 是形状里的一个排序字段
type ShapeSort struct {
	Field     string `json:"field"`
	Direction string `json:"direction"`
}

// QueryShape 是一类查询的形状；Types 记字段的 schema 类型（决定标量写法的类型转换），不参与哈希。
type QueryShape struct {
	Op          string            `json:"op"`
	Eq          []string          `json:"eq"`
	In          []string          `json:"in"`
	Range       []string          `json:"range"`
	Sort        []ShapeSort       `json:"sort"`
	NoIndexable []string          `json:"noIndexable"`
	Types       map[string]string `json:"types,omitempty"`
}

// normalized 让 eq/in/range/noIndexable 有序、去重，空列表统一为 []（排序保持原顺序）。
func (s QueryShape) normalized() QueryShape {
	clean := func(values []string) []string {
		out := []string{}
		seen := map[string]bool{}
		for _, value := range values {
			if !seen[value] {
				seen[value] = true
				out = append(out, value)
			}
		}
		sort.Strings(out)
		return out
	}
	s.Eq, s.In, s.Range, s.NoIndexable = clean(s.Eq), clean(s.In), clean(s.Range), clean(s.NoIndexable)
	if s.Sort == nil {
		s.Sort = []ShapeSort{}
	}
	return s
}

// Hash 是形状的稳定哈希（32 个十六进制字符），不含 Types。在请求路径上调用，手写规范串，不走 JSON 编码。
func (s QueryShape) Hash() string {
	s = s.normalized()
	var b strings.Builder
	b.Grow(128)
	b.WriteString(s.Op)
	for _, group := range [][]string{s.Eq, s.In, s.Range, s.NoIndexable} {
		b.WriteByte(0x1e)
		for _, path := range group {
			b.WriteString(path)
			b.WriteByte(0x1f)
		}
	}
	b.WriteByte(0x1e)
	for _, item := range s.Sort {
		b.WriteString(item.Field)
		b.WriteByte(0x1f)
		b.WriteString(item.Direction)
		b.WriteByte(0x1f)
	}
	sum := sha256.Sum256([]byte(b.String()))
	return hex.EncodeToString(sum[:16])
}

// Indexable 形状至少有一个能用索引的条件或排序
func (s QueryShape) Indexable() bool {
	return len(s.Eq)+len(s.In)+len(s.Range)+len(s.Sort) > 0
}

// ShapeFromQuery 从过滤条件和排序提取形状。schema 是查询编译时用的公开文档 schema（含 _id、_meta）。
// 顶层 AND（含 $and）里的字段条件按类别记录；$or、$nor、$not、$expr 与 $ne、$nin、$exists、模糊匹配等记为 noIndexable。
func ShapeFromQuery(op string, filter map[string]any, order []ShapeSort, schema *Schema) QueryShape {
	shape := QueryShape{Op: op, Types: map[string]string{}}
	classified := map[string]string{}
	var walk func(map[string]any, int)
	walk = func(obj map[string]any, depth int) {
		for key, value := range obj {
			if strings.HasPrefix(key, "$") {
				if list, ok := value.([]any); ok && key == "$and" && depth < 4 {
					for _, item := range list {
						if m, ok := item.(map[string]any); ok {
							walk(m, depth+1)
						}
					}
					continue
				}
				shape.NoIndexable = append(shape.NoIndexable, key)
				continue
			}
			parts, err := ParseFieldPath(key)
			if err != nil || len(parts) == 0 {
				continue
			}
			path := FormatFieldPath(parts)
			if field, ok := SchemaField(schema, parts); ok {
				shape.Types[path] = field.Type
			}
			ops, isOps := value.(map[string]any)
			if isOps {
				operator := false
				for name := range ops {
					operator = operator || strings.HasPrefix(name, "$")
				}
				if !operator {
					isOps = false
				}
			}
			if !isOps {
				ops = map[string]any{"$eq": value}
			}
			for name, operand := range ops {
				class := ""
				switch name {
				case "$eq":
					if operand != nil {
						class = "eq"
					}
				case "$in":
					class = "in"
				case "$gt", "$gte", "$lt", "$lte":
					class = "range"
				}
				if class == "" {
					shape.NoIndexable = append(shape.NoIndexable, name)
					continue
				}
				// 同一字段同时有等值和范围时按等值处理
				if previous := classified[path]; previous == "eq" || previous == "in" && class == "range" {
					continue
				}
				classified[path] = class
			}
		}
	}
	walk(filter, 0)
	for path, class := range classified {
		switch class {
		case "eq":
			shape.Eq = append(shape.Eq, path)
		case "in":
			shape.In = append(shape.In, path)
		case "range":
			shape.Range = append(shape.Range, path)
		}
	}
	for _, item := range order {
		parts, err := ParseFieldPath(item.Field)
		if err != nil || len(parts) == 0 {
			continue
		}
		path := FormatFieldPath(parts)
		if field, ok := SchemaField(schema, parts); ok {
			shape.Types[path] = field.Type
		}
		shape.Sort = append(shape.Sort, ShapeSort{Field: path, Direction: item.Direction})
	}
	shape = shape.normalized()
	if len(shape.Types) == 0 {
		shape.Types = nil
	}
	return shape
}

// ShapeCandidate 按 ESR 生成候选索引列：等值在前（$in 在没有排序时当等值，有排序时放在排序之后），
// 然后排序（方向保持），最后一个范围字段；最多 3 列。排序字段已在范围里出现时不再追加该范围列。
func ShapeCandidate(shape QueryShape) []QueryIndexField {
	fields := []QueryIndexField{}
	seen := map[string]bool{}
	add := func(path, direction, form string) {
		if seen[path] || len(fields) >= AutoIndexMaxFields || !autoIndexableField(path) {
			return
		}
		seen[path] = true
		fields = append(fields, QueryIndexField{Field: path, Direction: direction, Form: form})
	}
	for _, path := range shape.Eq {
		add(path, "asc", IndexFormJSON)
	}
	if len(shape.Sort) == 0 {
		for _, path := range shape.In {
			add(path, "asc", IndexFormJSON)
		}
	}
	for _, item := range shape.Sort {
		add(item.Field, item.Direction, IndexFormScalar)
	}
	if len(shape.Sort) > 0 {
		for _, path := range shape.In {
			add(path, "asc", IndexFormJSON)
		}
	}
	if len(shape.Range) > 0 {
		add(shape.Range[0], "asc", IndexFormJSON)
	}
	return fields
}

// autoIndexableField 自动索引只用业务字段（合同里规格的 field 是业务字段路径）；_id、_meta.* 由内置索引负责
func autoIndexableField(path string) bool {
	return path != "" && !strings.HasPrefix(path, "_")
}

// recordSystemColumns 是自动索引可以用的 Record 系统列（非空、不做时间换算；source_id / source_time 的编译写法特殊，不纳入）
var recordSystemColumns = map[string]string{"_meta.revision": "revision", "_meta.createdAt": "created_at", "_meta.updatedAt": "updated_at"}

// indexSpecFields 是一个物理索引按列的写法：声明的 _j / _v 一对各算一个，唯一索引按 JSON 原值（等同 json 写法）。
func indexSpecFields(id string, index QueryIndex) [][]QueryIndexField {
	expand := func(form string) []QueryIndexField {
		out := make([]QueryIndexField, len(index.Fields))
		for i, field := range index.Fields {
			parts, _ := ParseFieldPath(field.Field)
			out[i] = QueryIndexField{Field: FormatFieldPath(parts), Direction: strings.ToLower(field.Direction), Form: form}
			if out[i].Direction == "" {
				out[i].Direction = "asc"
			}
		}
		return out
	}
	if index.Type != "btree" || index.Kind != "records" {
		return nil
	}
	if IsAutoQueryIndexID(id) || len(index.Fields) > 0 && index.Fields[0].Form != "" {
		out := expand("")
		for i, field := range index.Fields {
			out[i].Form = field.Form
		}
		return [][]QueryIndexField{out}
	}
	if index.Unique {
		return [][]QueryIndexField{expand(IndexFormJSON)}
	}
	names := queryIndexNames(id, index)
	if len(names) == 1 {
		return [][]QueryIndexField{expand(IndexFormScalar)}
	}
	return [][]QueryIndexField{expand(IndexFormJSON), expand(IndexFormScalar)}
}

// coversCandidate 判断已有索引列 existing 能否服务候选 candidate：候选是它的前缀；前导的 json 列可以换顺序，
// 其余列写法、方向一致（或者全部反向）。
func coversCandidate(existing, candidate []QueryIndexField) bool {
	if len(candidate) == 0 || len(existing) < len(candidate) {
		return false
	}
	lead := 0
	for lead < len(candidate) && candidate[lead].Form == IndexFormJSON && candidate[lead].Direction == "asc" {
		lead++
	}
	want := map[string]bool{}
	for _, field := range candidate[:lead] {
		want[field.Field] = true
	}
	for _, field := range existing[:lead] {
		if field.Form != IndexFormJSON || !want[field.Field] {
			return false
		}
	}
	for _, reversed := range []bool{false, true} {
		match := true
		for i := lead; i < len(candidate); i++ {
			a, b := existing[i], candidate[i]
			direction := a.Direction
			if reversed {
				direction = map[string]string{"asc": "desc", "desc": "asc"}[direction]
			}
			if a.Field != b.Field || a.Form != b.Form || direction != b.Direction {
				match = false
				break
			}
		}
		if match {
			return true
		}
	}
	return false
}

// sameFieldNames 两组列字段名相同（顺序可以不同）
func sameFieldNames(a, b []QueryIndexField) bool {
	if len(a) != len(b) {
		return false
	}
	names := map[string]int{}
	for _, field := range a {
		names[field.Field]++
	}
	for _, field := range b {
		names[field.Field]--
	}
	for _, n := range names {
		if n != 0 {
			return false
		}
	}
	return true
}

// fieldNamesPrefix a 的字段名按顺序是 b 的前缀
func fieldNamesPrefix(a, b []QueryIndexField) bool {
	if len(a) > len(b) {
		return false
	}
	for i := range a {
		if a[i].Field != b[i].Field {
			return false
		}
	}
	return true
}

// 耗时直方图：固定上界（毫秒），最后一格是 +inf，和迁移 V3.0.0_063 的 histogram 列一致
var shapeHistogramBounds = [...]float64{1, 2, 5, 10, 20, 50, 100, 200, 500, 1000, 2000, 5000, 10000, math.Inf(1)}

// ShapeHistogramSize 直方图格数
const ShapeHistogramSize = len(shapeHistogramBounds)

// ShapeHistogramBucket 返回耗时所在的格
func ShapeHistogramBucket(ms float64) int {
	for i, bound := range shapeHistogramBounds {
		if ms <= bound {
			return i
		}
	}
	return ShapeHistogramSize - 1
}

// shapeP95 用直方图估算 p95：找到累计到 95% 的那一格，在格内按计数线性插值（格内耗时按均匀分布估）。
// 格的上界取 min(格上界, 最大耗时)，最后一格（> 10 s）的上界就是最大耗时；最大耗时为 0 表示没记，不截。
func shapeP95(histogram []int64, maxMs float64) float64 {
	var total int64
	for _, n := range histogram {
		total += n
	}
	if total == 0 {
		return 0
	}
	threshold := int64(math.Ceil(float64(total) * 0.95))
	var cumulative int64
	for i, n := range histogram {
		if n == 0 {
			continue
		}
		if cumulative+n < threshold {
			cumulative += n
			continue
		}
		lower := 0.0
		if i > 0 {
			lower = shapeHistogramBounds[i-1]
		}
		upper := shapeHistogramBounds[i]
		if maxMs > 0 {
			if maxMs <= lower {
				return maxMs
			}
			upper = min(upper, maxMs)
		}
		if math.IsInf(upper, 1) {
			return lower
		}
		return lower + (upper-lower)*float64(threshold-cumulative)/float64(n)
	}
	return maxMs
}

// 代表语句与过滤 / 排序编译器（unsv2/pipeline_filter.go）的写法逐字一致，单测锁住两边。

func shapeDataSQL(alias, path string) string {
	if column, ok := recordSystemColumns[path]; ok {
		return alias + "." + column
	}
	if path == "_id" {
		return alias + ".id"
	}
	parts, _ := ParseFieldPath(path)
	quoted := make([]string, len(parts))
	for i, part := range parts {
		quoted[i] = indexLiteral(part)
	}
	return "jsonb_extract_path(" + alias + ".data," + strings.Join(quoted, ",") + ")"
}

func shapeNative(path string) bool {
	_, ok := recordSystemColumns[path]
	return ok || path == "_id"
}

// ShapePredicateSQL 返回一个字段条件的代表 SQL，参数从 $param 起编号，返回下一个参数号。
// class 是 eq / in / range；typ 是 schema 类型。
func ShapePredicateSQL(alias, path, typ, class string, param int) (string, int) {
	p := func() string { param++; return "$" + strconv.Itoa(param-1) }
	f := shapeDataSQL(alias, path)
	if shapeNative(path) {
		cast := ""
		if typ == "integer" || typ == "number" {
			cast = "::numeric"
		}
		switch class {
		case "in":
			first := p() + cast
			return "(" + f + " = " + first + " OR " + f + " = " + p() + cast + ")", param
		case "range":
			return f + " >= " + p() + cast, param
		}
		return f + " = " + p() + cast, param
	}
	switch class {
	case "in":
		first := p() + "::jsonb"
		return "COALESCE(" + f + ",'null'::jsonb) IN (" + first + "," + p() + "::jsonb)", param
	case "range":
		kind := typ
		if kind == "integer" {
			kind = "number"
		}
		// 代表语句用上下界两个参数：通用计划对单边范围的选择率估得很大，会低估索引的收益
		lower := p()
		return "(COALESCE(" + f + ",'null'::jsonb) >= " + lower + "::jsonb AND COALESCE(" + f + ",'null'::jsonb) <= " + p() + "::jsonb AND COALESCE(jsonb_typeof(" + f + ")=" + indexLiteral(kind) + ",FALSE))", param
	}
	// 编译器对等值写成 f = $1 AND COALESCE(f,'null') = $1；代表语句只留 COALESCE 那一半：
	// 两个条件叠在一起时通用计划把结果估成 1 行，排序变得「免费」，看不出索引对排序 + 分页的收益
	return "COALESCE(" + f + ",'null'::jsonb) = " + p() + "::jsonb", param
}

// ShapeSortSQL 返回一个排序项的代表 SQL
func ShapeSortSQL(alias, path, typ, direction string) string {
	f := shapeDataSQL(alias, path)
	if shapeNative(path) {
		return f + " " + strings.ToUpper(direction)
	}
	s := "(" + f + " #>> '{}')"
	switch typ {
	case "number", "integer":
		s = "(" + s + ")::numeric"
	case "boolean":
		s = "(" + s + ")::boolean"
	}
	return s + " " + strings.ToUpper(direction) + " NULLS LAST"
}

// shapeExplainSQL 生成形状的代表查询：collection_id 用字面量（部分索引谓词才能匹配），其余条件保留 $n。
func shapeExplainSQL(collectionID string, shape QueryShape) string {
	where := []string{"r.collection_id=" + indexLiteral(collectionID), "r.deleted_at IS NULL"}
	param := 1
	for _, group := range []struct {
		class string
		paths []string
	}{{"eq", shape.Eq}, {"in", shape.In}, {"range", shape.Range}} {
		for _, path := range group.paths {
			var predicate string
			predicate, param = ShapePredicateSQL("r", path, shape.Types[path], group.class, param)
			where = append(where, predicate)
		}
	}
	if shape.Op == ShapeOpCount {
		return "SELECT count(*) FROM public.uns_record AS r WHERE " + strings.Join(where, " AND ")
	}
	if len(shape.Sort) == 0 {
		// 没有排序的查询按 id 分页；按默认选择率，规划器会以为沿主键扫一小段就能凑够一页，
		// 实际上稀疏条件要扫完整个集合。代表语句不带分页，比较的是取出全部匹配行的代价。
		return "SELECT r.id FROM public.uns_record AS r WHERE " + strings.Join(where, " AND ")
	}
	order := []string{}
	for _, item := range shape.Sort {
		order = append(order, ShapeSortSQL("r", item.Field, shape.Types[item.Field], item.Direction))
	}
	order = append(order, "r.id")
	return "SELECT r.id FROM public.uns_record AS r WHERE " + strings.Join(where, " AND ") + " ORDER BY " + strings.Join(order, ",") + " LIMIT 20"
}
