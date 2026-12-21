package unsv2

import (
	"bytes"
	"encoding/json"
	"strconv"
	"strings"

	"backend/internal/domain/unsmeta"
	"backend/internal/repo"
)

const (
	unicodeEnglishSort = "unicode-en-US"
	binaryTextSort     = "binary"
	unicodeEnglishSQL  = `public.tier0_unicode_en_us`
)

type pipelineLocaleOrder struct {
	By    [][]json.RawMessage `json:"by"`
	After json.RawMessage     `json:"after"`
}

func pipelineObjectSort(raw json.RawMessage) bool {
	raw = bytes.TrimSpace(raw)
	return len(raw) != 0 && raw[0] == '{'
}

// Read only the managed collation. Query compilation runs in a tenant read transaction.
// The locale field was renamed in PostgreSQL 17; the rest of the catalog contract is shared.
func (c *pipelineCompiler) requireUnicodeEnglish() error {
	if c.unicodeEnglishReady {
		return nil
	}
	var ready bool
	err := repo.GetUnsConn(c.ctx).Raw(`
SELECT EXISTS (
    SELECT 1 FROM pg_catalog.pg_collation c
    JOIN pg_catalog.pg_namespace n ON n.oid=c.collnamespace
    WHERE n.nspname='public' AND c.collname='tier0_unicode_en_us'
      AND c.collprovider='i' AND NOT c.collisdeterministic
      AND c.collencoding IN (-1, pg_catalog.pg_char_to_encoding(current_setting('server_encoding')))
      AND coalesce(to_jsonb(c)->>'colllocale', to_jsonb(c)->>'colliculocale')='en-US'
      AND coalesce(to_jsonb(c)->>'collicurules','')=''
      AND c.collversion=pg_catalog.pg_collation_actual_version(c.oid)
)`).Scan(&ready).Error
	if err != nil {
		return err
	}
	if !ready {
		return &Fault{Code: "DEPENDENCY_UNAVAILABLE", Path: "pipeline",
			Message: "the unicode-en-US collation is unavailable in this workspace",
			Repair:  "Use a verified workspace with the platform-managed Unicode collation, or use the legacy sorting contract"}
	}
	c.unicodeEnglishReady = true
	return nil
}

func (c *pipelineCompiler) localeSort(p pipelinePlan, raw json.RawMessage) (pipelinePlan, error) {
	var order pipelineLocaleOrder
	if err := Decode(raw, &order); err != nil {
		return p, err
	}
	if len(order.By) == 0 || len(order.By) > 16 {
		return p, pipelineError("$sort.by requires 1 to 16 sort keys")
	}
	var anchors []any
	if len(order.After) != 0 {
		if len(order.After) > pipelineCursorMaxBytes {
			return p, pipelineError("$sort.after exceeds the 32 KiB keyset budget")
		}
		if err := Decode(order.After, &anchors); err != nil {
			return p, err
		}
		if len(anchors) != len(order.By) {
			return p, pipelineError("$sort.after must contain one cursor value for each sort key")
		}
	}

	terms := make([]pipelineSeekTerm, 0, len(order.By))
	sorts := make([]string, 0, len(order.By)+1)
	values := make([]*string, 0, len(anchors))
	seen := make(map[string]bool, len(order.By))
	requiresUnicode := false
	for i, key := range order.By {
		if len(key) != 2 && len(key) != 3 {
			return p, pipelineError("$sort.by keys must be [field, 1|-1, optional collation]")
		}
		var field string
		var direction int
		if json.Unmarshal(key[0], &field) != nil || field == "" || seen[field] {
			return p, pipelineError("$sort.by fields must be unique non-empty paths")
		}
		seen[field] = true
		if json.Unmarshal(key[1], &direction) != nil || direction != 1 && direction != -1 {
			return p, pipelineError("$sort.by direction must be 1 or -1")
		}
		e, err := c.field("p.doc", field, p.schema)
		if err != nil {
			return p, err
		}
		term := pipelineSeekTerm{sql: pipelineScalar(e), cast: "text", direction: "asc", nullable: true}
		if direction < 0 {
			term.direction = "desc"
		}
		switch e.schema.Type {
		case "string":
		case "integer", "number":
			term.cast = "numeric"
		case "boolean":
			term.cast = "boolean"
		default:
			return p, pipelineError("$sort.by requires sortable scalar fields")
		}
		if len(key) == 3 {
			var collation string
			if err := json.Unmarshal(key[2], &collation); err != nil || e.schema.Type != "string" {
				return p, pipelineError("$sort.by collation requires a string field")
			}
			switch collation {
			case binaryTextSort:
				term.collation = `pg_catalog."C"`
			case unicodeEnglishSort:
				term.collation = unicodeEnglishSQL
				requiresUnicode = true
			default:
				return p, pipelineError("$sort.by collation must be binary or unicode-en-US")
			}
		}
		if anchors != nil {
			anchor := anchors[i]
			if anchor != nil && !relationalValue(e.schema.Type, anchor) {
				return p, pipelineError("$sort.after cursor value does not match its sort field type")
			}
			switch v := anchor.(type) {
			case nil:
				values = append(values, nil)
			case string:
				if strings.ContainsRune(v, 0) {
					return p, pipelineError("$sort.after text cannot contain U+0000")
				}
				values = append(values, &v)
			case bool:
				text := strconv.FormatBool(v)
				values = append(values, &text)
			case json.Number:
				text := v.String()
				values = append(values, &text)
			}
		}
		terms = append(terms, term)
		sorts = append(sorts, term.orderSQL(term.sql))
	}
	if requiresUnicode {
		if err := c.requireUnicodeEnglish(); err != nil {
			return p, err
		}
	}
	sorts = append(sorts, "p.ord")
	from := " FROM (" + p.sql + ") p"
	if anchors != nil {
		seek, args := pipelineSeekAfter(terms, values)
		from += " WHERE " + seek
		p.args = append(p.args, args...)
	}
	p.sql = "SELECT p.doc,row_number() OVER (ORDER BY " + strings.Join(sorts, ",") + ") AS ord" + from
	return p, nil
}

func (c *pipelineCompiler) lowerWithLocale(options map[string]any, doc string, schema *unsmeta.Schema, depth int) (pipelineExpr, error) {
	input, present := options["input"]
	collation, _ := options["collation"].(string)
	if !present || len(options) != 2 || collation != unicodeEnglishSort {
		return pipelineExpr{}, pipelineError("$toLower options require input and unicode-en-US collation")
	}
	e, err := c.expression(input, doc, schema, depth+1)
	if err != nil {
		return e, err
	}
	if e.schema.Type != "string" && e.schema.Type != "null" {
		return e, pipelineError("$toLower input must be a string")
	}
	if err := c.requireUnicodeEnglish(); err != nil {
		return e, err
	}
	lower := "lower(" + boundedExpressionText("v0") + " COLLATE " + unicodeEnglishSQL + ")"
	// JSONB 不携带排序规则。继续把结果用作 text 时，同样不能沿用 lower 的 ICU 规则。
	body := "(SELECT " + boundedExpressionText("converted.value") +
		` COLLATE pg_catalog."default" FROM (SELECT ` + lower + " AS value OFFSET 0) converted)"
	return textExpressionSQL([]pipelineExpr{e}, body), nil
}
