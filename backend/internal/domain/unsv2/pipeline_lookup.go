package unsv2

import (
	"encoding/json"
	"fmt"
	"strings"

	"backend/internal/domain/unsmeta"
	"backend/internal/repo"
)

const (
	lookupByteBudget        = 8 << 20
	maxLookupOuterRows      = 1000
	maxLookupInputRows      = 10000
	maxLookupOutputRows     = 200
	maxLookupVariables      = 16
	maxLookupVariableLength = 64
)

func (c *pipelineCompiler) lookupIndexReady(collectionID, kind, field string) (bool, error) {
	// Builtin indexes have collection_id first. Only their actual leading
	// second column qualifies; an index containing the field later does not.
	column := ""
	if kind == "records" && field == "_id" {
		column = "id"
	}
	if kind == "samples" && field == "_meta.recordId" {
		column = "record_id"
	}
	if column != "" {
		table := "public.uns_record"
		if kind == "samples" {
			table = "public.uns_sample"
		}
		var ready bool
		err := repo.GetUnsConn(c.ctx).Raw(`SELECT EXISTS(SELECT 1 FROM pg_index i JOIN pg_class ic ON ic.oid=i.indexrelid JOIN pg_am am ON am.oid=ic.relam JOIN pg_attribute a ON a.attrelid=i.indrelid AND a.attnum=i.indkey[0] JOIN pg_attribute b ON b.attrelid=i.indrelid AND b.attnum=i.indkey[1] WHERE i.indrelid=to_regclass(?) AND am.amname='btree' AND a.attname='collection_id' AND b.attname=? AND i.indisvalid AND i.indisready AND i.indpred IS NULL)`, table, column).Scan(&ready).Error
		if err != nil || ready {
			return ready, err
		}
	}
	return unsmeta.ReadyQueryIndex(c.ctx, collectionID, kind, field)
}

func lookupGuard(condition, reason, count string) string {
	// The cast is evaluated only on the rejected runtime branch. A stable
	// marker is translated to a public budget fault without leaking SQL.
	return "(CASE WHEN " + condition + " THEN (" + pipelineLiteral("lookup budget exceeded: "+reason+": ") + "||(" + count + ")::text)::bigint ELSE 1 END)=1"
}

