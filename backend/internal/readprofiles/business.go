package readprofiles

import (
	_ "embed"
	"encoding/json"
	"fmt"
	"net/http"
	"net/url"
	"strings"
	"time"
)

//go:embed business.json
var businessProfiles []byte

// Integration describes the service root independently of any tenant credentials.
type Integration struct {
	Profile
	EndpointHint, Reference string
}

var integrations = func() []Integration {
	var values []Integration
	if err := json.Unmarshal(businessProfiles, &values); err != nil {
		panic(err)
	}
	return values
}()

var rootsByProfile = func() map[string]string {
	roots := make(map[string]string, len(integrations))
	for _, entry := range integrations {
		roots[entry.ID] = entry.EndpointHint
	}
	return roots
}()

func ServiceRoot(profile string) string { return rootsByProfile[profile] }
func businessCatalog() []Profile {
	profiles := make([]Profile, len(integrations))
	for i, v := range integrations {
		profiles[i] = v.Profile
		profiles[i].Resources = append([]Resource(nil), v.Resources...)
		profiles[i].Parameters = append([]string(nil), v.Parameters...)
	}
	return profiles
}

func governedBusiness(id string) bool {
	switch id {
	case "monday", "duro", "emaint", "i3x", "aws-iot-sitewise":
		return true
	}
	return false
}
func businessPost(id, op string) bool {
	return id == "monday" || id == "duro" || id == "emaint" && op == "work-orders" || id == "i3x" && (op == "objects" || op == "value" || op == "history")
}
func businessRequest(id, op string, c, p map[string]string) (DataOperation, error) {
	d := DataOperation{Headers: map[string]string{}, Query: url.Values{}}
	profile, ok := Lookup(id)
	if !ok {
		return d, ErrRead
	}
	matched := false
	for _, r := range profile.Resources {
		if r.ID == op {
			d.Path = r.Path
			matched = true
			break
		}
	}
	if !matched {
		return d, ErrRead
	}
	var body any
	switch id {
	case "monday", "duro", "emaint":
		if !allowedArgs(p, "limit", "offset") {
			return d, ErrRead
		}
		n, e := integer(p["limit"], 25, 100)
		if e != nil || n < 1 {
			return d, ErrRead
		}
		offset, e := integer(p["offset"], 0, 1000000)
		if e != nil {
			return d, ErrRead
		}
		if id != "emaint" && p["offset"] != "" {
			return d, ErrRead
		}
		switch id {
		case "monday":
			body = map[string]any{"query": "query($n:Int!){boards(limit:$n){id name state}}", "variables": map[string]int{"n": n}}
		case "duro":
			body = map[string]any{"query": "query($n:Int!){component{findAll(filter:{categoryType:PART,isArchived:false},pagination:{first:$n}){edges{node{id name revisionValue version}}}}}", "variables": map[string]int{"n": n}}
		case "emaint":
			if op == "work-orders" {
				body = map[string]any{"table": "WORK", "columns": "WO,WO_TYPE,DATE_WO,ADDDATE,COMPID", "count": n, "offset": offset}
			} else if len(p) > 0 {
				return d, ErrRead
			}
		}
	case "i3x":
		if op == "info" || op == "types" {
			if len(p) > 0 {
				return d, ErrRead
			}
			return d, nil
		}
		if c["elementId"] == "" || len(c["elementId"]) > 512 {
			return d, ErrRead
		}
		payload := map[string]any{"elementIds": []string{c["elementId"]}}
		if op == "history" {
			if !allowedArgs(p, "start", "stop") {
				return d, ErrRead
			}
			start, e := time.Parse(time.RFC3339Nano, p["start"])
			stop, e2 := time.Parse(time.RFC3339Nano, p["stop"])
			if e != nil || e2 != nil || !start.Before(stop) || stop.Sub(start) > 31*24*time.Hour {
				return d, ErrRead
			}
			payload["startTime"], payload["endTime"] = p["start"], p["stop"]
		} else if len(p) > 0 {
			return d, ErrRead
		}
		body = payload
	case "aws-iot-sitewise":
		if op == "assets" {
			if !allowedArgs(p, "limit", "cursor") {
				return d, ErrRead
			}
			n, e := integer(p["limit"], 25, 250)
			if e != nil || n < 1 {
				return d, ErrRead
			}
			d.Query.Set("filter", "TOP_LEVEL")
			d.Query.Set("maxResults", fmt.Sprint(n))
			if p["cursor"] != "" {
				d.Query.Set("nextToken", p["cursor"])
			}
		} else {
			if len(p) != 0 || !statementID.MatchString(c["assetId"]) || !statementID.MatchString(c["propertyId"]) {
				return d, ErrRead
			}
			d.Query.Set("assetId", c["assetId"])
			d.Query.Set("propertyId", c["propertyId"])
		}
	default:
		return d, ErrRead
	}
	if body != nil {
		d.Body, _ = json.Marshal(body)
	}
	return d, nil
}

