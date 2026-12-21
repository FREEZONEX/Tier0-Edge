package unsmeta

import (
	"sort"

	"backend/internal/fieldpath"
)

// SchemaItemsSegment 在 schema 路径中表示数组元素；App 自有集合禁止用它作属性名。
const SchemaItemsSegment = "[]"

// SchemaRetired 记录显式收窄删掉的属性路径和枚举值，旧声明 ensure 时据此不再加回。
type SchemaRetired struct {
	Paths      []string      `json:"paths,omitempty"`
	EnumValues []RetiredEnum `json:"enumValues,omitempty"`
}

type RetiredEnum struct {
	Path   string `json:"path"`
	Values []any  `json:"values"`
}

// SchemaNote 描述声明与存储结构的差异，只用于日志和提示，不影响写入。
type SchemaNote struct {
	Path   string `json:"path"`
	Reason string `json:"reason"`
}

// SchemaConflict 描述无法通过加宽合并的差异。
type SchemaConflict struct {
	Path     string `json:"path"`
	Reason   string `json:"reason"`
	Current  string `json:"current,omitempty"`
	Declared string `json:"declared,omitempty"`
}

// SchemaPath 用公共字段路径语法拼接，数组元素使用 [] 段，根路径为空串。
func SchemaPath(parts []string) string { return fieldpath.Format(parts) }

func childPath(parts []string, segment string) []string {
	next := make([]string, len(parts), len(parts)+1)
	copy(next, parts)
	return append(next, segment)
}

// NormalizeSchema 返回副本：required 排序去重且空值为 nil，enum 去重；注解保持不变。
func NormalizeSchema(s *Schema) *Schema {
	if s == nil {
		return nil
	}
	out := *s
	out.Required = normalizeRequired(s.Required)
	out.Enum = dedupeEnum(s.Enum)
	if s.Properties != nil {
		out.Properties = make(map[string]Schema, len(s.Properties))
		for key, property := range s.Properties {
			out.Properties[key] = *NormalizeSchema(&property)
		}
	}
	if s.Items != nil {
		out.Items = NormalizeSchema(s.Items)
	}
	if s.Minimum != nil {
		value := *s.Minimum
		out.Minimum = &value
	}
	if s.Maximum != nil {
		value := *s.Maximum
		out.Maximum = &value
	}
	if s.AdditionalProperties != nil {
		value := *s.AdditionalProperties
		out.AdditionalProperties = &value
	}
	return &out
}

func normalizeRequired(required []string) []string {
	if len(required) == 0 {
		return nil
	}
	seen := map[string]bool{}
	out := make([]string, 0, len(required))
	for _, key := range required {
		if !seen[key] {
			seen[key] = true
			out = append(out, key)
		}
	}
	sort.Strings(out)
	return out
}

func dedupeEnum(values []any) []any {
	if len(values) == 0 {
		return nil
	}
	out := make([]any, 0, len(values))
	for _, value := range values {
		if !enumContains(out, value) {
			out = append(out, value)
		}
	}
	return out
}

func enumContains(values []any, value any) bool {
	for _, existing := range values {
		if equalJSONValues(existing, value) {
			return true
		}
	}
	return false
}

func closed(s *Schema) bool { return s.AdditionalProperties != nil && !*s.AdditionalProperties }

// ClosedSchemaViolation 返回第一个不是封闭对象的 object 路径；App 自有集合要求每层 object 都写 additionalProperties:false。
func ClosedSchemaViolation(s *Schema) (string, bool) {
	return closedViolation(s, nil)
}

func closedViolation(s *Schema, parts []string) (string, bool) {
	if s == nil {
		return SchemaPath(parts), true
	}
	if s.Type == "object" {
		if !closed(s) {
			return SchemaPath(parts), true
		}
		keys := sortedKeys(s.Properties)
		for _, key := range keys {
			if key == SchemaItemsSegment {
				return SchemaPath(childPath(parts, key)), true
			}
			property := s.Properties[key]
			if path, bad := closedViolation(&property, childPath(parts, key)); bad {
				return path, true
			}
		}
	}
	if s.Items != nil {
		return closedViolation(s.Items, childPath(parts, SchemaItemsSegment))
	}
	return "", false
}

func sortedKeys(properties map[string]Schema) []string {
	keys := make([]string, 0, len(properties))
	for key := range properties {
		keys = append(keys, key)
	}
	sort.Strings(keys)
	return keys
}