func (c *pipelineCompiler) compileLookup(p pipelinePlan, x pipelineLookup, depth int) (pipelinePlan, error) {
	if x.Kind == "" {
		x.Kind = "records"
	}
	if x.Result != "" && (x.Result != "exists" || x.Kind != "records") {
		return p, pipelineError("$lookup result must be exists and is only supported for records")
	}
	if err := validatePipelineRecordScope(x.Kind, x.RecordID, "pipeline.$lookup.recordId"); err != nil {
		return p, err
	}
	if err := pipelineTopKey(x.As); err != nil {
		return p, err
	}
	decodedAs, _ := pipelinePath(x.As)
	x.As = decodedAs[0]
	stage := fmt.Sprintf("lookup_%d", c.stages)
	outer := stage + "_outer"
	if len(x.Let) > maxLookupVariables {
		return p, pipelineError("lookup let supports at most 16 variables")
	}
	bindings := make(map[string]pipelineExpr, len(c.variables)+len(x.Let))
	for name, expression := range c.variables {
		bindings[name] = expression
	}
	for _, name := range pipelineKeys(x.Let) {
		if !validLookupVariable(name) {
			return p, pipelineError("lookup variable names require a lowercase ASCII letter followed by letters, digits or underscores, at most 64 characters")
		}
		value, err := pipelineDecode(x.Let[name])
		if err != nil {
			return p, err
		}
		// 绑定表达式在父作用域编译；同层声明不能引用彼此，嵌套层可遮蔽父变量。
		binding, err := c.expression(value, outer+".doc", p.schema, 0)
		if err != nil {
			return p, err
		}
		bindings[name] = binding
	}
	local, err := c.field(outer+".doc", x.LocalField, p.schema)
	if err != nil {
		return p, err
	}
	foreign, err := c.source(x.Kind, x.CollectionID, x.RecordID)
	if err != nil {
		return p, err
	}
	f, err := c.field("base:b", x.ForeignField, foreign.schema)
	if err != nil {
		return p, err
	}
	if f.schema.Type != local.schema.Type && !(relationalNumeric(f.schema.Type) && relationalNumeric(local.schema.Type)) || f.schema.Type == "object" || f.schema.Type == "array" {
		return p, pipelineError("lookup fields must have matching scalar types")
	}
	ready, err := c.lookupIndexReady(x.CollectionID, x.Kind, x.ForeignField)
	if err != nil {
		return p, err
	}
	rawJSON := false
	if !ready && f.native == "" && x.Kind == "records" {
		rawJSON, err = unsmeta.ReadyLeadingUniqueQueryIndex(c.ctx, x.CollectionID, x.Kind, x.ForeignField)
		if err != nil {
			return p, err
		}
		ready = rawJSON
	}
	if !ready && x.Kind == "records" {
		if unsmeta.AutoIndexModeOf(c.ctx) == unsmeta.AutoIndexModeOff {
			return p, &Fault{Code: "LOOKUP_INDEX_REQUIRED", Message: "Lookup foreignField requires a ready leading B-tree query index", Path: "pipeline.$lookup.foreignField", Repair: "Configure collection.indexes with foreignField first and wait for indexStatus.state=ready"}
		}
		var rows int64
		if err := repo.GetUnsConn(c.ctx).Raw("SELECT count(*) FROM (SELECT 1 FROM public.uns_record WHERE collection_id=? AND deleted_at IS NULL LIMIT 10001) r", x.CollectionID).Scan(&rows).Error; err != nil {
			return p, err
		}
		outlook, err := unsmeta.LookupIndexOutlook(captureRoot(c.ctx), x.CollectionID, x.ForeignField, rows)
		if err != nil {
			return p, err
		}
		if outlook != unsmeta.LookupIndexNone {
			return p, &Fault{Code: "INDEX_PREPARING", Message: "An index for this lookup is being prepared; retry shortly", Retryable: true}
		}
		if x.Result == "exists" {
			return p, &Fault{Code: "LOOKUP_INDEX_REQUIRED", Message: "Lookup foreignField requires a ready leading B-tree query index", Path: "pipeline.$lookup.foreignField", Repair: "Configure collection.indexes with foreignField first and wait for indexStatus.state=ready"}
		}
	}

	foreignKey, localKey := "COALESCE("+f.sql+",'null'::jsonb)", local.sql
	if rawJSON {
		foreignKey = f.sql
	}
	if f.native != "" {
		foreignKey, localKey = f.native, pipelineScalar(local)
	}
	comparison := foreignKey + " = " + localKey
	if f.temporal {
		comparison = "(" + f.native + ">=to_timestamp((" + localKey + ")::numeric/1000) AND " + f.native + "<to_timestamp(((" + localKey + ")::numeric+1)/1000))"
	}
	if x.Result == "exists" {
		where := lookupSourceWhere(x, " AND b.deleted_at IS NULL", comparison, local.sql)
		return c.compileExplicitLookupExists(p, foreign, x, depth, outer, where, bindings, rawJSON)
	}
	if x.Kind == "records" && ready && f.native == "b.id" && len(bindings) == 0 {
		where := lookupSourceWhere(x, " AND b.deleted_at IS NULL", comparison, local.sql)
		narrow, handled, err := c.compileGuardedIdentityLookup(p, foreign, x, depth, stage, outer, where)
		if handled || err != nil {
			return narrow, err
		}
	}
	if x.Kind == "records" && !f.temporal && len(bindings) == 0 {
		if matches, group := lookupGroup(x.Pipeline, x.ForeignField); group != nil {
			if f.native == "" {
				localKey = "NULLIF(" + localKey + ",'null'::jsonb)"
			}
			return c.compileLookupGroup(p, foreign, x, matches, group, depth, stage, outer, foreignKey, localKey)
		}
	}
	table, order, active := "public.uns_record", "b.id", " AND b.deleted_at IS NULL"
	if x.Kind == "samples" {
		table, order, active = "public.uns_sample", "b.time,b.record_id", " AND b.record_id="+pipelineLiteral(x.RecordID)
	}
	// Bound indexed matches before constructing documents, numbering rows or
	// executing nested aggregation. LIMIT is a probe: exceeding it fails, it
	// never supplies a silently truncated result to an aggregate.
	candidates := stage + "_candidates"
	cost := stage + "_cost"
	inputGuard := lookupGuard(cost+".n>"+fmt.Sprint(maxLookupInputRows)+" OR "+cost+".bytes>"+outer+".budget", "foreign input", cost+".n")
	// Keep candidate costs outside the nested pipeline. A constant-false match
	// can optimize that pipeline away, so a WHERE guard inside its source is
	// insufficient. The final lateral CASE consumes cost before referencing any
	// nested result; both consumers reuse this one materialized candidate set.
	foreignCTEs := candidates + " AS MATERIALIZED (SELECT b.* FROM " + table + " b WHERE " + lookupSourceWhere(x, active, comparison, local.sql) + " LIMIT " + fmt.Sprint(maxLookupInputRows+1) + "), " + cost + " AS MATERIALIZED (SELECT count(*) AS n,COALESCE(sum(octet_length((" + DataDocumentSQL(x.Kind, "b") + ")::text)),0) AS bytes FROM " + candidates + " b)"
	parentVariables, parentInLookup := c.variables, c.inLookup
	c.variables, c.inLookup = bindings, true
	defer func() { c.variables, c.inLookup = parentVariables, parentInLookup }()
	stages := x.Pipeline
	from := " FROM " + candidates + " b"
	foreign.args = nil
	if x.Kind == "records" && depth+1 <= 4 && len(stages) > 0 && len(stages) <= dataPipelineBranchStages &&
		len(stages[0]) == 1 && stages[0]["$match"] != nil {
		value, _ := pipelineDecode(stages[0]["$match"])
		if match, ok := value.(map[string]any); ok && canLowerOrderedLookupMatch(match, bindings) {
			predicate, err := c.lookupCandidatePredicate(match, foreign.schema)
			if err != nil {
				return p, err
			}
			// Count every candidate in the guard above. Only the window and
			// document projection run after the checked leading predicate.
			from += " WHERE " + predicate.sql
			foreign.args = predicate.args
			stages = stages[1:]
		}
	}
	ordinal := "row_number() OVER (ORDER BY " + order + ")"
	if x.Kind == "records" && dropsInitialOrder(stages) {
		ordinal = "0::bigint"
	}
	foreign.sql = "SELECT " + DataDocumentSQL(x.Kind, "b") + " AS doc," + ordinal + " AS ord" + from
	foreign.base = false
	foreign, err = c.compile(foreign, stages, depth+1)
	if err != nil {
		return p, err
	}
	outerCTEs, guarded := guardedLookupOuterSQL(p, stage, x.As)
	outputGuard := lookupGuard("lc.n>"+fmt.Sprint(maxLookupOutputRows)+" OR lc.bytes>"+outer+".budget", "foreign output", "lc.n")
	// Partition the stage byte budget among the actual outer rows. This
	// deliberately conservative allocation bounds memory before jsonb_agg,
	// including nested pipelines that expand or synthesize large documents.
	// The checked value also controls row validity. Otherwise a following
	// $exists/$count can prune the items projection and skip both guards.
	// Materialization evaluates the guarded aggregate once; IS NOT NULL keeps
	// it required even when no caller consumes the resulting document.
	evaluated := stage + "_evaluated"
	joined := "WITH " + outerCTEs + " SELECT " + outer + ".doc || jsonb_build_object(" + pipelineLiteral(x.As) + ",l.items) AS doc," + outer + ".ord FROM " + guarded + " " + outer + " CROSS JOIN LATERAL (WITH " + foreignCTEs + ", lr AS MATERIALIZED (SELECT f.doc,f.ord FROM (" + foreign.sql + ") f ORDER BY f.ord LIMIT " + fmt.Sprint(maxLookupOutputRows+1) + "), lc AS MATERIALIZED (SELECT count(*) AS n,COALESCE(sum(octet_length(doc::text)+2),0) AS bytes FROM lr), " + evaluated + " AS MATERIALIZED (SELECT CASE WHEN " + inputGuard + " THEN (SELECT CASE WHEN " + outputGuard + " THEN (SELECT COALESCE(jsonb_agg(lr.doc ORDER BY lr.ord),'[]'::jsonb) FROM lr) END FROM lc) END AS items FROM " + cost + ") SELECT items FROM " + evaluated + " WHERE items IS NOT NULL) l"
	p.sql = joined
	p.args = append(p.args, foreign.args...)
	p.schema = pipelineClone(p.schema)
	p.schema.Properties[x.As] = unsmeta.Schema{Type: "array", Items: foreign.schema}
	p.base = false
	p.direct = false
	return p, nil
}