// A profile may require a provider-specific token header or an AWS signature.
// All secret fields come from the host's encrypted credential store.
func BusinessAuth(id string, r *http.Request, body []byte, settings, secrets map[string]string) (bool, error) {
	switch id {
	case "ptc-arena", "monday", "veeva-vault", "elabnext", "zerokey", "shippo", "openbom", "trello", "cetec-erp", "duro", "emaint", "aws-iot-sitewise":
		p, _ := Lookup(id)
		for _, key := range Keys(p) {
			if !safeCredential(secrets[key]) {
				return true, ErrRead
			}
		}
	default:
		return false, nil
	}
	token := secrets["token"]
	switch id {
	case "ptc-arena":
		r.Header.Del("Authorization")
		r.Header.Set("arena_session_id", token)
	case "monday", "veeva-vault", "elabnext":
		r.Header.Set("Authorization", token)
	case "zerokey":
		r.Header.Del("Authorization")
		r.Header.Set("X-API-KEY", token)
	case "shippo":
		r.Header.Set("Authorization", "ShippoToken "+token)
	case "openbom":
		r.Header.Del("Authorization")
		r.Header.Set("X-OpenBOM-AppKey", secrets["appKey"])
		r.Header.Set("X-OpenBOM-AccessToken", token)
	case "trello":
		if strings.ContainsAny(secrets["appKey"]+token, "\\\"\r\n") {
			return true, ErrRead
		}
		r.Header.Set("Authorization", fmt.Sprintf("OAuth oauth_consumer_key=\"%s\", oauth_token=\"%s\"", secrets["appKey"], token))
	case "cetec-erp":
		r.Header.Del("Authorization")
		q := r.URL.Query()
		q.Set("preshared_token", token)
		r.URL.RawQuery = q.Encode()
	case "duro":
		if !safeSetting(settings["organization"]) || !safeSetting(settings["library"]) {
			return true, ErrRead
		}
		r.Header.Del("Authorization")
		r.Header.Set("x-api-key", secrets["apiKey"])
		r.Header.Set("x-organization", settings["organization"])
		r.Header.Set("x-library", settings["library"])
	case "emaint":
		if !safeSetting(settings["userAgent"]) {
			return true, ErrRead
		}
		r.Header.Set("Authorization", "Bearer "+token)
		r.Header.Set("Xt-UserAgent", settings["userAgent"])
	case "aws-iot-sitewise":
		if r.Method != http.MethodGet && r.Method != http.MethodPost {
			return true, ErrRead
		}
		return true, signAWS(r, body, "iotsitewise", settings["region"], secrets["accessKeyId"], secrets["secretAccessKey"])
	default:
		return false, nil
	}
	return true, nil
}

func safeCredential(s string) bool { return s != "" && !strings.ContainsAny(s, "\r\n\x00") }
func safeSetting(s string) bool {
	return s != "" && len(s) <= 256 && !strings.ContainsAny(s, "\r\n\x00")
}
