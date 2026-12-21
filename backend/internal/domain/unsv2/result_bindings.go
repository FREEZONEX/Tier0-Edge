package unsv2

import (
	"encoding/json"
	"strconv"
	"strings"
	"time"

	"backend/internal/domain/unsmeta"
)

func bindingPath(path string) ([]string, bool) {
	parts, err := unsmeta.ParseFieldPath(path)
	if err != nil || len(parts) < 2 || parts[0] != "data" {
		return nil, false
	}
	return parts[1:], true
}

func bindingIndex(path, kind string, size int) (int, bool) {
	parts := strings.Split(path, ".")
	if len(parts) != 3 || parts[0] != kind || parts[2] != "value" {
		return 0, false
	}
	i, err := strconv.Atoi(parts[1])
	return i, err == nil && i >= 0 && i < size && strconv.Itoa(i) == parts[1]
}

func validateBindings(c Change) error {
	seen := map[string][]string{}
	jsonTargets := newJSONStringBindings(c.Data)
	for _, b := range c.Bindings {
		if err := validateBindingFormat(b); err != nil {
			return err
		}
		if !unsmeta.ValidID(b.Ref) {
			return invalid("bindings", "valid refs and distinct target paths required")
		}
		for _, prior := range seen[b.Path] {
			if prior == "" || b.JSONPath == "" || prior == b.JSONPath {
				return invalid("bindings", "valid refs and distinct target paths required")
			}
		}
		seen[b.Path] = append(seen[b.Path], b.JSONPath)
		_, data := bindingPath(b.Path)
		if b.JSONPath != "" {
			if !data || !contains([]string{"record.create", "record.replace", "sample.append"}, c.Action) {
				return invalid("bindings/jsonPath", "JSON string bindings require a data field")
			}
			if err := jsonTargets.bind(b.Path, b.JSONPath, nil, false); err != nil {
				return err
			}
		}
		_, operation := bindingIndex(b.Path, "operations", len(c.Operations))
		_, condition := bindingIndex(b.Path, "conditions", len(c.Conditions))
		filter := strings.HasPrefix(b.Path, "filter/")
		update := strings.HasPrefix(b.Path, "update/")
		if update {
			if _, err := bindUpdateValue(c.Update, b.Path, nil, false); err != nil {
				return err
			}
		}
		if filter {
			if _, err := bindFilterValue(c.Filter, b.Path, nil, false); err != nil {
				return err
			}
		}
		target := b.Path == "id" && contains([]string{"record.update", "record.modify", "record.replace", "record.delete", "record.read", "record.check"}, c.Action)
		if target && (c.ID.ID != "" || c.ID.Ref != "") {
			return invalid("id", "omit id when a binding supplies the target")
		}
		if !(target || update && c.Action == "record.update" || filter && contains([]string{"record.check", "record.read", "record.update", "record.modify", "record.replace", "record.delete"}, c.Action) || data && contains([]string{"record.create", "record.replace", "sample.append"}, c.Action) || operation && (c.Action == "record.modify" || c.Action == "record.update") || condition && (c.Action == "record.check" || (c.Action == "record.modify" || c.Action == "record.update"))) {
			return invalid("bindings/path", "target must be a data field, field-operation value or existing filter scalar")
		}
		_, resultData := bindingPath(b.ResultPath)
		_, queryField, query := queryResultPath(b.ResultPath)
		if target && (!query || queryField != "id") {
			return invalid("bindings/resultPath", "dynamic target requires query.records.N.id")
		}
		if !query && b.ResultPath != "query.total" && !resultData && !contains([]string{"id", "revision", "collectionId", "transactionTime"}, b.ResultPath) {
			return invalid("bindings/resultPath", "result identity, revision or record.read data field required")
		}
	}
	return nil
}

func validateBindingFormat(binding ResultBinding) error {
	if binding.Format != "" && (binding.Format != "iso8601" || binding.ResultPath != "transactionTime") {
		return invalid("bindings/format", "iso8601 is supported only for transactionTime")
	}
	return nil
}

