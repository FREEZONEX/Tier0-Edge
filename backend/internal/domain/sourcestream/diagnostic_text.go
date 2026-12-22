package sourcestream

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"regexp"

	"backend/internal/streamexec"
)

// Diagnostic text can include arbitrary driver output, JSON, headers or URLs.
// Keep this separate from business data: a field named "token" in an output
// must not change what the Stream writes.
const (
	secretName  = `(?i)(?:[\w-]*(?:password|passwd|passphrase|token|secret|api[-_]?key|private[-_]?key|access[-_]?key)|pwd|authorization|(?:set[-_]?)?cookie|signature|app_signature|sign|密码|令牌)`
	quotedValue = `"(?:\\.|[^"\\])*"|'(?:\\.|[^'\\])*'`
	redacted    = "[REDACTED]"
)

var (
	sensitiveField = regexp.MustCompile(`^` + secretName + `$`)
	sensitivePair  = regexp.MustCompile(`((?:\b` + secretName + `|密码|令牌)["']?[ \t]*[:=][ \t]*)(?:` + quotedValue + `|(?i:bearer|basic|token)[ \t]+(?:\[REDACTED\]|[^\s,;&}\]"\x27()]+)|\[REDACTED\]|[^\s,;&}\]"'()]+)`)
	cookieHeader   = regexp.MustCompile(`(?i)(\b(?:set-)?cookie["']?[ \t]*[:=][ \t]*)(?:` + quotedValue + `|[^\r\n]+)`)
	bearerValue    = regexp.MustCompile(`(?i)(\b(?:bearer|basic)\s+)([a-z0-9+/_.~=-]+)`)
	userInfo       = regexp.MustCompile(`(://[^\s/@:]*:)[^\s/@]+@`)
	privateKey     = regexp.MustCompile(`(?s)-----BEGIN [A-Z0-9 ]*PRIVATE KEY-----.*?(?:-----END [A-Z0-9 ]*PRIVATE KEY-----|$)`)
	jwtValue       = regexp.MustCompile(`\beyJ[\w-]+\.[\w-]+\.[\w-]+`)
)

func maskDiagnostic(text string) string {
	text = privateKey.ReplaceAllString(text, redacted)
	text = userInfo.ReplaceAllString(text, "${1}[REDACTED]@")
	text = cookieHeader.ReplaceAllString(text, "${1}[REDACTED]")
	text = bearerValue.ReplaceAllString(text, "${1}[REDACTED]")
	text = sensitivePair.ReplaceAllString(text, "${1}[REDACTED]")
	return jwtValue.ReplaceAllString(text, redacted)
}

// A script can log input.password without its field name. Collect those
// values for this invocation only, including values returned by host calls.
func diagnosticSecrets(raw json.RawMessage, values map[string]struct{}) {
	if len(raw) == 0 {
		return
	}
	var root any
	dec := json.NewDecoder(bytes.NewReader(raw))
	dec.UseNumber()
	if dec.Decode(&root) != nil {
		return
	}
	var walk func(any, bool)
	walk = func(v any, sensitive bool) {
		switch x := v.(type) {
		case map[string]any:
			for key, child := range x {
				walk(child, sensitive || sensitiveField.MatchString(key))
			}
		case []any:
			for _, child := range x {
				walk(child, sensitive)
			}
		case json.Number:
			if sensitive {
				values[x.String()] = struct{}{}
			}
		case string:
			if sensitive && x != "" {
				values[x] = struct{}{}
				if parts := bearerValue.FindStringSubmatch(x); len(parts) > 0 {
					values[parts[2]] = struct{}{}
				}
			}
		}
	}
	walk(root, false)
}

func (g *ProgramSecretGuard) observeData(raw json.RawMessage) {
	if g == nil || len(raw) == 0 || !sensitivePair.Match(raw) {
		return
	}
	values := map[string]struct{}{}
	diagnosticSecrets(raw, values)
	if len(values) == 0 {
		return
	}
	g.mu.Lock()
	defer g.mu.Unlock()
	for v := range values {
		g.diagnostics[v] = struct{}{}
	}
}

func (g *ProgramSecretGuard) observeCredential(c Credential) {
	if g == nil {
		return
	}
	g.mu.Lock()
	defer g.mu.Unlock()
	add := func(value string) {
		if value != "" {
			g.diagnostics[value] = struct{}{}
		}
	}
	add(c.Secret)
	for _, value := range c.Values {
		add(value)
	}
	if c.OAuth != nil {
		add(c.OAuth.AccessToken)
		add(c.OAuth.RefreshToken)
	}
}

func (g *ProgramSecretGuard) diagnosticRedactor(input json.RawMessage) func(string) string {
	values := map[string]struct{}{}
	diagnosticSecrets(input, values)
	if g != nil {
		g.mu.Lock()
		for value := range g.values {
			values[value] = struct{}{}
		}
		for value := range g.diagnostics {
			values[value] = struct{}{}
		}
		g.mu.Unlock()
	}
	if len(values) == 0 {
		return maskDiagnostic
	}
	replace := secretReplacer(values)
	return func(text string) string { return maskDiagnostic(replace.Replace(text)) }
}

func redactExecution(ctx context.Context, input json.RawMessage, logs []streamexec.Log, err error) {
	if len(logs) == 0 && err == nil {
		return
	}
	guard, _ := ctx.Value(programSecretGuardKey{}).(*ProgramSecretGuard)
	redact := guard.diagnosticRedactor(input)
	for i := range logs {
		logs[i].Message = redact(logs[i].Message)
	}
	if f := streamexec.ScriptFailureOf(err); f != nil {
		f.Message = redact(f.Message)
	}
	var observed observedProgramFailure
	if errors.As(err, &observed) && observed.hostError != nil {
		h := observed.hostError
		h.Message = redact(h.Message)
		h.Code = redact(h.Code)
	}
}

func addRunLogs(summary map[string]any, logs []streamexec.Log) {
	if len(logs) > 0 {
		summary["logs"] = logs
	}
}

// Keep the original error and HTTP status. Only expose the sanitized fields,
// never the raw error chain, request payload or uncommitted outputs.
type ExecutionDiagnostics struct {
	cause   error
	Logs    []streamexec.Log          `json:"logs,omitempty"`
	Failure *streamexec.ScriptFailure `json:"scriptFailure,omitempty"`
	Host    *RunError                 `json:"hostError,omitempty"`
}

func (e *ExecutionDiagnostics) Error() string { return e.cause.Error() }
func (e *ExecutionDiagnostics) Unwrap() error { return e.cause }

func withExecutionDiagnostics(err error, logs []streamexec.Log) error {
	d := &ExecutionDiagnostics{cause: err, Logs: logs, Failure: streamexec.ScriptFailureOf(err)}
	var observed observedProgramFailure
	if errors.As(err, &observed) {
		d.Host = observed.hostError
	}
	if d.Failure == nil && d.Host == nil && len(d.Logs) == 0 {
		return err
	}
	return d
}

// Read the same restricted set of fields for a first invocation and an
// idempotent replay. Never include request identity or script source.
func recordedDiagnostics(err error, summary string) error {
	d := &ExecutionDiagnostics{cause: err}
	if json.Unmarshal([]byte(summary), d) != nil {
		return err
	}
	if d.Host != nil {
		d.Host.Message = maskDiagnostic(d.Host.Message)
		d.Host.Code = maskDiagnostic(d.Host.Code)
	}
	if d.Failure == nil && d.Host == nil && len(d.Logs) == 0 {
		return err
	}
	return d
}
