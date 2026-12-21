package readprofiles

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"strconv"
	"strings"
	"time"
)

func (m Mutation) dataWrite(profile string, c map[string]string, data json.RawMessage, out WriteRequest) (WriteRequest, error) {
	if m.Encoding == "influx" {
		return influxWrite(profile, c, data, out)
	}
	if m.Encoding == "bigquery" {
		target, err := BuildData(profile, "schema", c, nil)
		if err != nil {
			return out, err
		}
		var input struct {
			Rows []struct {
				InsertID string                     `json:"insertId,omitempty"`
				JSON     map[string]json.RawMessage `json:"json"`
			} `json:"rows"`
		}
		decoder := json.NewDecoder(bytes.NewReader(data))
		decoder.DisallowUnknownFields()
		if decoder.Decode(&input) != nil || len(input.Rows) == 0 || len(input.Rows) > 500 {
			return out, ErrMutation
		}
		for _, row := range input.Rows {
			if len(row.JSON) == 0 || len(row.InsertID) > 128 {
				return out, ErrMutation
			}
		}
		out.Path = target.Path + "/insertAll"
		out.Body = data
		return out, nil
	}
	read, err := BuildData(profile, "rows", c, nil)
	if err != nil {
		return out, err
	}
	var row map[string]json.RawMessage
	if json.Unmarshal(data, &row) != nil || len(row) == 0 || len(row) > 128 {
		return out, ErrMutation
	}
	quote := "\""
	if profile == "databricks-sql" {
		quote = "`"
	}
	var table, columns, places []string
	for _, key := range []string{"database", "schema", "table"} {
		if profile != "amazon-redshift" || key != "database" {
			table = append(table, quote+c[key]+quote)
		}
	}
	binds := map[string]any{}
	params := []any{}
	for i, col := range sortedKeys(row) {
		if !warehouseIdentifier.MatchString(col) {
			return out, ErrMutation
		}
		columns = append(columns, quote+col+quote)
		kind, val, e := sqlValue(row[col])
		if e != nil {
			return out, e
		}
		if kind == "NULL" {
			places = append(places, "NULL")
			continue
		}
		index := strconv.Itoa(len(binds) + 1)
		if profile == "snowflake-sql" {
			places = append(places, "?")
			binds[index] = map[string]any{"type": kind, "value": val}
			continue
		}
		name := "p" + strconv.Itoa(i+1)
		places = append(places, ":"+name)
		param := map[string]any{"name": name, "value": val}
		if profile == "databricks-sql" {
			param["type"] = map[string]string{"TEXT": "STRING", "BOOLEAN": "BOOLEAN", "FIXED": "BIGINT", "REAL": "DOUBLE"}[kind]
		}
		params = append(params, param)
	}
	statement := "INSERT INTO " + strings.Join(table, ".") + " (" + strings.Join(columns, ",") + ") VALUES (" + strings.Join(places, ",") + ")"
	var body map[string]any
	switch profile {
	case "snowflake-sql":
		body = map[string]any{"statement": statement, "warehouse": c["warehouse"], "timeout": 10}
		if len(binds) != 0 {
			body["bindings"] = binds
		}
	case "databricks-sql":
		body = map[string]any{"warehouse_id": c["warehouse"], "statement": statement, "parameters": params, "wait_timeout": "0s"}
	case "amazon-redshift":
		out.Path = read.Path
		out.Headers = read.Headers
		body = map[string]any{"Sql": statement, "Database": c["database"], "WorkgroupName": c["workgroup"]}
		if len(params) != 0 {
			body["Parameters"] = params
		}
	default:
		return out, ErrMutation
	}
	out.Body, err = json.Marshal(body)
	return out, err
}