// Read/query data is available only after its Collection permission check.
// Bindings never resolve arbitrary database objects or permission fields.
func resolveBindings(c Change, results map[string]Result) (Change, error) {
	if len(c.Bindings) == 0 {
		return c, nil
	}
	c.Operations = append([]FieldOperation(nil), c.Operations...)
	c.Conditions = append([]RecordFilter(nil), c.Conditions...)
	var jsonTargets *jsonStringBindings
	flushJSON := func() error {
		if jsonTargets == nil {
			return nil
		}
		var err error
		c.Data, err = jsonTargets.marshal()
		jsonTargets = nil
		return err
	}
	for i, binding := range c.Bindings {
		if err := validateBindingFormat(binding); err != nil {
			return c, err
		}
		fail := func(message string) (Change, error) { return c, invalid("bindings/"+strconv.Itoa(i), message) }
		result, ok := results[binding.Ref]
		if !ok {
			return fail("result dependency has not completed")
		}
		var value any
		path := binding.ResultPath
		source := result
		if n, field, query := queryResultPath(path); query {
			if result.Action != "record.query" || result.Query == nil || n >= len(result.Query.Records) {
				return fail("query result index is absent; assert count or select an existing result")
			}
			row := result.Query.Records[n]
			source = Result{Action: "record.read", ID: row.ID, CollectionID: row.CollectionID, Revision: row.Revision, Data: row.Data}
			path = field
		}
		switch path {
		case "transactionTime":
			if source.TransactionTime == nil || source.Error != nil ||
				!(source.Action == "record.check" && source.Status == "checked" || source.Action == "record.read" && source.Status == "read") {
				return fail("transactionTime requires a successful record.check or record.read")
			}
			value = *source.TransactionTime
			if binding.Format == "iso8601" {
				// 仅转换同一数据库事务时间的表示形式，不引入额外时钟。
				value = time.UnixMilli(*source.TransactionTime).UTC().Format("2006-01-02T15:04:05.000Z")
			}
		case "query.total":
			if result.Query == nil || result.Action != "record.query" {
				return fail("query.total requires a completed query")
			}
			value = result.Query.Total
		case "id":
			value = source.ID
		case "collectionId":
			if source.CollectionID == "" {
				return fail("result has no Collection identity")
			}
			value = source.CollectionID
		case "revision":
			if source.Revision <= 0 {
				return fail("result has no revision")
			}
			value = source.Revision
		default:
			if source.Action != "record.read" || decodeNumberJSON(source.Data, &value) != nil {
				return fail("data binding requires a completed record.read")
			}
			parts, _ := bindingPath(path)
			for _, part := range parts {
				object, ok := value.(map[string]any)
				if !ok {
					return fail("result field is not an object")
				}
				value, ok = object[part]
				if !ok {
					return fail("result field does not exist")
				}
			}
		}
		raw, err := json.Marshal(value)
		if err != nil {
			return c, err
		}
		if binding.JSONPath != "" {
			if !contains([]string{"record.create", "record.replace", "sample.append"}, c.Action) {
				return fail("JSON string bindings require a data field")
			}
			if jsonTargets == nil {
				jsonTargets = newJSONStringBindings(c.Data)
			}
			err = jsonTargets.bind(binding.Path, binding.JSONPath, value, true)
			if err != nil {
				return c, err
			}
			continue
		}
		if err := flushJSON(); err != nil {
			return c, err
		}
		if binding.Path == "id" {
			c.ID, err = validateDynamicTarget(c, result, path, value)
			if err != nil {
				return c, err
			}
		} else if n, ok := bindingIndex(binding.Path, "operations", len(c.Operations)); ok {
			c.Operations[n].Value = raw
		} else if n, ok := bindingIndex(binding.Path, "conditions", len(c.Conditions)); ok {
			c.Conditions[n].Value = raw
		} else if strings.HasPrefix(binding.Path, "update/") {
			c.Update, err = bindUpdateValue(c.Update, binding.Path, value, true)
			if err != nil {
				return c, err
			}
		} else if strings.HasPrefix(binding.Path, "filter/") {
			c.Filter, err = bindFilterValue(c.Filter, binding.Path, value, true)
			if err != nil {
				return c, err
			}
		} else {
			parts, _ := bindingPath(binding.Path)
			var data map[string]any
			if decodeNumberJSON(c.Data, &data) != nil || data == nil {
				return fail("data binding target must be an object")
			}
			parent := data
			for _, part := range parts[:len(parts)-1] {
				next, ok := parent[part].(map[string]any)
				if !ok {
					return fail("data binding parent must be an existing object")
				}
				parent = next
			}
			// Decode a fresh value for each binding: callers cannot alias or mutate
			// the immutable snapshot returned by a previous read operation.
			if err := decodeNumberJSON(raw, &value); err != nil {
				return c, err
			}
			parent[parts[len(parts)-1]] = value
			c.Data, err = json.Marshal(data)
			if err != nil {
				return c, err
			}
		}
	}
	if err := flushJSON(); err != nil {
		return c, err
	}
	return c, nil
}

// 仅替换序列化 JSON 内已存在的标量；不新增键、不解析表达式，也不修改权限或查询条件。
func bindJSONStringData(raw json.RawMessage, path, pointer string, value any, write bool) (json.RawMessage, error) {
	batch := newJSONStringBindings(raw)
	if err := batch.bind(path, pointer, value, write); err != nil {
		return nil, err
	}
	if !write {
		return raw, nil
	}
	return batch.marshal()
}

