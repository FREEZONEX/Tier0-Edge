package readprofiles

import (
	"encoding/json"
	"fmt"
	"net/url"
	"regexp"
	"strconv"
)

var projectID = regexp.MustCompile(`^[a-z][a-z0-9-]{4,28}[a-z0-9]$`)
var workgroupName = regexp.MustCompile(`^[a-z0-9-]{3,63}$`)
var statementID = regexp.MustCompile(`^[a-f0-9]{8}(-[a-f0-9]{4}){3}-[a-f0-9]{12}$`)

func warehouseRead(profile, op string, c, p map[string]string) (DataOperation, error) {
	result := DataOperation{Headers: map[string]string{}, Query: url.Values{}}
	if profile == "google-bigquery" {
		if !projectID.MatchString(c["project"]) || !warehouseIdentifier.MatchString(c["dataset"]) || !warehouseIdentifier.MatchString(c["table"]) {
			return result, ErrRead
		}
		result.Path = "bigquery/v2/projects/" + c["project"] + "/datasets/" + c["dataset"] + "/tables/" + c["table"]
		if op == "schema" && len(p) == 0 {
			return result, nil
		}
		if op != "rows" || !allowedArgs(p, "limit", "cursor") {
			return result, ErrRead
		}
		limit, err := integer(p["limit"], 100, 1000)
		if err != nil || limit < 1 {
			return result, ErrRead
		}
		result.Path += "/data"
		result.Query.Set("maxResults", strconv.Itoa(limit))
		if token := p["cursor"]; token != "" {
			result.Query.Set("pageToken", token)
		}
		return result, nil
	}
	var action string
	args := map[string]any{}
	switch op {
	case "rows":
		if !allowedArgs(p, "limit") || !workgroupName.MatchString(c["workgroup"]) || !warehouseIdentifier.MatchString(c["schema"]) || !warehouseIdentifier.MatchString(c["table"]) || !warehouseIdentifier.MatchString(c["database"]) {
			return result, ErrRead
		}
		limit, err := integer(p["limit"], 100, 1000)
		if err != nil || limit < 1 {
			return result, ErrRead
		}
		args["Sql"] = fmt.Sprintf("SELECT * FROM \"%s\".\"%s\" LIMIT %d", c["schema"], c["table"], limit)
		args["Database"], args["WorkgroupName"] = c["database"], c["workgroup"]
		action = "ExecuteStatement"
	case "status", "result":
		if !allowedArgs(p, "id", "cursor") || !statementID.MatchString(p["id"]) {
			return result, ErrRead
		}
		args["Id"] = p["id"]
		action = "DescribeStatement"
		if op == "result" {
			action = "GetStatementResult"
		}
		if token := p["cursor"]; token != "" {
			if op != "result" {
				return result, ErrRead
			}
			args["NextToken"] = token
		}
	default:
		return result, ErrRead
	}
	result.Headers["X-Amz-Target"] = "RedshiftData." + action
	result.Headers["Content-Type"] = "application/x-amz-json-1.1"
	result.Body, _ = json.Marshal(args)
	return result, nil
}
