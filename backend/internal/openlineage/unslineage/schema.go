package unslineage

import (
	"fmt"
	"sort"
	"strings"

	"backend/internal/openlineage"
)

// schemaFields lists the properties of an object schema as OpenLineage
// fields, using the type names other OpenLineage producers use.
func schemaFields(schema *Schema) []openlineage.SchemaField {
	if schema == nil || len(schema.Properties) == 0 {
		return nil
	}
	names := make([]string, 0, len(schema.Properties))
	for name := range schema.Properties {
		names = append(names, name)
	}
	sort.Strings(names)
	required := map[string]bool{}
	for _, name := range schema.Required {
		required[name] = true
	}
	fields := make([]openlineage.SchemaField, 0, len(names))
	for _, name := range names {
		fields = append(fields, schemaField(name, schema.Properties[name], required[name]))
	}
	return fields
}

func schemaField(name string, schema *Schema, required bool) openlineage.SchemaField {
	field := openlineage.SchemaField{Name: name}
	if schema == nil {
		return field
	}
	field.Type = fieldType(schema)
	notes := []string{}
	if text := strings.TrimSpace(firstNonEmpty(schema.Description, schema.Title)); text != "" {
		notes = append(notes, text)
	}
	if schema.Unit != "" {
		notes = append(notes, "unit: "+schema.Unit)
	}
	if len(schema.Enum) > 0 {
		values := make([]string, 0, len(schema.Enum))
		for _, value := range schema.Enum {
			values = append(values, fmt.Sprint(value))
		}
		notes = append(notes, "values: "+strings.Join(values, ", "))
	}
	if required {
		notes = append(notes, "required")
	}
	field.Description = strings.Join(notes, "; ")
	switch {
	case schema.Type == "object":
		field.Fields = schemaFields(schema)
	case schema.Type == "array" && schema.Items != nil && schema.Items.Type == "object":
		field.Fields = schemaFields(schema.Items)
	}
	return field
}

func fieldType(schema *Schema) string {
	switch schema.Type {
	case "string":
		switch schema.Format {
		case "date-time":
			return "timestamp"
		case "date":
			return "date"
		}
		return "string"
	case "integer":
		if schema.Format == "int32" {
			return "int"
		}
		return "long"
	case "number":
		if schema.Format == "float" {
			return "float"
		}
		return "double"
	case "boolean":
		return "boolean"
	case "object":
		if len(schema.Properties) == 0 {
			// Free-form objects are stored as JSON documents.
			return "json"
		}
		return "struct"
	case "array":
		if schema.Items == nil {
			return "array"
		}
		if schema.Items.Type == "object" && len(schema.Items.Properties) > 0 {
			return "array<struct>"
		}
		return "array<" + fieldType(schema.Items) + ">"
	case "":
		return ""
	default:
		return schema.Type
	}
}

func firstNonEmpty(values ...string) string {
	for _, value := range values {
		if value != "" {
			return value
		}
	}
	return ""
}
