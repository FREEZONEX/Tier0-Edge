package unsv2

import (
	"encoding/json"
	"fmt"

	"backend/internal/domain/unsmeta"
)

// The (collection_id, id) primary key proves that the guarded array has at
// most one input and output row. Keep the same stage budget and exact bytes.
func (c *pipelineCompiler) compileGuardedIdentityLookup(
	p, foreign pipelinePlan, x pipelineLookup, depth int, stage, outer, where string,
) (pipelinePlan, bool, error) {
	if !guardedIdentityProjection(x.Pipeline) {
		return p, false, nil
	}
	if depth+1 > 4 {
		return p, true, pipelineError("lookup nesting exceeds 4")
	}
	outerCTEs, guarded := guardedLookupOuterSQL(p, stage, x.As)
	record := stage + "_record"
	candidate := stage + "_candidate"
	candidateDoc := candidate + ".doc"
	// The rejected cast must depend on a row to prevent constant folding.
	input := lookupGuard("octet_length("+candidateDoc+"::text)>"+outer+".budget",
		"foreign input", "CASE WHEN "+candidateDoc+" IS NULL THEN 0 ELSE 1 END")
	from := " FROM " + guarded + " " + outer + " LEFT JOIN LATERAL (SELECT " + candidateDoc + " FROM (SELECT " +
		DataDocumentSQL("records", "b") + " AS doc FROM public.uns_record b WHERE " + where + " OFFSET 0) " + candidate +
		" WHERE " + input + " OFFSET 0) " + record + " ON TRUE"
	raw := record + ".doc"
	child := raw
	if len(x.Pipeline) != 0 {
		// The normal compiler checks field policy and builds the same document
		// as the array path. Only direct accesses are eligible for this probe.
		foreign.sql = "SELECT " + raw + " AS doc,1::bigint AS ord WHERE " + raw + " IS NOT NULL"
		foreign.args = nil
		foreign.base = false
		projected, err := c.compile(foreign, x.Pipeline, depth+1)
		if err != nil {
			return p, true, err
		}
		projection := stage + "_projection"
		from += " LEFT JOIN LATERAL (" + projected.sql + ") " + projection + " ON TRUE"
		child = projection + ".doc"
		foreign.schema = projected.schema
		p.args = append(p.args, projected.args...)
	}
	output := lookupGuard("octet_length("+child+"::text)+2>"+outer+".budget",
		"foreign output", "CASE WHEN "+child+" IS NULL THEN 0 ELSE 1 END")
	items := "CASE WHEN " + raw + " IS NULL THEN '[]'::jsonb WHEN " + output + " THEN jsonb_build_array(" + child + ") END"
	evaluated := stage + "_evaluated"
	// Consume the checked value even when the next stage only counts rows.
	p.sql = "WITH " + outerCTEs + ", " + evaluated + " AS MATERIALIZED (SELECT " + outer +
		".doc," + outer + ".ord," + items + " AS items" + from + ") SELECT checked.doc || jsonb_build_object(" +
		pipelineLiteral(x.As) + ",checked.items) AS doc,checked.ord FROM " + evaluated + " checked WHERE checked.items IS NOT NULL"
	p.schema = pipelineClone(p.schema)
	p.schema.Properties[x.As] = unsmeta.Schema{Type: "array", Items: foreign.schema}
	p.base, p.direct = false, false
	return p, true, nil
}

func guardedIdentityProjection(stages []map[string]json.RawMessage) bool {
	if len(stages) == 0 {
		return true
	}
	if len(stages) != 1 || len(stages[0]) != 1 || stages[0]["$project"] == nil {
		return false
	}
	value, err := pipelineDecode(stages[0]["$project"])
	projection, ok := value.(map[string]any)
	if err != nil || !ok || len(projection) == 0 || len(projection) > 64 {
		return false
	}
	inclusion := false
	for field, entry := range projection {
		path, err := pipelinePath(field)
		if err != nil || len(path) != 1 {
			return false
		}
		number, ok := entry.(json.Number)
		if !ok {
			return false
		}
		switch number.String() {
		case "1":
			inclusion = true
		case "0":
			if field != "_id" {
				return false
			}
		default:
			return false
		}
	}
	return inclusion
}

// guardedLookupOuterSQL is shared with the ordinary array plan. It reserves
// the same byte budget before either plan fetches foreign records.
func guardedLookupOuterSQL(p pipelinePlan, stage, name string) (string, string) {
	inputs := stage + "_inputs"
	budget := stage + "_budget"
	guarded := stage + "_guarded"
	perRowOverhead := fmt.Sprint(256 + 6*len(name))
	outerGuard := lookupGuard(budget+".n>"+fmt.Sprint(maxLookupOuterRows)+" OR "+budget+".bytes+"+budget+".n*"+perRowOverhead+">="+fmt.Sprint(lookupByteBudget), "outer input", budget+".n")
	ctes := inputs + " AS MATERIALIZED (SELECT p.doc,p.ord FROM (" + p.sql + ") p LIMIT " + fmt.Sprint(maxLookupOuterRows+1) + "), " +
		budget + " AS MATERIALIZED (SELECT count(*) AS n,COALESCE(sum(octet_length(doc::text)),0) AS bytes FROM " + inputs + "), " +
		guarded + " AS MATERIALIZED (SELECT i.doc,i.ord,(" + fmt.Sprint(lookupByteBudget) + "-" + budget + ".bytes-" + budget + ".n*" + perRowOverhead +
		")/GREATEST(" + budget + ".n,1) AS budget FROM " + inputs + " i CROSS JOIN " + budget + " WHERE " + outerGuard + ")"
	return ctes, guarded
}
