package readprofiles

import (
	"bytes"
	_ "embed"
	"encoding/base64"
	"encoding/json"
	"encoding/xml"
	"errors"
	"fmt"
	"maps"
	"net/http"
	"net/url"
	"regexp"
	"slices"
	"strings"
	"time"
)

// Mutation is bound and authorized as its own native resource. Operation IDs,
// methods and path templates come from the adapter, never from the Stream.
type Mutation struct{ ID, Name, Method, Path, Encoding string }

//go:embed mutations.json
var mutationJSON []byte
var mutations = func() map[string][]Mutation {
	var records map[string][]Mutation
	if err := json.Unmarshal(mutationJSON, &records); err != nil {
		panic(err)
	}
	return records
}()
var ErrMutation = errors.New("invalid native write operation or input")

// Outlook message IDs can contain base64 alphabet characters and trailing padding.
var graphMessageID = regexp.MustCompile(`^[A-Za-z0-9_+-]{1,512}={0,2}$`)
var safeSegment = regexp.MustCompile(`^[A-Za-z0-9_][A-Za-z0-9_.~-]{0,255}$`)

func Mutations(id string) []Mutation { return slices.Clone(mutations[id]) }
func MutationByID(profile, id string) (Mutation, bool) {
	for _, m := range mutations[profile] {
		if id == m.ID {
			return m, true
		}
	}
	return Mutation{}, false
}
func (m Mutation) Parameter() string {
	key, site := strings.CutPrefix(m.Path, "@")
	if !site {
		return ""
	}
	key, _, _ = strings.Cut(key, "/")
	return key
}
func (m Mutation) Available(c map[string]string) bool {
	if key := m.Parameter(); key != "" {
		_, err := BindPath("@"+key, c)
		return err == nil
	}
	return true
}
func withWriteParameters(profiles []Profile) []Profile {
	for i, p := range profiles {
		for _, m := range mutations[p.ID] {
			if k := m.Parameter(); k != "" && !slices.Contains(profiles[i].Parameters, k) {
				profiles[i].Parameters = append(profiles[i].Parameters, k)
			}
		}
	}
	return profiles
}

type WriteRequest struct {
	Path    string
	Query   url.Values
	Headers map[string]string
	Body    []byte
}