// 同一连续绑定组内，每个 JSON 字符串只解析及序列化一次；普通字段绑定前刷新以保留执行顺序。
type jsonStringTarget struct {
	parent map[string]any
	key    string
	root   map[string]any
}
type jsonStringBindings struct {
	raw     json.RawMessage
	data    map[string]any
	targets map[string]jsonStringTarget
}

func newJSONStringBindings(raw json.RawMessage) *jsonStringBindings {
	return &jsonStringBindings{raw: raw, targets: map[string]jsonStringTarget{}}
}
func (b *jsonStringBindings) bind(path, pointer string, value any, write bool) error {
	fail := func() error {
		return invalid("bindings/jsonPath", "target must be an existing scalar inside a JSON object string")
	}
	parts, ok := bindingPath(path)
	if !ok || !strings.HasPrefix(pointer, "/") {
		return fail()
	}
	if b.data == nil && (decodeNumberJSON(b.raw, &b.data) != nil || b.data == nil) {
		return fail()
	}
	target, found := b.targets[path]
	if !found {
		parent := b.data
		for _, part := range parts[:len(parts)-1] {
			child, ok := parent[part].(map[string]any)
			if !ok {
				return fail()
			}
			parent = child
		}
		key := parts[len(parts)-1]
		text, ok := parent[key].(string)
		if !ok {
			return fail()
		}
		var root map[string]any
		if decodeNumberJSON(json.RawMessage(text), &root) != nil || root == nil {
			return fail()
		}
		target = jsonStringTarget{parent: parent, key: key, root: root}
		b.targets[path] = target
	}
	if err := bindFilterObject(target.root, "filter"+pointer, value, write); err != nil {
		return fail()
	}
	return nil
}
func (b *jsonStringBindings) marshal() (json.RawMessage, error) {
	for _, target := range b.targets {
		raw, err := json.Marshal(target.root)
		if err != nil {
			return nil, err
		}
		target.parent[target.key] = string(raw)
	}
	return json.Marshal(b.data)
}

// 更新绑定仅替换现有标量占位值，不允许注入运算符、新字段或子树。
func bindUpdateValue(raw json.RawMessage, path string, value any, write bool) (json.RawMessage, error) {
	parts := strings.Split(path, "/")
	if len(parts) != 3 || parts[0] != "update" || (parts[1] != "$set" && parts[1] != "$setOnInsert") || parts[2] == "" {
		return nil, invalid("bindings/path", "update binding requires update/$set/field or update/$setOnInsert/field")
	}
	bound, err := bindFilterValue(raw, "filter/"+strings.TrimPrefix(path, "update/"), value, write)
	if err != nil {
		return nil, invalid("bindings/path", "update binding requires an existing scalar placeholder and scalar result")
	}
	return bound, nil
}

// Mongo field names contain dots, so predicate bindings use JSON Pointer
// segments (filter/data.available/$gte), not the data-field dot notation.
// Only existing scalar placeholders can change; no binding can inject an
// operator, new field, or predicate subtree.
func bindFilterValue(raw json.RawMessage, path string, value any, write bool) (json.RawMessage, error) {
	var root map[string]any
	if decodeNumberJSON(raw, &root) != nil || root == nil {
		return nil, invalid("bindings/path", "filter binding must address an existing scalar using filter/ JSON Pointer segments")
	}
	if err := bindFilterObject(root, path, value, write); err != nil {
		return nil, err
	}
	return json.Marshal(root)
}

// 只改动现有标量，复用相同的转义、深度及数组索引校验。
func bindFilterObject(root map[string]any, path string, value any, write bool) error {
	fail := func() error {
		return invalid("bindings/path", "filter binding must address an existing scalar using filter/ JSON Pointer segments")
	}
	if !strings.HasPrefix(path, "filter/") || root == nil {
		return fail()
	}
	parts := strings.Split(strings.TrimPrefix(path, "filter/"), "/")
	if len(parts) > 24 {
		return fail()
	}
	var current any = root
	for i, encoded := range parts {
		key := strings.ReplaceAll(strings.ReplaceAll(encoded, "~1", "/"), "~0", "~")
		if strings.ReplaceAll(strings.ReplaceAll(key, "~", "~0"), "/", "~1") != encoded {
			return fail()
		}
		var child any
		var set func(any)
		switch container := current.(type) {
		case map[string]any:
			var ok bool
			child, ok = container[key]
			if !ok {
				return fail()
			}
			set = func(v any) { container[key] = v }
		case []any:
			n, err := strconv.Atoi(key)
			if err != nil || n < 0 || n >= len(container) || strconv.Itoa(n) != key {
				return fail()
			}
			child = container[n]
			set = func(v any) { container[n] = v }
		default:
			return fail()
		}
		if i == len(parts)-1 {
			switch child.(type) {
			case map[string]any, []any:
				return fail()
			}
			if write {
				switch value.(type) {
				case map[string]any, []any:
					return fail()
				}
				set(value)
			}
		}
		current = child
	}
	return nil
}