func lookupSourceWhere(x pipelineLookup, active, comparison, local string) string {
	return "b.collection_id=" + pipelineLiteral(x.CollectionID) + active + " AND " + comparison + " AND " + local + " IS NOT NULL AND " + local + " <> 'null'::jsonb"
}

func validLookupVariable(name string) bool {
	if len(name) == 0 || len(name) > maxLookupVariableLength || name[0] < 'a' || name[0] > 'z' {
		return false
	}
	for _, char := range name[1:] {
		if !(char >= 'a' && char <= 'z' || char >= 'A' && char <= 'Z' || char >= '0' && char <= '9' || char == '_') {
			return false
		}
	}
	return true
}

// A constant or foreign-key group produces at most one document for an
// equality lookup. A trailing limit of one is redundant for that shape.
func lookupGroup(stages []map[string]json.RawMessage, field string) ([]map[string]json.RawMessage, map[string]any) {
	last := len(stages) - 1
	if last < 0 {
		return nil, nil
	}
	if raw, ok := stages[last]["$limit"]; ok && len(stages[last]) == 1 {
		v, err := pipelineDecode(raw)
		n, intErr := pipelineInteger(v)
		if err != nil || intErr != nil || n != 1 || last == 0 {
			return nil, nil
		}
		last--
	}
	for _, stage := range stages[:last] {
		if _, ok := stage["$match"]; !ok || len(stage) != 1 {
			return nil, nil
		}
	}
	raw, ok := stages[last]["$group"]
	if !ok || len(stages[last]) != 1 {
		return nil, nil
	}
	v, err := pipelineDecode(raw)
	group, ok := v.(map[string]any)
	key, hasKey := group["_id"]
	if err != nil || !ok || !hasKey || len(group) > 33 || (key != nil && key != "$"+field) {
		return nil, nil
	}
	return stages[:last], group
}

