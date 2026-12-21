package unsv2

import (
	"encoding/json"
	"fmt"
	"strings"

	"backend/internal/domain/unsmeta"
)

type pipelineUnion struct {
	CollectionID string                       `json:"collectionId"`
	Pipeline     []map[string]json.RawMessage `json:"pipeline,omitempty"`
}

func pipelineUnionSchema(left, right *unsmeta.Schema) (*unsmeta.Schema, error) {
	return pipelineUnionSchemaFor(left, right, "$unionWith")
}

// 合并后的字段仍须具备确定类型；不同类型的同名字段应先显式投影转换。
func pipelineUnionSchemaFor(left, right *unsmeta.Schema, operator string) (*unsmeta.Schema, error) {
	if left == nil || right == nil {
		return nil, pipelineError(operator + " requires typed fields")
	}
	if left.Type == "null" {
		return pipelineClone(right), nil
	}
	if right.Type == "null" {
		return pipelineClone(left), nil
	}
	if relationalNumeric(left.Type) && relationalNumeric(right.Type) && left.Type != right.Type {
		return &unsmeta.Schema{Type: "number"}, nil
	}
	if left.Type != right.Type {
		return nil, pipelineError(operator + " fields must have compatible types; project branches before combining")
	}
	result := &unsmeta.Schema{Type: left.Type}
	if left.Format == right.Format {
		result.Format = left.Format
	}
	switch left.Type {
	case "object":
		if left.AdditionalProperties != nil && !*left.AdditionalProperties && right.AdditionalProperties != nil && !*right.AdditionalProperties {
			result.AdditionalProperties = pipelineClosedObject()
		}
		result.Properties = make(map[string]unsmeta.Schema, len(left.Properties)+len(right.Properties))
		for key, field := range left.Properties {
			result.Properties[key] = *pipelineClone(&field)
		}
		for key, field := range right.Properties {
			if previous, ok := result.Properties[key]; ok {
				merged, err := pipelineUnionSchemaFor(&previous, &field, operator)
				if err != nil {
					return nil, err
				}
				result.Properties[key] = *merged
			} else {
				result.Properties[key] = *pipelineClone(&field)
			}
		}
	case "array":
		item, err := pipelineUnionSchemaFor(left.Items, right.Items, operator)
		if err != nil {
			return nil, err
		}
		result.Items = item
	}
	return result, nil
}

func (c *pipelineCompiler) union(p pipelinePlan, x pipelineUnion, depth int) (pipelinePlan, error) {
	if !unsmeta.ValidID(x.CollectionID) {
		return p, pipelineError("$unionWith requires a valid collectionId")
	}
	// 每个分支通过已有数据源入口独立校验集合读取权限，并共用查询事务与预算。
	branch, err := c.source("records", x.CollectionID, "")
	if err != nil {
		return p, err
	}
	branch, err = c.compile(branch, x.Pipeline, depth+1)
	if err != nil {
		return p, err
	}
	schema, err := pipelineUnionSchema(p.schema, branch.schema)
	if err != nil {
		return p, err
	}
	// 使用原生 UNION ALL 保留重复项；后续分组、排序和分页均作用于完整合并结果。
	return pipelinePlan{schema: schema, args: append(p.args, branch.args...), sql: "SELECT u.doc,row_number() OVER (ORDER BY u.branch,u.ord) AS ord FROM (SELECT l.doc,l.ord,0 AS branch FROM (" + p.sql +
		") l UNION ALL SELECT r.doc,r.ord,1 AS branch FROM (" + branch.sql + ") r) u"}, nil
}

const maxSharedPipelineBranches = 4

// branch gives each validated pipeline the same authorized, ordered input.
func (c *pipelineCompiler) branch(p pipelinePlan, pipelines [][]map[string]json.RawMessage, depth int) (pipelinePlan, error) {
	if c.inLookup {
		return p, pipelineError("$branch is not supported inside $lookup pipelines")
	}
	if len(pipelines) < 2 || len(pipelines) > maxSharedPipelineBranches {
		return p, pipelineError(fmt.Sprintf("$branch requires 2 to %d pipelines", maxSharedPipelineBranches))
	}
	input := fmt.Sprintf("branch_input_%d", c.stages)
	source := pipelinePlan{sql: "SELECT doc,ord FROM " + input, schema: p.schema}
	args := append([]any{}, p.args...)
	branches := make([]string, 0, len(pipelines))
	var schema *unsmeta.Schema
	for index, stages := range pipelines {
		if len(stages) == 0 {
			return p, pipelineError("$branch requires nonempty pipelines")
		}
		branch, err := c.compile(source, stages, depth+1)
		if err != nil {
			return p, err
		}
		if schema == nil {
			schema = branch.schema
		} else {
			schema, err = pipelineUnionSchemaFor(schema, branch.schema, "$branch")
			if err != nil {
				return p, err
			}
		}
		branches = append(branches, fmt.Sprintf("SELECT b.doc,b.ord,%d AS branch FROM (%s) b", index, branch.sql))
		args = append(args, branch.args...)
	}
	if rollup, ok := compileDistinctBranchRollup(p, pipelines, input, schema); ok {
		return rollup, nil
	}
	return pipelinePlan{
		sql: "WITH " + input + " AS MATERIALIZED (" + p.sql + ") SELECT u.doc,row_number() OVER (ORDER BY u.branch,u.ord) AS ord FROM (" +
			strings.Join(branches, " UNION ALL ") + ") u",
		args:   args,
		schema: schema,
	}, nil
}