func buildWritePath(profile string, m Mutation, c, args map[string]string) (string, error) {
	path := m.Path
	if key := m.Parameter(); key != "" {
		base, err := BindPath("@"+key, c)
		if err != nil {
			return "", err
		}
		path = base + strings.TrimPrefix(path, "@"+key)
	}
	if strings.Contains(path, "{id}") {
		id := args["id"]
		if !safeSegment.MatchString(id) && !(profile == "microsoft-outlook" && graphMessageID.MatchString(id)) {
			return "", ErrMutation
		}
		path = strings.ReplaceAll(path, "{id}", url.PathEscape(id))
	}
	return path, nil
}
func (m Mutation) Build(profile string, c, args, headers map[string]string, data json.RawMessage) (WriteRequest, error) {
	out := WriteRequest{Headers: map[string]string{}, Query: url.Values{}}
	if m.Encoding != "empty" && len(data) == 0 || len(data) > 1<<20 || len(data) > 0 && !json.Valid(data) {
		return out, ErrMutation
	}
	if len(headers) > 1 {
		return out, ErrMutation
	}
	for k, val := range headers {
		if !strings.EqualFold(k, "If-Match") && !strings.EqualFold(k, "If-None-Match") || val == "" || len(val) > 256 || strings.ContainsAny(val, "\r\n\x00") {
			return out, ErrMutation
		}
		out.Headers[http.CanonicalHeaderKey(k)] = val
	}
	var err error
	out.Path, err = buildWritePath(profile, m, c, args)
	if err != nil {
		return out, err
	}
	var allowed []string
	if strings.Contains(m.Path, "{id}") {
		allowed = append(allowed, "id")
	}
	switch m.Encoding {
	case "object":
		allowed = append(allowed, "key")
	case "asset-xml":
		allowed = append(allowed, "type", "device")
	case "emaint":
		if m.ID == "update-work-order" {
			allowed = append(allowed, "id")
		}
	}
	if !allowedArgs(args, allowed...) {
		return out, ErrMutation
	}
	if m.Encoding == "if-match" && out.Headers["If-Match"] == "" {
		return out, ErrMutation
	}
	out.Headers["Content-Type"] = "application/json"
	switch m.Encoding {
	case "empty":
		if len(data) != 0 {
			return out, ErrMutation
		}
		delete(out.Headers, "Content-Type")
	case "", "if-match", "sheets":
		b := bytes.TrimSpace(data)
		if b[0] != '{' && !(profile == "aveva-data-hub" && b[0] == '[') {
			return out, ErrMutation
		}
		if m.Encoding == "sheets" {
			out.Query.Set("valueInputOption", "RAW")
		}
		out.Body = data
	case "form", "query", "rapid":
		var fields map[string]string
		if json.Unmarshal(data, &fields) != nil || len(fields) == 0 || len(fields) > 128 {
			return out, ErrMutation
		}
		values := url.Values{}
		for k, v := range fields {
			if !safeSegment.MatchString(k) || len(v) > 65536 {
				return out, ErrMutation
			}
			values.Set(k, v)
		}
		if m.Encoding == "rapid" {
			if len(fields) != 1 || !values.Has("value") {
				return out, ErrMutation
			}
			out.Query.Set("action", "set")
		}
		if m.Encoding == "query" {
			allowed := []string{"name", "desc", "closed", "defaultLists", "defaultLabels", "idOrganization", "prefs_permissionLevel"}
			for k := range values {
				if !slices.Contains(allowed, k) {
					return out, ErrMutation
				}
			}
			out.Query = values
			delete(out.Headers, "Content-Type")
		} else {
			out.Headers["Content-Type"] = "application/x-www-form-urlencoded"
			out.Body = []byte(values.Encode())
		}
	case "asset-xml":
		var text string
		if json.Unmarshal(data, &text) != nil || len(text) == 0 || !safeSegment.MatchString(args["type"]) {
			return out, ErrMutation
		}
		var asset struct {
			XMLName xml.Name
			ID      string `xml:"assetId,attr"`
		}
		if xml.Unmarshal([]byte(text), &asset) != nil || asset.XMLName.Local != args["type"] || asset.ID != "" && asset.ID != args["id"] {
			return out, ErrMutation
		}
		out.Query.Set("type", args["type"])
		if dev := args["device"]; dev != "" {
			if !safeSegment.MatchString(dev) {
				return out, ErrMutation
			}
			out.Query.Set("device", dev)
		}
		out.Headers["Content-Type"] = "application/xml"
		out.Body = []byte(text)
	case "object":
		read, e := BuildData(profile, "object", c, map[string]string{"key": args["key"]})
		if e != nil {
			return out, e
		}
		var encoded *string
		if json.Unmarshal(data, &encoded) != nil || encoded == nil {
			return out, ErrMutation
		}
		b, e := base64.StdEncoding.Strict().DecodeString(*encoded)
		if e != nil {
			return out, ErrMutation
		}
		out.Path = read.Path
		out.Body = b
		out.Headers["Content-Type"] = "application/octet-stream"
		if profile == "azure-blob" {
			out.Headers["x-ms-blob-type"] = "BlockBlob"
			out.Headers["x-ms-version"] = "2023-11-03"
		}
	case "bigquery", "sql", "influx":
		return m.dataWrite(profile, c, data, out)
	default:
		var v map[string]json.RawMessage
		if json.Unmarshal(data, &v) != nil || len(v) == 0 {
			return out, ErrMutation
		}
		var body any
		switch m.Encoding {
		case "sf-person", "sf-employment":
			entity := "PerPerson"
			if m.Encoding == "sf-employment" {
				entity = "EmpEmployment"
			}
			if _, ok := v["__metadata"]; ok {
				return out, ErrMutation
			}
			v["__metadata"], _ = json.Marshal(map[string]string{"uri": entity})
			body = v
		case "emaint":
			payload := map[string]any{"table": "WORK", "payload": v}
			if m.ID == "update-work-order" {
				if !safeSegment.MatchString(args["id"]) {
					return out, ErrMutation
				}
				payload["id"] = args["id"]
			}
			body = payload
		case "monday", "monday-update", "duro-create", "duro-update":
			query := map[string]string{
				"monday":        "mutation($board:ID!,$name:String!){create_item(board_id:$board,item_name:$name){id}}",
				"monday-update": "mutation($board:ID!,$item:ID!,$values:JSON!){change_multiple_column_values(board_id:$board,item_id:$item,column_values:$values){id}}",
				"duro-create":   "mutation($inputs:[CreateComponentInput!]!){component{create(inputs:$inputs){id name version}}}",
				"duro-update":   "mutation($inputs:[UpdateComponentInput!]!){component{update(inputs:$inputs){id name version}}}",
			}[m.Encoding]
			body = map[string]any{"query": query, "variables": v}
		case "i3x":
			if !safeSetting(c["elementId"]) || v["value"] == nil {
				return out, ErrMutation
			}
			if m.ID == "write-history" {
				var stamp time.Time
				var quality string
				if json.Unmarshal(v["timestamp"], &stamp) != nil || stamp.IsZero() || json.Unmarshal(v["quality"], &quality) != nil || quality == "" {
					return out, ErrMutation
				}
			}
			body = map[string]any{"updates": []any{map[string]any{"elementId": c["elementId"], "value": v}}}
		case "sitewise":
			if !statementID.MatchString(c["assetId"]) || !statementID.MatchString(c["propertyId"]) || len(v) != 2 {
				return out, ErrMutation
			}
			var id string
			var values []json.RawMessage
			if json.Unmarshal(v["entryId"], &id) != nil || !safeSegment.MatchString(id) || json.Unmarshal(v["propertyValues"], &values) != nil || len(values) < 1 || len(values) > 10 {
				return out, ErrMutation
			}
			body = map[string]any{"entries": []any{map[string]any{"assetId": c["assetId"], "propertyId": c["propertyId"], "entryId": id, "propertyValues": values}}}
		default:
			return out, fmt.Errorf("%w: unknown encoding", ErrMutation)
		}
		out.Body, err = json.Marshal(body)
	}
	return out, err
}

func sortedKeys[T any](v map[string]T) []string { return slices.Sorted(maps.Keys(v)) }
