package unsv2

import (
	"context"
	"encoding/json"
	"fmt"
	"strings"

	"backend/internal/contextx"
)

type recordJSONResultKey struct{}

// WithRecordJSONResponse is for local HTTP callers that serialize the result
// directly. MCP responses retain their decoded representation and policies.
func WithRecordJSONResponse(ctx context.Context) context.Context {
	if actor, _ := contextx.SubjectFrom(ctx); actor.MCPRestricted || actor.AuthType == "mcpOAuth" {
		return ctx
	}
	return context.WithValue(ctx, recordJSONResultKey{}, true)
}

func useRawAggregateResult(ctx context.Context, request novaRecordRequest) bool {
	enabled, _ := ctx.Value(recordJSONResultKey{}).(bool)
	if !enabled || len(request.Projection) != 0 || request.Count != nil {
		return false
	}
	for _, stage := range request.Pipeline {
		if _, ok := stage["$count"]; ok {
			return false
		}
	}
	return true
}

// boundedRecordPrefix delays documents and ordinals until after a stable,
// explicitly bounded physical Record sort.
func (c *pipelineCompiler) boundedRecordPrefix(p pipelinePlan, stages []map[string]json.RawMessage) (pipelinePlan, []map[string]json.RawMessage, error) {
	if len(stages) < 3 || len(stages) > 32 || len(stages[0]) != 1 {
		return p, stages, nil
	}
	sortIndex := 0
	if stages[0]["$match"] != nil {
		sortIndex = 1
	}
	if len(stages) < sortIndex+3 || len(stages[sortIndex]) != 1 {
		return p, stages, nil
	}
	var order []RecordOrder
	if Decode(stages[sortIndex]["$sort"], &order) != nil || len(order) == 0 || order[len(order)-1].Field != "_id" {
		return p, stages, nil
	}
	for _, term := range order[:len(order)-1] {
		path, err := pipelinePath(term.Field)
		if err != nil || path[0] == "_meta" || path[0] == "_id" {
			return p, stages, nil
		}
	}
	limitIndex, offset := sortIndex+1, 0
	if len(stages[limitIndex]) == 1 && stages[limitIndex]["$skip"] != nil {
		var ok bool
		offset, ok = recordPageBound(stages[limitIndex]["$skip"])
		if !ok {
			return p, stages, nil
		}
		limitIndex++
	}
	if len(stages) < limitIndex+2 || len(stages[limitIndex]) != 1 {
		return p, stages, nil
	}
	limit, ok := recordPageBound(stages[limitIndex]["$limit"])
	if !ok || limit == 0 {
		return p, stages, nil
	}
	suffix := stages[limitIndex+1:]
	if len(suffix[0]) != 1 || (suffix[0]["$project"] == nil && suffix[0]["$lookup"] == nil) {
		return p, stages, nil
	}

	p, direct, err := c.simple(p, "records", stages[:sortIndex+1])
	if err != nil || !direct {
		return p, stages, err
	}
	c.stages += limitIndex - sortIndex
	keys := recordPageKeys(p.seek)
	window := "SELECT " + keys.columns + p.from + p.order + " LIMIT ? OFFSET ?"
	ranked := "SELECT page_keys.collection_id,page_keys.id,row_number() OVER (" +
		keys.order + ") AS ord FROM (" + window + ") page_keys"
	p.sql = "SELECT page_doc.doc,page_keys.ord" + recordPageDocuments(ranked)
	p.args = append(p.args, limit, offset)
	p.base, p.direct = false, false
	return p, suffix, nil
}

type recordPageKeyColumns struct {
	columns string
	order   string
	seek    []pipelineSeekTerm
}

func recordPageKeys(terms []pipelineSeekTerm) recordPageKeyColumns {
	columns := []string{"b.collection_id", "b.id"}
	order := make([]string, 0, len(terms))
	seek := append([]pipelineSeekTerm(nil), terms...)
	for i, term := range terms {
		key := "id"
		if term.sql != "b.id" {
			key = fmt.Sprintf("sort_key_%d", i)
			columns = append(columns, term.sql+" AS "+key)
		}
		seek[i].sql = "page_keys." + key
		order = append(order, term.orderSQL(seek[i].sql))
	}
	return recordPageKeyColumns{columns: strings.Join(columns, ","), order: " ORDER BY " + strings.Join(order, ","), seek: seek}
}

// The correlated point read uses the same statement snapshot as the key
// window, keyed by both collection and Record ID.
func recordPageDocuments(window string) string {
	return " FROM (" + window + ") page_keys CROSS JOIN LATERAL (SELECT " + DataDocumentSQL("records", "b") +
		" AS doc FROM public.uns_record b WHERE b.collection_id=page_keys.collection_id AND b.id=page_keys.id" +
		" AND b.deleted_at IS NULL LIMIT 1) page_doc"
}

func recordPageBound(raw json.RawMessage) (int, bool) {
	value, err := pipelineDecode(raw)
	if err != nil {
		return 0, false
	}
	bound, err := pipelineInteger(value)
	return bound, err == nil
}

func projectedFindPage(keys recordPageKeyColumns, from, order string) string {
	window := "SELECT " + keys.columns + from + order + " LIMIT ?"
	// jsonb_each distinguishes absent keys from explicit JSON null. The full
	// document byte count keeps the original lookahead-inclusive scan budget.
	projected := "CASE WHEN jsonb_typeof(page_doc.doc)='object' THEN " +
		"(SELECT COALESCE(jsonb_object_agg(f.key,f.value),'{}'::jsonb) FROM jsonb_each(page_doc.doc) f WHERE f.key IN ?) " +
		"ELSE page_doc.doc END"
	return "SELECT " + projected + " AS doc," + pipelineSeekColumns(keys.seek) +
		" AS seek,octet_length(page_doc.doc::text) AS original_bytes" + recordPageDocuments(window) + keys.order
}
