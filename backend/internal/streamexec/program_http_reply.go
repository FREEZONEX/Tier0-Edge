package streamexec

import (
	"encoding/json"
	"strings"

	"github.com/dop251/goja"
	"golang.org/x/net/http/httpguts"
)

const HTTPReplyCallKind = "http.reply"

// ValidateHTTPReply shares the Cloud inbound HTTP response limits. It is used
// by both the worker and trusted host; no response headers are forwarded here.
func ValidateHTTPReply(raw json.RawMessage) error {
	const maxBody, maxHeaders, maxName, maxValue = 1024 * 1024, 32, 128, 8192
	var response struct {
		Status  int               `json:"status"`
		Headers map[string]string `json:"headers"`
		Body    json.RawMessage   `json:"body"`
	}
	if len(raw) > maxBody+maxHeaders*(maxName+maxValue) || json.Unmarshal(raw, &response) != nil || response.Status < 200 || response.Status > 599 || len(response.Headers) > maxHeaders {
		return ErrOutput
	}
	var text string
	body := response.Body
	if len(body) > 0 && body[0] == '"' && json.Unmarshal(body, &text) == nil {
		body = []byte(text)
	}
	if len(body) > maxBody {
		return ErrOutput
	}
	seen := map[string]bool{}
	for key, value := range response.Headers {
		if len(key) < 1 || len(key) > maxName || len(value) > maxValue || !httpguts.ValidHeaderFieldValue(value) {
			return ErrOutput
		}
		for _, char := range key {
			if !(char >= 'a' && char <= 'z' || char >= 'A' && char <= 'Z' || char >= '0' && char <= '9' || strings.ContainsRune("!#$%&'*+-.^_`|~", char)) {
				return ErrOutput
			}
		}
		canonical := strings.ToLower(key)
		if seen[canonical] {
			return ErrOutput
		}
		seen[canonical] = true
		switch canonical {
		case "set-cookie", "x-request-id", "connection", "transfer-encoding", "content-length", "upgrade", "proxy-authenticate", "proxy-authorization", "trailer", "keep-alive":
			return ErrOutput
		}
	}
	return nil
}

func (p *programVM) replyHTTP(entryID string) func(goja.FunctionCall) goja.Value {
	return func(call goja.FunctionCall) goja.Value {
		if p.registering || p.httpReplyAttempted || len(call.Arguments) != 1 {
			p.effectDenied = true
			p.fail("HTTP reply is available once per HTTP request")
		}
		p.httpReplyAttempted = true
		raw, err := p.encodeData(call.Argument(0), MaxProgramDataBytes)
		if err != nil || ValidateHTTPReply(raw) != nil {
			p.effectDenied = true
			p.fail("invalid HTTP reply")
		}
		return p.dispatch(ProgramCall{Kind: HTTPReplyCallKind, ResourceRef: entryID, Input: raw})
	}
}