// SchemaStructurallyEqual 比较两个 schema 接受的值是否相同的结构表示：忽略 title/description/unit、
// required 顺序和 nil/空差异、enum 顺序和重复值。
func SchemaStructurallyEqual(a, b *Schema) bool {
	if a == nil || b == nil {
		return a == nil && b == nil
	}
	if a.Type != b.Type || !sameEnum(a.Enum, b.Enum) || !sameBound(a.Minimum, b.Minimum) || !sameBound(a.Maximum, b.Maximum) {
		return false
	}
	if (a.AdditionalProperties == nil) != (b.AdditionalProperties == nil) || a.AdditionalProperties != nil && *a.AdditionalProperties != *b.AdditionalProperties {
		return false
	}
	ra, rb := normalizeRequired(a.Required), normalizeRequired(b.Required)
	if len(ra) != len(rb) || len(a.Properties) != len(b.Properties) {
		return false
	}
	for i := range ra {
		if ra[i] != rb[i] {
			return false
		}
	}
	for key, property := range a.Properties {
		other, ok := b.Properties[key]
		if !ok || !SchemaStructurallyEqual(&property, &other) {
			return false
		}
	}
	return SchemaStructurallyEqual(a.Items, b.Items)
}

// SchemaIdentical 在结构相等之外还要求各节点注解一致，用于判断 schema:replace 是否真的无变化。
func SchemaIdentical(a, b *Schema) bool {
	return SchemaStructurallyEqual(a, b) && sameAnnotations(a, b)
}

func sameAnnotations(a, b *Schema) bool {
	if a == nil || b == nil {
		return a == nil && b == nil
	}
	if a.Title != b.Title || a.Description != b.Description || a.Unit != b.Unit || a.Format != b.Format {
		return false
	}
	for key, property := range a.Properties {
		other := b.Properties[key]
		if !sameAnnotations(&property, &other) {
			return false
		}
	}
	return sameAnnotations(a.Items, b.Items)
}

// SchemaEnumOutOfRange 返回第一个枚举值落在本节点 minimum / maximum 之外的路径；这种节点不接受该枚举值，声明自相矛盾。
func SchemaEnumOutOfRange(s *Schema) (string, bool) {
	return enumOutOfRange(s, nil)
}

func enumOutOfRange(s *Schema, parts []string) (string, bool) {
	if s == nil {
		return "", false
	}
	if s.Minimum != nil || s.Maximum != nil {
		bounds := Schema{Type: s.Type, Minimum: s.Minimum, Maximum: s.Maximum}
		for _, value := range s.Enum {
			if !bounds.Accepts(value) {
				return SchemaPath(parts), true
			}
		}
	}
	for _, key := range sortedKeys(s.Properties) {
		property := s.Properties[key]
		if path, bad := enumOutOfRange(&property, childPath(parts, key)); bad {
			return path, true
		}
	}
	return enumOutOfRange(s.Items, childPath(parts, SchemaItemsSegment))
}

func sameEnum(a, b []any) bool {
	a, b = dedupeEnum(a), dedupeEnum(b)
	if len(a) != len(b) {
		return false
	}
	for _, value := range a {
		if !enumContains(b, value) {
			return false
		}
	}
	return true
}

func sameBound(a, b *float64) bool {
	return a == nil && b == nil || a != nil && b != nil && *a == *b
}

// SchemaWidens 判断 after 是否接受 before 接受的所有值（加宽关系 W）。注解不参与；before 为空视为可加宽。
func SchemaWidens(before, after *Schema) bool {
	if before == nil {
		return true
	}
	if after == nil {
		return false
	}
	if len(before.Enum) > 0 {
		for _, value := range before.Enum {
			if !after.Accepts(value) {
				return false
			}
		}
		return true
	}
	if len(after.Enum) > 0 {
		return false
	}
	if before.Type != after.Type && (before.Type != "integer" || after.Type != "number") {
		return false
	}
	if !looserMinimum(before.Minimum, after.Minimum) || !looserMaximum(before.Maximum, after.Maximum) {
		return false
	}
	switch before.Type {
	case "object":
		allowed := map[string]bool{}
		for _, key := range before.Required {
			allowed[key] = true
		}
		for _, key := range after.Required {
			if !allowed[key] {
				return false
			}
		}
		for key, property := range before.Properties {
			next, ok := after.Properties[key]
			if !ok || !SchemaWidens(&property, &next) {
				return false
			}
		}
		if !closed(before) {
			// 开放对象里已存在的任意值可能占用新声明的属性，只有保持开放且不新增属性才是加宽。
			if closed(after) {
				return false
			}
			for key := range after.Properties {
				if _, ok := before.Properties[key]; !ok {
					return false
				}
			}
		}
	case "array":
		return SchemaWidens(before.Items, after.Items)
	}
	return true
}

