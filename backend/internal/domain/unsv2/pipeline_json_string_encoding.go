package unsv2

import (
	"fmt"
	"strings"
)

const (
	jsonStringControlOnePattern = `(?<!\\)((?:\\\\)*)\\u0001`
	jsonStringControlOneReplace = `\1\\u0001\\u0001`
	jsonStringControlNULPattern = `(?<!\\)((?:\\\\)*)\\u0000`
	jsonStringControlNULReplace = `\1\\u0001\\u0002`
	jsonStringUnescapePattern   = `((?:(?!01)[0-9a-f]{2})*)(?:01(0[12])|$)`
	jsonStringUnescapeReplace   = `\1[\2]`
)

func jsonExtractStringWithOptions(operands []pipelineExpr, path, fallback []string, encoding string) pipelineExpr {
	bindText := func(value string) string {
		arg, _ := pipelineConstant(value)
		ref := fmt.Sprintf("(v%d #>> '{}')", len(operands))
		operands = append(operands, arg)
		return ref
	}
	regexReplace := func(input, pattern, replacement string) string {
		// ARE patterns contain question marks, which must stay outside SQL placeholder syntax.
		return "regexp_replace((" + input + ") COLLATE \"C\"," + bindText(pattern) + "," + bindText(replacement) + ",'g')"
	}
	extract := func(document string, path []string) string {
		segments := make([]string, len(path))
		escapeKey := strings.NewReplacer("\x01", "\x01\x01", "\x00", "\x01\x02")
		for i, segment := range path {
			if encoding == "hex" {
				segment = escapeKey.Replace(segment)
			}
			segments[i] = bindText(segment)
		}
		return "jsonb_extract_path(" + document + ",VARIADIC ARRAY[" + strings.Join(segments, ",") + "]::text[])"
	}

	source := boundedExpressionText("(v0 #>> '{}')")
	if encoding == "hex" {
		// JSONB cannot store NUL. Map escaped NUL and the escape character injectively
		// before parsing. Odd/even runs of backslashes preserve literal \u0000 text.
		source = regexReplace(source, jsonStringControlOnePattern, jsonStringControlOneReplace)
		source = regexReplace(source, jsonStringControlNULPattern, jsonStringControlNULReplace)
	}
	selected := extract("parsed.value", path)
	if fallback != nil {
		parent := extract("parsed.value", path[:len(path)-1])
		selected = "CASE WHEN NULLIF(" + parent + ",'null'::jsonb) IS NULL THEN " +
			extract("parsed.value", fallback) + " ELSE " + selected + " END"
	}
	value := "extracted.value"
	if encoding == "hex" {
		hex := "encode(convert_to(extracted.value #>> '{}','UTF8'),'hex')"
		// The regular expression visits complete hex byte pairs. Its brackets
		// cannot occur in the hex input and distinguish replacement tokens.
		decoded := regexReplace(hex, jsonStringUnescapePattern, jsonStringUnescapeReplace)
		decoded = "replace(replace(replace(" + decoded + ",'[01]','01'),'[02]','00'),'[]','')"
		value = "(SELECT to_jsonb(" + boundedExpressionText("hex.value") + ") FROM (SELECT " + decoded + " AS value OFFSET 0) hex)"
	}
	body := "(SELECT CASE WHEN jsonb_typeof(extracted.value)='string' THEN " + value +
		" END FROM (SELECT " + selected + " AS value FROM (SELECT (" + source + ")::jsonb AS value OFFSET 0) parsed OFFSET 0) extracted)"
	return expressionSQL(operands, body, "string")
}
