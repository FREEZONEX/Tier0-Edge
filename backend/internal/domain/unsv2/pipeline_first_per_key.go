package unsv2

import (
	"encoding/json"
	"fmt"
	"strings"

	"backend/internal/domain/unsmeta"
)

// firstPerKeyGroup 从已筛选的 Record 基表选出每组第一行。显式主键收尾的
// 业务排序决定唯一首行，因此无需先按 ID 编号，再对业务排序和组内顺序分别编号。
func (c *pipelineCompiler) firstPerKeyGroup(p pipelinePlan, order []RecordOrder, stage map[string]json.RawMessage) (pipelinePlan, bool, error) {
	fields := firstPerKeyFields(p.schema, order, stage)
	if fields == nil {
		return p, false, nil
	}
	orders, err := c.sortTerms("record:b", p.schema, order)
	if err != nil {
		return p, true, err
	}
	if c.stages >= dataPipelineTotalStages {
		return p, true, pipelineError("at most 64 pipeline stages including nested branches")
	}
	key, err := c.expression(fields["_id"], "record:b", p.schema, 0)
	if err != nil {
		return p, true, err
	}
	columns := []string{"COALESCE(" + key.sql + ",'null'::jsonb) AS group_key"}
	outputs := []string{"'_id'", "w.group_key"}
	schema := &unsmeta.Schema{Type: "object", AdditionalProperties: pipelineClosedObject(), Properties: map[string]unsmeta.Schema{"_id": *key.schema}}
	for _, name := range pipelineKeys(fields) {
		if name == "_id" {
			continue
		}
		if err := pipelineTopKey(name); err != nil {
			return p, true, err
		}
		value, err := c.expression(fields[name], "record:b", p.schema, 0)
		if err != nil {
			return p, true, err
		}
		parts, _ := pipelinePath(name)
		column := fmt.Sprintf("value%d", len(columns))
		columns = append(columns, "COALESCE("+value.sql+",'null'::jsonb) AS "+column)
		outputs = append(outputs, pipelineLiteral(parts[0]), "w."+column)
		schema.Properties[parts[0]] = *pipelineClone(value.schema)
	}
	// 先从窄列中选首行，随后按普通 $group 的分组键顺序生成文档与序号。
	winners := "SELECT DISTINCT ON (group_key) " + strings.Join(columns, ",") + p.baseFrom +
		" ORDER BY group_key," + strings.Join(orders, ",")
	p.sql = "SELECT jsonb_build_object(" + strings.Join(outputs, ",") +
		") AS doc,row_number() OVER (ORDER BY w.group_key::text) AS ord FROM (" + winners + ") w"
	p.schema = schema
	return p, true, nil
}

func firstPerKeyFields(schema *unsmeta.Schema, order []RecordOrder, stage map[string]json.RawMessage) map[string]string {
	if len(order) < 2 || order[len(order)-1].Field != "_id" || len(stage) != 1 || stage["$group"] == nil {
		return nil
	}
	for _, term := range order {
		if !firstPerKeyField(schema, term.Field) {
			return nil
		}
	}
	var group map[string]json.RawMessage
	if json.Unmarshal(stage["$group"], &group) != nil || len(group) < 2 || len(group) > 33 || group["_id"] == nil {
		return nil
	}
	fields := make(map[string]string, len(group))
	for name, raw := range group {
		if name != "_id" {
			var first map[string]json.RawMessage
			if json.Unmarshal(raw, &first) != nil || len(first) != 1 || first["$first"] == nil {
				return nil
			}
			raw = first["$first"]
		}
		var reference string
		if json.Unmarshal(raw, &reference) != nil {
			return nil
		}
		field, ok := strings.CutPrefix(reference, "$")
		if !ok || strings.HasPrefix(field, "$") || !firstPerKeyField(schema, field) {
			return nil
		}
		fields[name] = reference
	}
	return fields
}

func firstPerKeyField(schema *unsmeta.Schema, path string) bool {
	parts, err := pipelinePath(path)
	if err != nil || len(parts) != 1 || parts[0] == "_meta" {
		return false
	}
	field, ok := unsmeta.SchemaField(schema, parts)
	if !ok {
		return false
	}
	switch field.Type {
	case "string", "number", "integer", "boolean":
		return true
	default:
		return false
	}
}