// SchemaStripRetired 从声明中去掉已退休的属性路径和枚举值，返回副本和被忽略项。
// 某处声明的枚举值全部退休时改用 current 同一路径的枚举，使该声明不贡献任何新值。
func SchemaStripRetired(declared, current *Schema, retired *SchemaRetired) (*Schema, []SchemaNote) {
	out := NormalizeSchema(declared)
	if retired == nil || out == nil {
		return out, nil
	}
	paths := map[string]bool{}
	for _, path := range retired.Paths {
		paths[path] = true
	}
	enums := map[string][]any{}
	for _, item := range retired.EnumValues {
		enums[item.Path] = append(enums[item.Path], item.Values...)
	}
	notes := []SchemaNote{}
	stripRetired(out, current, nil, paths, enums, &notes)
	return out, notes
}

func stripRetired(s, current *Schema, parts []string, paths map[string]bool, enums map[string][]any, notes *[]SchemaNote) {
	path := SchemaPath(parts)
	if values, ok := enums[path]; ok && len(s.Enum) > 0 {
		kept := make([]any, 0, len(s.Enum))
		for _, value := range s.Enum {
			if enumContains(values, value) {
				*notes = append(*notes, SchemaNote{Path: path, Reason: "RETIRED_ENUM_VALUE"})
				continue
			}
			kept = append(kept, value)
		}
		// 只剩已退休值的声明不能变成「无枚举」，否则会被解释为接受任意值。
		if len(kept) == 0 {
			kept = nil
			if current != nil {
				kept = append(kept, current.Enum...)
			}
		}
		s.Enum = kept
	}
	for _, key := range sortedKeys(s.Properties) {
		next := childPath(parts, key)
		if paths[SchemaPath(next)] {
			delete(s.Properties, key)
			s.Required = removeString(s.Required, key)
			*notes = append(*notes, SchemaNote{Path: SchemaPath(next), Reason: "RETIRED_PATH"})
			continue
		}
		property := s.Properties[key]
		var existing *Schema
		if current != nil {
			if value, ok := current.Properties[key]; ok {
				existing = &value
			}
		}
		stripRetired(&property, existing, next, paths, enums, notes)
		s.Properties[key] = property
	}
	if s.Items != nil {
		var existing *Schema
		if current != nil {
			existing = current.Items
		}
		stripRetired(s.Items, existing, childPath(parts, SchemaItemsSegment), paths, enums, notes)
	}
}

func removeString(values []string, target string) []string {
	out := values[:0:0]
	for _, value := range values {
		if value != target {
			out = append(out, value)
		}
	}
	if len(out) == 0 {
		return nil
	}
	return out
}

// SchemaJoin 计算同时加宽 current 与 declared 的最小 schema（join）。declared 应先去掉 retired。
// 结构与 current 相同时直接返回 current 的副本，避免注解来回变化；冲突时 joined 为 nil。
func SchemaJoin(current, declared *Schema) (*Schema, []SchemaConflict) {
	if current == nil {
		return NormalizeSchema(declared), nil
	}
	conflicts := []SchemaConflict{}
	joined := joinSchema(NormalizeSchema(current), NormalizeSchema(declared), nil, &conflicts)
	if len(conflicts) > 0 {
		return nil, conflicts
	}
	if joined.Validate() != nil {
		return nil, []SchemaConflict{{Path: "", Reason: "LIMIT_EXCEEDED"}}
	}
	if SchemaStructurallyEqual(joined, current) {
		return NormalizeSchema(current), nil
	}
	return joined, nil
}

