// Package readprofiles builds bounded reads for object stores, historians and SQL APIs.
package readprofiles

import (
	"encoding/base64"
	"encoding/csv"
	"encoding/json"
	"encoding/xml"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"regexp"
	"strconv"
	"strings"
	"time"
)

var ErrRead = errors.New("invalid stored resource or read parameters")
var warehouseIdentifier = regexp.MustCompile("^[A-Za-z_][A-Za-z0-9_$]{0,127}$")
var fluxIdentifier = regexp.MustCompile("^[A-Za-z0-9_][A-Za-z0-9_.-]{0,127}$")
var cursorIdentifier = regexp.MustCompile("^[A-Za-z0-9][A-Za-z0-9_-]{0,127}$")

// DataOperation controls every URL, method, query language expression and header.
// Parameters from the Stream can select an offset or time interval, never a command.
type DataOperation struct {
	Path    string
	Query   url.Values
	Headers map[string]string
	Body    json.RawMessage
}

func IsDataProfile(id string) bool {
	if governedBusiness(id) {
		return true
	}
	switch id {
	case "amazon-redshift", "google-bigquery", "amazon-s3", "azure-blob", "snowflake-sql", "influxdb-v1", "influxdb-v2", "databricks-sql":
		return true
	}
	return false
}
func DataMethod(profile, op string) string {
	if businessPost(profile, op) {
		return http.MethodPost
	}
	if profile == "amazon-redshift" {
		return http.MethodPost
	}
	if (profile == "snowflake-sql" || profile == "databricks-sql") && op == "rows" || profile == "influxdb-v2" && op == "range" {
		return http.MethodPost
	}
	return http.MethodGet
}
func dataCatalog() []Profile {
	return []Profile{
		{"google-bigquery", "Google BigQuery", "bearer", []string{"project", "dataset", "table"}, "schema", nil, []Resource{
			{"schema", "表结构", "", "读取配置表的完整 schema、etag 和元数据。"},
			{"rows", "表数据", "", "使用受限 maxResults 和 pageToken，保留 BigQuery 原生嵌套字段和字符串行数。"}}},
		{"amazon-redshift", "Amazon Redshift Data API", "custom", []string{"region", "workgroup", "database", "schema", "table"}, "rows", nil, []Resource{
			{"rows", "表数据", "", "向配置的 Serverless workgroup 提交固定 SELECT，返回语句 ID。"},
			{"status", "语句状态", "", "按语句 ID 读取执行状态。"},
			{"result", "结果页", "", "读取有权限访问的语句结果，支持 NextToken。"}}},
		{"amazon-s3", "Amazon S3", "custom", []string{"region", "bucket", "prefix"}, "objects", nil, []Resource{{"objects", "对象目录", "", "列举指定桶与前缀，保留 ETag、大小与时间，使用 cursor 续页。"}, {"object", "对象内容", "", "用 key 读取固定前缀下的对象。offset 和 bytes 控制字节范围，支持 version 和 etag。"}}},
		{"azure-blob", "Azure Blob Storage", "bearer", []string{"container", "prefix"}, "objects", nil, []Resource{{"objects", "Blob 目录", "", "列举已配置容器，使用 cursor 续页。"}, {"object", "Blob 内容", "", "读取固定前缀下的 Blob，支持 offset、bytes、etag 与版本。"}}},
		{"snowflake-sql", "Snowflake SQL API", "bearer", []string{"database", "schema", "table", "warehouse"}, "rows", nil, []Resource{{"rows", "表数据", "api/v2/statements", "读取配置表的受限 SELECT。保留 statementHandle、列类型和分区信息。"}, {"result", "结果分区", "api/v2/statements/{id}", "以 id 和 partition 读取语句结果分区。"}}},
		{"databricks-sql", "Databricks SQL Warehouse", "bearer", []string{"database", "schema", "table", "warehouse"}, "rows", nil, []Resource{{"rows", "表数据", "api/2.0/sql/statements", "读取配置表的受限 SELECT，返回 INLINE JSON_ARRAY。"}, {"result", "语句状态", "api/2.0/sql/statements/{id}", "以语句 id 读取状态和首块结果。"}, {"chunk", "结果块", "api/2.0/sql/statements/{id}/result/chunks/{index}", "读取指定语句 id 和 index 的内部结果块。"}}},
		{"influxdb-v1", "InfluxDB 1.x / InfluxQL", "basic", []string{"database", "measurement"}, "ping", nil, []Resource{{"ping", "服务状态", "ping", "读取服务状态。"}, {"range", "历史时序", "query", "只读 InfluxQL，按 start（含）和 stop（不含）读取配置的 measurement。"}}},
		{"influxdb-v2", "InfluxDB 2.x / Flux", "bearer", []string{"org", "bucket", "measurement"}, "health", nil, []Resource{{"health", "服务状态", "health", "读取服务健康状态。"}, {"range", "历史时序", "api/v2/query", "读取指定时间窗的 Flux 记录，保留表、源时间、字段类型和标签。"}}},
	}
}
func DataParams(profile, op string) map[string]string {
	if profile == "i3x" && op == "history" {
		return map[string]string{"start": "2025-01-01T00:00:00Z", "stop": "2025-01-01T00:01:00Z"}
	}
	if profile == "amazon-redshift" && (op == "result" || op == "status") {
		return map[string]string{"id": "d9b6c0c9-0747-4bf4-b142-e8883122f766"}
	}
	switch op {
	case "object":
		return map[string]string{"key": "sample.bin"}
	case "range":
		return map[string]string{"start": "2025-01-01T00:00:00Z", "stop": "2025-01-01T00:01:00Z"}
	case "result":
		return map[string]string{"id": "abcd-1234"}
	case "chunk":
		return map[string]string{"id": "abcd-1234", "index": "0"}
	}
	return nil
}
func allowedArgs(p map[string]string, keys ...string) bool {
	for k, v := range p {
		ok := false
		for _, key := range keys {
			if key == k {
				ok = true
				break
			}
		}
		if !ok || len(v) > 2048 || strings.ContainsAny(v, "\r\n\x00") {
			return false
		}
	}
	return true
}
func integer(s string, def, max int) (int, error) {
	if s == "" {
		return def, nil
	}
	v, e := strconv.Atoi(s)
	if e != nil || v < 0 || v > max || strconv.Itoa(v) != s {
		return 0, ErrRead
	}
	return v, nil
}
func escapeKey(key string) (string, error) {
	if key == "" || len(key) > 1024 {
		return "", ErrRead
	}
	parts := strings.Split(key, "/")
	for i, p := range parts {
		if p == "" || p == "." || p == ".." || strings.ContainsAny(p, "\\%\x00\r\n") {
			return "", ErrRead
		}
		parts[i] = url.PathEscape(p)
	}
	return strings.Join(parts, "/"), nil
}
func BuildData(profile, op string, c, p map[string]string) (DataOperation, error) {
	if governedBusiness(profile) {
		return businessRequest(profile, op, c, p)
	}
	out := DataOperation{Query: url.Values{}, Headers: map[string]string{}}
	switch profile {
	case "google-bigquery", "amazon-redshift":
		return warehouseRead(profile, op, c, p)
	case "amazon-s3", "azure-blob":
		bucket := c["bucket"]
		if profile == "azure-blob" {
			bucket = c["container"]
		}
		if !fluxIdentifier.MatchString(bucket) {
			return out, ErrRead
		}
		prefix := c["prefix"]
		if prefix != "" {
			if _, e := escapeKey(strings.TrimSuffix(prefix, "/")); e != nil {
				return out, e
			}
		}
		out.Path = bucket
		if op == "objects" {
			if !allowedArgs(p, "limit", "cursor") {
				return out, ErrRead
			}
			n, e := integer(p["limit"], 100, 1000)
			if e != nil || n < 1 {
				return out, ErrRead
			}
			if prefix != "" {
				out.Query.Set("prefix", prefix)
			}
			if profile == "amazon-s3" {
				out.Query.Set("list-type", "2")
				out.Query.Set("max-keys", strconv.Itoa(n))
				if p["cursor"] != "" {
					out.Query.Set("continuation-token", p["cursor"])
				}
			} else {
				out.Query.Set("restype", "container")
				out.Query.Set("comp", "list")
				out.Query.Set("maxresults", strconv.Itoa(n))
				if p["cursor"] != "" {
					out.Query.Set("marker", p["cursor"])
				}
			}
			return out, nil
		}
		if op != "object" || !allowedArgs(p, "key", "offset", "bytes", "etag", "version") {
			return out, ErrRead
		}
		key, e := escapeKey(prefix + p["key"])
		if e != nil || p["key"] == "" {
			return out, ErrRead
		}
		out.Path += "/" + key
		offset, e := strconv.ParseUint(p["offset"], 10, 63)
		if p["offset"] != "" && e != nil {
			return out, ErrRead
		}
		count, e := integer(p["bytes"], 65536, 262144)
		if e != nil || count == 0 || offset > 1<<62 {
			return out, ErrRead
		}
		out.Headers["Range"] = fmt.Sprintf("bytes=%d-%d", offset, offset+uint64(count)-1)
		if p["etag"] != "" {
			out.Headers["If-Match"] = p["etag"]
		}
		if p["version"] != "" {
			k := "versionId"
			if profile == "azure-blob" {
				k = "versionid"
			}
			out.Query.Set(k, p["version"])
		}
	case "snowflake-sql", "databricks-sql":
		snow := profile == "snowflake-sql"
		out.Path = "api/2.0/sql/statements"
		if snow {
			out.Path = "api/v2/statements"
		}
		if op == "result" || op == "chunk" {
			if !allowedArgs(p, "id", "partition", "index") || !cursorIdentifier.MatchString(p["id"]) {
				return out, ErrRead
			}
			out.Path += "/" + p["id"]
			if op == "chunk" {
				n, e := integer(p["index"], 0, 100000)
				if snow || e != nil || p["index"] == "" {
					return out, ErrRead
				}
				out.Path += "/result/chunks/" + strconv.Itoa(n)
			} else if p["partition"] != "" {
				n, e := integer(p["partition"], 0, 100000)
				if !snow || e != nil {
					return out, ErrRead
				}
				out.Query.Set("partition", strconv.Itoa(n))
			}
			return out, nil
		}
		if op != "rows" || !allowedArgs(p, "limit") {
			return out, ErrRead
		}
		var names []string
		for _, k := range []string{"database", "schema", "table"} {
			if !warehouseIdentifier.MatchString(c[k]) {
				return out, ErrRead
			}
			if snow {
				names = append(names, `"`+c[k]+`"`)
			} else {
				names = append(names, "`"+c[k]+"`")
			}
		}
		if !fluxIdentifier.MatchString(c["warehouse"]) {
			return out, ErrRead
		}
		n, e := integer(p["limit"], 100, 1000)
		if e != nil || n == 0 {
			return out, ErrRead
		}
		stmt := "SELECT * FROM " + strings.Join(names, ".") + " LIMIT " + strconv.Itoa(n)
		var body map[string]any
		if snow {
			body = map[string]any{"statement": stmt, "warehouse": c["warehouse"], "timeout": 10}
		} else {
			body = map[string]any{"warehouse_id": c["warehouse"], "statement": stmt, "wait_timeout": "0s", "disposition": "INLINE", "format": "JSON_ARRAY", "row_limit": n, "byte_limit": 262144}
		}
		out.Body, _ = json.Marshal(body)
	case "influxdb-v1", "influxdb-v2":
		if op == "health" || op == "ping" {
			if len(p) > 0 {
				return out, ErrRead
			}
			out.Path = op
			return out, nil
		}
		if op != "range" || !allowedArgs(p, "start", "stop", "limit") {
			return out, ErrRead
		}
		start, e := time.Parse(time.RFC3339Nano, p["start"])
		if e != nil {
			return out, ErrRead
		}
		stop, e := time.Parse(time.RFC3339Nano, p["stop"])
		if e != nil || !start.Before(stop) || stop.Sub(start) > 31*24*time.Hour || !fluxIdentifier.MatchString(c["measurement"]) {
			return out, ErrRead
		}
		n, e := integer(p["limit"], 100, 1000)
		if e != nil || n == 0 {
			return out, ErrRead
		}
		a, b := start.UTC().Format(time.RFC3339Nano), stop.UTC().Format(time.RFC3339Nano)
		if profile == "influxdb-v1" {
			if !fluxIdentifier.MatchString(c["database"]) {
				return out, ErrRead
			}
			out.Path = "query"
			out.Query.Set("db", c["database"])
			out.Query.Set("q", fmt.Sprintf(`SELECT * FROM "%s" WHERE time >= '%s' AND time < '%s' LIMIT %d`, c["measurement"], a, b, n))
			return out, nil
		}
		if !fluxIdentifier.MatchString(c["bucket"]) || c["org"] == "" {
			return out, ErrRead
		}
		out.Path = "api/v2/query"
		out.Query.Set("org", c["org"])
		out.Headers["Accept"] = "application/csv"
		flux := fmt.Sprintf(`from(bucket: "%s") |> range(start: %s, stop: %s) |> filter(fn: (r) => r._measurement == "%s") |> group() |> limit(n: %d)`, c["bucket"], a, b, c["measurement"], n)
		out.Body, _ = json.Marshal(map[string]any{"query": flux, "type": "flux", "dialect": map[string]any{"annotations": []string{"datatype", "group", "default"}}})
	default:
		return out, ErrRead
	}
	return out, nil
}