func sqlValue(raw json.RawMessage) (kind, value string, err error) {
	d := json.NewDecoder(bytes.NewReader(raw))
	d.UseNumber()
	var v any
	if d.Decode(&v) != nil {
		return "", "", ErrMutation
	}
	switch value := v.(type) {
	case nil:
		return "NULL", "", nil
	case bool:
		return "BOOLEAN", strconv.FormatBool(value), nil
	case string:
		return "TEXT", value, nil
	case json.Number:
		if _, err := value.Int64(); err == nil {
			return "FIXED", value.String(), nil
		}
		if !strings.ContainsAny(value.String(), ".eE") {
			return "", "", ErrMutation
		}
		if _, err := value.Float64(); err == nil {
			return "REAL", value.String(), nil
		}
	}
	return "", "", ErrMutation
}

var lineNameEscaper = strings.NewReplacer("\\", "\\\\", ",", "\\,", " ", "\\ ", "=", "\\=")
var lineStringEscaper = strings.NewReplacer("\\", "\\\\", "\"", "\\\"")

func influxWrite(profile string, c map[string]string, data json.RawMessage, out WriteRequest) (WriteRequest, error) {
	type point struct {
		Tags      map[string]string          `json:"tags"`
		Fields    map[string]json.RawMessage `json:"fields"`
		Timestamp time.Time                  `json:"timestamp"`
	}
	var input struct {
		Points []point `json:"points"`
	}
	d := json.NewDecoder(bytes.NewReader(data))
	d.DisallowUnknownFields()
	if d.Decode(&input) != nil || len(input.Points) == 0 || len(input.Points) > 1000 || !fluxIdentifier.MatchString(c["measurement"]) {
		return out, ErrMutation
	}
	if profile == "influxdb-v2" {
		if !fluxIdentifier.MatchString(c["org"]) || !fluxIdentifier.MatchString(c["bucket"]) {
			return out, ErrMutation
		}
		out.Query.Set("org", c["org"])
		out.Query.Set("bucket", c["bucket"])
	} else {
		if !fluxIdentifier.MatchString(c["database"]) {
			return out, ErrMutation
		}
		out.Query.Set("db", c["database"])
	}
	out.Query.Set("precision", "ns")
	out.Headers["Content-Type"] = "text/plain; charset=utf-8"
	var lines strings.Builder
	for i, p := range input.Points {
		if len(p.Fields) == 0 || len(p.Fields) > 128 || len(p.Tags) > 128 {
			return out, ErrMutation
		}
		if i > 0 {
			lines.WriteByte('\n')
		}
		lines.WriteString(c["measurement"])
		for _, k := range sortedKeys(p.Tags) {
			v := p.Tags[k]
			if !safeLine(k) || !safeLine(v) {
				return out, ErrMutation
			}
			fmt.Fprintf(&lines, ",%s=%s", lineNameEscaper.Replace(k), lineNameEscaper.Replace(v))
		}
		lines.WriteByte(' ')
		for i, k := range sortedKeys(p.Fields) {
			if !safeLine(k) {
				return out, ErrMutation
			}
			if i > 0 {
				lines.WriteByte(',')
			}
			kind, v, e := sqlValue(p.Fields[k])
			if e != nil {
				return out, e
			}
			switch kind {
			case "TEXT":
				if strings.ContainsAny(v, "\r\n\x00") {
					return out, ErrMutation
				}
				v = "\"" + lineStringEscaper.Replace(v) + "\""
			case "FIXED":
				v += "i"
			case "BOOLEAN", "REAL":
			default:
				return out, errors.New("unsupported InfluxDB field")
			}
			fmt.Fprintf(&lines, "%s=%s", lineNameEscaper.Replace(k), v)
		}
		if !p.Timestamp.IsZero() {
			n := p.Timestamp.UnixNano()
			if !time.Unix(0, n).Equal(p.Timestamp) {
				return out, ErrMutation
			}
			fmt.Fprintf(&lines, " %d", n)
		}
	}
	out.Body = []byte(lines.String())
	return out, nil
}
func safeLine(v string) bool { return v != "" && len(v) <= 1024 && !strings.ContainsAny(v, "\r\n\x00") }
