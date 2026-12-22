package sourcestream

import (
	"context"
	"encoding/json"
	"strconv"
	"strings"

	"backend/internal/contextx"
	"backend/internal/repo"
)

type runCodeExcerpt struct {
	Start int      `json:"start"`
	Lines []string `json:"lines"`
}

func codeExcerpt(code string, line int) *runCodeExcerpt {
	if line < 1 || code == "" {
		return nil
	}
	source := strings.NewReplacer("\r\n", "\n", "\r", "\n", "\u2028", "\n", "\u2029", "\n").Replace(maskDiagnostic(code))
	rows := strings.Split(source, "\n")
	if line > len(rows) {
		return nil
	}
	start := max(1, line-1)
	return &runCodeExcerpt{Start: start, Lines: rows[start-1 : min(len(rows), line+1)]}
}

// The console detail route has the same view permission as the version history.
// Keep source code out of persisted receipts, lists and external execution responses.
func (s *Service) RunDetail(ctx context.Context, id string) (map[string]any, error) {
	view, err := s.Run(ctx, id)
	if err != nil {
		return view, err
	}
	AddRunSourceDiagnostics(ctx, view)
	return view, nil
}

// AddRunSourceDiagnostics requires the caller to authorize viewing the frozen
// script version and to check that the receipt belongs to the requested Stream.
func AddRunSourceDiagnostics(ctx context.Context, view map[string]any) {
	if view["error"] == nil {
		return
	}
	r := repo.NewSourceStreamRepo(ctx)
	diagnostics, _ := view["diagnostics"].(map[string]any)
	host, _ := diagnostics["hostError"].(*RunError)
	var callLine int
	if host != nil {
		callLine = host.CallLine
		subject, _ := contextx.SubjectFrom(ctx)
		if sourceID, e := strconv.ParseInt(host.SourceID, 10, 64); e == nil && contextx.HasResource(subject, "uns.source") {
			if source, e := r.Source(ctx, sourceID); e == nil {
				diagnostics["sourceName"] = source.Name
			}
		}
	}
	summary, _ := view["summary"].(map[string]any)
	failure, _ := summary["scriptFailure"].(map[string]any)
	line, _ := failure["line"].(float64)
	if line < 1 && callLine < 1 {
		return
	}
	streamID, _ := view["streamId"].(int64)
	versionID, _ := view["versionId"].(int64)
	version, err := r.Version(ctx, streamID, versionID)
	if err != nil {
		return
	}
	var doc struct {
		Script         ScriptDefinition `json:"script"`
		ResponseScript ScriptDefinition `json:"responseScript"`
	}
	if json.Unmarshal([]byte(version.Document), &doc) != nil {
		return
	}
	if snippet := codeExcerpt(doc.Script.Code, callLine); snippet != nil {
		view["callExcerpt"] = snippet
	}
	code := doc.Script.Code
	if summary["scriptPart"] == "response" {
		code = doc.ResponseScript.Code
	}
	if snippet := codeExcerpt(code, int(line)); snippet != nil {
		view["failureExcerpt"] = snippet
	}
}
