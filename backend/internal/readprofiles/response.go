package readprofiles

import (
	"net/http"
	"regexp"
	"strconv"
)

var requestedRange = regexp.MustCompile(`^bytes=([0-9]+)-([0-9]+)$`)
var returnedRange = regexp.MustCompile(`^bytes ([0-9]+)-([0-9]+)/([0-9]+)$`)

// Ensure that a resume cannot append the beginning of an object again.
func ValidateObjectRange(profile, requested string, status int, headers http.Header, length int) error {
	if (profile != "amazon-s3" && profile != "azure-blob") || requested == "" || status < 200 || status >= 300 {
		return nil
	}
	bounds := requestedRange.FindStringSubmatch(requested)
	if len(bounds) != 3 {
		return ErrRead
	}
	start, e := strconv.ParseInt(bounds[1], 10, 64)
	end, e2 := strconv.ParseInt(bounds[2], 10, 64)
	if e != nil || e2 != nil || end < start || int64(length) > end-start+1 {
		return ErrRead
	}
	if status == 200 && start == 0 {
		return nil
	}
	parts := returnedRange.FindStringSubmatch(headers.Get("Content-Range"))
	if status != 206 || len(parts) != 4 {
		return ErrRead
	}
	first, e := strconv.ParseInt(parts[1], 10, 64)
	last, e2 := strconv.ParseInt(parts[2], 10, 64)
	total, e3 := strconv.ParseInt(parts[3], 10, 64)
	if e != nil || e2 != nil || e3 != nil || first != start || last != min(end, total-1) || last < first || last-first+1 != int64(length) {
		return ErrRead
	}
	return nil
}

// Some upstreams report native query failures in otherwise successful HTTP responses.
func DataFailure(profile string, value any) bool {
	row, ok := value.(map[string]any)
	if !ok {
		return false
	}
	read := func(k string) string { s, _ := row[k].(string); return s }
	switch profile {
	case "google-bigquery", "aws-iot-sitewise":
		for _, key := range []string{"insertErrors", "errorEntries"} {
			if entries, ok := row[key].([]any); ok && len(entries) > 0 {
				return true
			}
		}
	case "i3x":
		if ok, known := row["success"].(bool); known && !ok {
			return true
		}
	case "monday", "duro":
		errs, _ := row["errors"].([]any)
		return len(errs) > 0
	case "influxdb-v1":
		if row["error"] != nil {
			return true
		}
		values, _ := row["results"].([]any)
		for _, v := range values {
			r, _ := v.(map[string]any)
			if r["error"] != nil {
				return true
			}
		}
	case "databricks-sql":
		s, _ := row["status"].(map[string]any)
		return s["error"] != nil || s["state"] == "FAILED" || s["state"] == "CANCELED" || s["state"] == "CLOSED"
	case "snowflake-sql":
		state := read("sqlState")
		return state != "" && state != "00000" && state != "02000" && state != "090001"
	case "amazon-redshift":
		return read("Status") == "FAILED" || read("Status") == "ABORTED" || read("Error") != ""
	}
	return false
}