type objectEntry struct {
	Key      string `xml:"Key" json:"key"`
	Size     int64  `xml:"Size" json:"size"`
	ETag     string `xml:"ETag" json:"etag"`
	Modified string `xml:"LastModified" json:"lastModified"`
}

func DecodeData(profile string, q url.Values, h http.Header, body []byte) (any, bool, error) {
	if profile == "influxdb-v2" && q.Has("org") {
		r := csv.NewReader(strings.NewReader(string(body)))
		r.FieldsPerRecord = -1
		var columns, defaults, types []string
		fieldTypes := map[string]map[string]string{}
		rows := []map[string]string{}
		for {
			line, e := r.Read()
			if e == io.EOF {
				break
			}
			if e != nil || len(line) > 512 {
				return nil, true, ErrRead
			}
			if len(line) == 0 {
				continue
			}
			if strings.HasPrefix(line[0], "#") {
				columns = nil
				if line[0] == "#datatype" {
					types = line
				}
				if line[0] == "#default" {
					defaults = line
				}
				continue
			}
			if columns == nil {
				columns = line
				continue
			}
			if len(line) != len(columns) {
				return nil, true, ErrRead
			}
			out := map[string]string{}
			for i, k := range columns {
				if i == 0 || k == "" {
					continue
				}
				v := line[i]
				if v == "" && i < len(defaults) {
					v = defaults[i]
				}
				out[k] = v
			}
			if out["error"] != "" {
				return nil, true, ErrRead
			}
			if _, ok := fieldTypes[out["table"]]; !ok {
				set := map[string]string{}
				for i, name := range columns {
					if i > 0 && name != "" && i < len(types) {
						set[name] = types[i]
					}
				}
				fieldTypes[out["table"]] = set
			}
			if len(rows) >= 1000 {
				return nil, true, ErrRead
			}
			rows = append(rows, out)
		}
		return map[string]any{"rows": rows, "columnTypes": fieldTypes}, true, nil
	}
	if profile != "amazon-s3" && profile != "azure-blob" {
		return nil, false, nil
	}
	if q.Has("list-type") || q.Get("comp") == "list" {
		var list struct {
			XMLName xml.Name
			S3      []objectEntry `xml:"Contents"`
			Next    string        `xml:"NextContinuationToken"`
			Marker  string        `xml:"NextMarker"`
			Blobs   []struct {
				Name     string `xml:"Name"`
				Size     int64  `xml:"Properties>Content-Length"`
				ETag     string `xml:"Properties>Etag"`
				Modified string `xml:"Properties>Last-Modified"`
			} `xml:"Blobs>Blob"`
		}
		if e := xml.Unmarshal(body, &list); e != nil {
			return nil, true, ErrRead
		}
		if profile == "amazon-s3" && list.XMLName.Local != "ListBucketResult" || profile == "azure-blob" && list.XMLName.Local != "EnumerationResults" {
			return nil, true, ErrRead
		}
		items := list.S3
		if items == nil {
			items = []objectEntry{}
		}
		next := list.Next
		if profile == "azure-blob" {
			for _, b := range list.Blobs {
				items = append(items, objectEntry{b.Name, b.Size, b.ETag, b.Modified})
			}
			next = list.Marker
		}
		return map[string]any{"objects": items, "nextCursor": next}, true, nil
	}
	if len(body) > 262144 {
		return nil, true, ErrRead
	}
	return map[string]any{"encoding": "base64", "content": base64.StdEncoding.EncodeToString(body), "bytes": len(body), "contentRange": h.Get("Content-Range"), "etag": h.Get("ETag"), "contentType": h.Get("Content-Type"), "version": h.Get("x-amz-version-id") + h.Get("x-ms-version-id")}, true, nil
}