func joinSchema(c, d *Schema, parts []string, conflicts *[]SchemaConflict) *Schema {
	path := SchemaPath(parts)
	if d == nil {
		return c
	}
	// 已有节点的注解（title / description / unit / format）保持存储值：ensure 不写注解，只能经 schema:replace 修改，
	// 否则新旧代码版本的 ensure 会来回覆盖。新出现的属性随首次声明带入注解。
	out := Schema{Type: d.Type, Title: c.Title, Description: c.Description, Unit: c.Unit}
	switch {
	case c.Type == d.Type:
	case c.Type == "integer" && d.Type == "number" || c.Type == "number" && d.Type == "integer":
		out.Type = "number"
	default:
		*conflicts = append(*conflicts, SchemaConflict{Path: path, Reason: "TYPE_CONFLICT", Current: c.Type, Declared: d.Type})
		return &out
	}
	// 整数加宽为数值时清除不再匹配的 int32 注解，不推断新的浮点精度。
	if validSchemaFormat(out.Type, c.Format) {
		out.Format = c.Format
	}
	// 任一边没有枚举约束时结果也没有；两边都有时取并集。
	switch {
	case len(c.Enum) == 0 || len(d.Enum) == 0:
		out.Enum = nil
	default:
		merged := append([]any(nil), c.Enum...)
		for _, value := range d.Enum {
			if !enumContains(merged, value) {
				merged = append(merged, value)
			}
		}
		out.Enum = merged
	}
	out.Minimum = widerMinimum(c.Minimum, d.Minimum)
	out.Maximum = widerMaximum(c.Maximum, d.Maximum)
	if out.Type == "object" {
		out.AdditionalProperties = c.AdditionalProperties
		out.Properties = map[string]Schema{}
		for key, property := range c.Properties {
			out.Properties[key] = property
		}
		for _, key := range sortedKeys(d.Properties) {
			declared := d.Properties[key]
			existing, ok := c.Properties[key]
			if !ok {
				if !closed(c) {
					*conflicts = append(*conflicts, SchemaConflict{Path: SchemaPath(childPath(parts, key)), Reason: "OPEN_OBJECT"})
					continue
				}
				out.Properties[key] = declared
				continue
			}
			out.Properties[key] = *joinSchema(&existing, &declared, childPath(parts, key), conflicts)
		}
		declaredRequired := map[string]bool{}
		for _, key := range d.Required {
			declaredRequired[key] = true
		}
		for _, key := range c.Required {
			if declaredRequired[key] {
				out.Required = append(out.Required, key)
			}
		}
		out.Required = normalizeRequired(out.Required)
		if len(out.Properties) == 0 && c.Properties == nil {
			out.Properties = nil
		}
	} else {
		out.AdditionalProperties = nil
	}
	if out.Type == "array" {
		out.Items = joinSchema(c.Items, d.Items, childPath(parts, SchemaItemsSegment), conflicts)
	}
	return &out
}

func widerMinimum(a, b *float64) *float64 {
	if a == nil || b == nil {
		return nil
	}
	value := *a
	if *b < value {
		value = *b
	}
	return &value
}

func widerMaximum(a, b *float64) *float64 {
	if a == nil || b == nil {
		return nil
	}
	value := *a
	if *b > value {
		value = *b
	}
	return &value
}

// SchemaDeclarationNotes 列出声明比 joined 窄的地方（存储结构更宽，声明被并入），以及 joined 未强制的声明必填字段。
func SchemaDeclarationNotes(declared, joined *Schema) (ignored []SchemaNote, notRequired []string) {
	ignored, notRequired = []SchemaNote{}, []string{}
	declarationNotes(NormalizeSchema(declared), joined, nil, &ignored, &notRequired)
	return ignored, notRequired
}

func declarationNotes(d, j *Schema, parts []string, ignored *[]SchemaNote, notRequired *[]string) {
	if d == nil || j == nil {
		return
	}
	path := SchemaPath(parts)
	if d.Title != j.Title || d.Description != j.Description || d.Unit != j.Unit || d.Format != j.Format {
		*ignored = append(*ignored, SchemaNote{Path: path, Reason: "ANNOTATION_NOT_APPLIED"})
	}
	if d.Type == "integer" && j.Type == "number" {
		*ignored = append(*ignored, SchemaNote{Path: path, Reason: "WIDER_TYPE"})
	}
	if len(d.Enum) > 0 && (len(j.Enum) == 0 || !sameEnum(d.Enum, j.Enum)) {
		*ignored = append(*ignored, SchemaNote{Path: path, Reason: "WIDER_ENUM"})
	}
	if !sameBound(d.Minimum, j.Minimum) || !sameBound(d.Maximum, j.Maximum) {
		*ignored = append(*ignored, SchemaNote{Path: path, Reason: "WIDER_BOUNDS"})
	}
	if d.Type == "object" && j.Type == "object" {
		enforced := map[string]bool{}
		for _, key := range j.Required {
			enforced[key] = true
		}
		for _, key := range normalizeRequired(d.Required) {
			if !enforced[key] {
				*notRequired = append(*notRequired, SchemaPath(childPath(parts, key)))
			}
		}
		for _, key := range sortedKeys(j.Properties) {
			property := j.Properties[key]
			declared, ok := d.Properties[key]
			if !ok {
				*ignored = append(*ignored, SchemaNote{Path: SchemaPath(childPath(parts, key)), Reason: "UNDECLARED_PROPERTY"})
				continue
			}
			declarationNotes(&declared, &property, childPath(parts, key), ignored, notRequired)
		}
	}
	if d.Items != nil && j.Items != nil {
		declarationNotes(d.Items, j.Items, childPath(parts, SchemaItemsSegment), ignored, notRequired)
	}
}