func (c *pipelineCompiler) compileLookupGroup(p, foreign pipelinePlan, x pipelineLookup, matches []map[string]json.RawMessage, group map[string]any, depth int, stage, outer, foreignKey, localKey string) (pipelinePlan, error) {
	if len(x.Pipeline) > 32 {
		return p, pipelineError("at most 32 stages per pipeline")
	}
	if depth+1 > 4 {
		return p, pipelineError("lookup nesting exceeds 4")
	}
	c.stages += len(x.Pipeline)
	if c.stages > 64 {
		return p, pipelineError("at most 64 pipeline stages including nested branches")
	}

	const doc = "record:b"
	filters := []string{foreign.baseWhere}
	args := foreign.args
	for _, stage := range matches {
		v, err := pipelineDecode(stage["$match"])
		if err != nil {
			return p, err
		}
		match, ok := v.(map[string]any)
		if !ok {
			return p, pipelineError("$match needs an object")
		}
		e, err := c.predicate(match, doc, foreign.schema, 0)
		if err != nil {
			return p, err
		}
		filters = append(filters, "("+e.sql+")")
		args = append(args, e.args...)
	}
	id, err := c.groupKey(group["_id"], "p.doc", foreign.schema)
	if err != nil {
		return p, err
	}
	idSQL := "'null'::jsonb"
	if group["_id"] != nil {
		idSQL = "to_jsonb(g.group_key)"
	}
	var order pipelineGroupOrder
	projection, err := c.groupProjection(group, doc, foreign.schema, id.schema, idSQL, &order)
	if err != nil {
		return p, err
	}

	// Share the scoped input across the semijoin and the final left join.
	// The semijoin prevents duplicate keys from inflating aggregates. Materialize
	// the summaries once before the final join.
	input := stage + "_input"
	totals := stage + "_totals"
	filters = append(filters, foreignKey+" IN (SELECT i.join_key FROM "+input+" i)")
	columns := append([]string{foreignKey + " AS group_key"}, projection.inputs...)
	columns = append(columns, order.rankColumns(foreignKey, "b.id")...)
	items := "CASE WHEN t.doc IS NULL THEN '[]'::jsonb ELSE jsonb_build_array(t.doc) END"
	p.sql = "WITH " + input + " AS MATERIALIZED (SELECT " + outer + ".doc," + outer + ".ord," + localKey + " AS join_key FROM (" + p.sql + ") " + outer + "), " +
		totals + " AS MATERIALIZED (SELECT g.group_key," + projection.document + " AS doc FROM (SELECT " + strings.Join(columns, ",") + " FROM public.uns_record b WHERE " +
		strings.Join(filters, " AND ") + ") g GROUP BY g.group_key) " +
		"SELECT i.doc || jsonb_build_object(" + pipelineLiteral(x.As) + "," + items + ") AS doc,i.ord FROM " + input + " i LEFT JOIN " + totals + " t ON t.group_key=i.join_key"
	p.args = append(append(p.args, projection.args...), args...)
	p.schema = pipelineClone(p.schema)
	p.schema.Properties[x.As] = unsmeta.Schema{Type: "array", Items: projection.schema}
	p.base = false
	p.direct = false
	return p, nil
}

func lookupRuntimeError(message string) error {
	if strings.Contains(message, "lookup budget exceeded: exists row:") {
		return &Fault{
			Code:    "LOOKUP_BUDGET_EXCEEDED",
			Message: "Lookup exceeds its joined document byte budget",
			Reason:  "A boolean lookup has an 8 MiB budget per joined document",
			Repair:  "Project fewer fields before the existence lookup",
		}
	}
	if strings.Contains(message, "lookup budget exceeded:") {
		return &Fault{Code: "LOOKUP_BUDGET_EXCEEDED", Message: "Lookup exceeds its row or intermediate byte budget", Reason: "Maximum 1000 outer rows, 10000 indexed matches and 200 output rows per outer row; 8 MiB total stage byte budget is divided among outer rows", Repair: "Narrow the input or foreign equality key; project fewer fields before lookup, or split the query"}
	}
	return nil
}
