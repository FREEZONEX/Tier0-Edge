package readprofiles

import (
	"encoding/json"
	"math"
	"strconv"
)

// Pagination returns a native link or query changes to merge into the original
// request. Cursor-based APIs may require the original time and asset filters.
func Pagination(profile string, data any) map[string]any {
	row, ok := data.(map[string]any)
	if !ok {
		return nil
	}
	switch profile {
	case "amazon-s3", "azure-blob":
		if cursor, ok := row["nextCursor"].(string); ok && cursor != "" {
			return map[string]any{"params": map[string]string{"cursor": cursor}}
		}
	case "amazon-redshift", "google-bigquery":
		key := "pageToken"
		if profile == "amazon-redshift" {
			key = "NextToken"
		}
		if cursor, ok := row[key].(string); ok && cursor != "" {
			return map[string]any{"params": map[string]string{"cursor": cursor}}
		}
	case "google-drive", "jira-cloud", "airtable", "cognite":
		field := map[string]string{"google-drive": "nextPageToken", "jira-cloud": "nextPageToken", "airtable": "offset", "cognite": "nextCursor"}[profile]
		key := map[string]string{"google-drive": "pageToken", "jira-cloud": "nextPageToken", "airtable": "offset", "cognite": "cursor"}[profile]
		if v, ok := row[field].(string); ok && v != "" {
			return map[string]any{"query": map[string]string{key: v}}
		}
	case "aws-iot-sitewise":
		if v, ok := row["nextToken"].(string); ok && v != "" {
			return map[string]any{"params": map[string]string{"cursor": v}}
		}
	case "asana":
		if page, ok := row["next_page"].(map[string]any); ok {
			if v, ok := page["offset"].(string); ok && v != "" {
				return map[string]any{"query": map[string]string{"offset": v}}
			}
		}
	case "maintainx":
		if cursor, ok := row["nextCursor"].(string); ok && cursor != "" {
			return map[string]any{"query": map[string]string{"cursor": cursor}}
		}
	case "oracle-fusion", "netsuite":
		if links, ok := row["links"].([]any); ok {
			for _, link := range links {
				v, _ := link.(map[string]any)
				if v["rel"] == "next" {
					if next, ok := v["href"].(string); ok && next != "" {
						return map[string]any{"next": next}
					}
				}
			}
		}
		if row["hasMore"] == true {
			offset, ok1 := nonnegative(row["offset"])
			count, ok2 := nonnegative(row["count"])
			if ok1 && ok2 && count > 0 && offset <= math.MaxInt64-count {
				return map[string]any{"query": map[string]string{"offset": strconv.FormatInt(offset+count, 10)}}
			}
		}
	}
	return nil
}
func nonnegative(v any) (int64, bool) {
	switch n := v.(type) {
	case int64:
		return n, n >= 0
	case json.Number:
		i, err := n.Int64()
		return i, err == nil && i >= 0
	}
	return 0, false
}