// SchemaRemovals 列出从 before 到 after 删掉的属性路径和枚举值，供显式收窄写入 retired。
// 类型改变的节点不继续展开；新增的约束（required、范围、新 enum）不记录。
func SchemaRemovals(before, after *Schema) SchemaRetired {
	var out SchemaRetired
	schemaRemovals(NormalizeSchema(before), NormalizeSchema(after), nil, &out)
	return out
}

func schemaRemovals(before, after *Schema, parts []string, out *SchemaRetired) {
	if before == nil || after == nil {
		return
	}
	path := SchemaPath(parts)
	if len(before.Enum) > 0 && len(after.Enum) > 0 {
		removed := []any{}
		for _, value := range before.Enum {
			if !enumContains(after.Enum, value) {
				removed = append(removed, value)
			}
		}
		if len(removed) > 0 {
			out.EnumValues = append(out.EnumValues, RetiredEnum{Path: path, Values: removed})
		}
	}
	if before.Type != after.Type {
		return
	}
	for _, key := range sortedKeys(before.Properties) {
		next := childPath(parts, key)
		property := before.Properties[key]
		replacement, ok := after.Properties[key]
		if !ok {
			out.Paths = append(out.Paths, SchemaPath(next))
			continue
		}
		schemaRemovals(&property, &replacement, next, out)
	}
	if before.Items != nil && after.Items != nil {
		schemaRemovals(before.Items, after.Items, childPath(parts, SchemaItemsSegment), out)
	}
}

// MergeRetired 累加新的退休项，并去掉 after 中重新声明的路径和枚举值（显式 replace 可以加回）。
func MergeRetired(previous *SchemaRetired, removed SchemaRetired, after *Schema) *SchemaRetired {
	out := &SchemaRetired{}
	paths := map[string]bool{}
	addPath := func(path string) {
		if !paths[path] && !schemaHasPath(after, path) {
			paths[path] = true
			out.Paths = append(out.Paths, path)
		}
	}
	enums := map[string][]any{}
	order := []string{}
	addEnum := func(path string, values []any) {
		for _, value := range values {
			if schemaPathAcceptsEnum(after, path, value) || enumContains(enums[path], value) {
				continue
			}
			if _, seen := enums[path]; !seen {
				order = append(order, path)
			}
			enums[path] = append(enums[path], value)
		}
	}
	for _, source := range []*SchemaRetired{previous, &removed} {
		if source == nil {
			continue
		}
		for _, path := range source.Paths {
			addPath(path)
		}
		for _, item := range source.EnumValues {
			addEnum(item.Path, item.Values)
		}
	}
	for _, path := range order {
		out.EnumValues = append(out.EnumValues, RetiredEnum{Path: path, Values: enums[path]})
	}
	sort.Strings(out.Paths)
	if len(out.Paths) == 0 && len(out.EnumValues) == 0 {
		return nil
	}
	return out
}

func schemaNode(s *Schema, path string) (*Schema, bool) {
	if path == "" {
		return s, s != nil
	}
	parts, err := fieldpath.Parse(path)
	if err != nil {
		return nil, false
	}
	current := s
	for _, part := range parts {
		if current == nil {
			return nil, false
		}
		if part == SchemaItemsSegment && current.Type == "array" {
			current = current.Items
			continue
		}
		next, ok := current.Properties[part]
		if !ok {
			return nil, false
		}
		current = &next
	}
	return current, current != nil
}

func schemaHasPath(s *Schema, path string) bool {
	_, ok := schemaNode(s, path)
	return ok
}

func schemaPathAcceptsEnum(s *Schema, path string, value any) bool {
	node, ok := schemaNode(s, path)
	return ok && len(node.Enum) > 0 && enumContains(node.Enum, value)
}
