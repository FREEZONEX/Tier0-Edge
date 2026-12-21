package sourcestream

import (
	"backend/internal/repo"
	"context"
	"encoding/json"
	"strconv"
	"time"
)

// 诊断只投影持久事实；历史成功或本地接受不能冒充目标 Collection 已提交。
func (s *Service) Observation(ctx context.Context, id int64) (map[string]any, error) {
	observed, err := repo.NewSourceStreamRepo(ctx).ObserveStream(ctx, id, time.Now())
	if err != nil {
		return nil, err
	}
	state, stage := "noEvidence", "unknown"
	var latest any
	if observed.Stream.ActiveVersion <= 0 {
		state, stage = "notDeployed", "admission"
	} else if run := observed.Latest; run != nil {
		var summary map[string]any
		_ = json.Unmarshal([]byte(run.Summary), &summary)
		latest = map[string]any{"id": run.ID, "status": run.Status, "versionId": run.VersionID, "entryId": run.EntryID, "diagnosticAt": run.DiagnosticAt, "diagnosticCode": run.DiagnosticCode, "createdAt": run.CreatedAt, "error": publicRunError(run.Status, summary)}
		switch run.Status {
		case "unknown", "result-unknown":
			state, stage = "outcomeUnknown", "unknown"
		case "failed":
			state, stage = "executionFailed", "execution"
		case "partial-failure":
			state, stage = "commitBlocked", "commit"
		case "processing", "accepted", "pending", "computed", "partial":
			state, stage = "waiting", "execution"
		case "dropped":
			state, stage = "dropped", "complete"
		case "succeeded":
			if summary["commitScope"] == "localAcceptance" {
				state, stage = "localAccepted", "commit"
			} else if targets, ok := summary["targets"].([]any); ok && summary["phase"] == "uns-commit" {
				verified := true
				for _, target := range targets {
					row, ok := target.(map[string]any)
					if !ok || row["status"] != "succeeded" {
						verified = false
						break
					}
				}
				if verified {
					state, stage = "writeCommitted", "complete"
					if len(targets) == 0 {
						state = "zeroOutput"
					}
				}
			}
		}
	}
	if observed.SourceCommittedAt > 0 && (observed.Latest == nil || observed.SourceCommittedAt >= observed.Latest.CreatedAt) {
		latest = nil // Pure Source receipts have no durable Run.
		state, stage = "writeCommitted", "complete"
		if observed.SourceLocalAcceptance {
			state, stage = "localAccepted", "commit"
		} else if observed.SourceWriteCount == 0 {
			state = "zeroOutput"
		}
	}
	view, err := s.executionView(ctx, observed.Stream)
	if err != nil {
		return nil, err
	}
	if observed.OPCUAAcquisition != nil {
		view["opcuaAcquisition"] = observed.OPCUAAcquisition
	}
	view["window"] = map[string]int64{"from": observed.From, "to": observed.To}
	if observed.Stream.ActiveVersion > 0 {
		view["activity"] = observed.Activity
	}
	view["diagnostics"] = map[string]any{"release": strconv.FormatInt(observed.Stream.ActiveVersion, 10), "streamRevision": observed.Stream.Revision, "state": state, "stage": stage, "evidence": observed.Evidence, "latestRun": latest}
	return view, nil
}

func (s *Service) DiagnosticRecords(ctx context.Context, streamID, versionID int64, filter repo.StreamDiagnosticFilter, page, size int) (map[string]any, error) {
	r := repo.NewSourceStreamRepo(ctx)
	if _, err := r.Stream(ctx, streamID); err != nil {
		return nil, err
	}
	if filter.Group != nil {
		records, err := r.DiagnosticReceipts(ctx, streamID, versionID, filter, page, size)
		return map[string]any{"list": records.List, "total": records.Total, "group": records.Group}, err
	}
	rows, total, err := r.DiagnosticGroups(ctx, streamID, versionID, filter, page, size)
	return map[string]any{"list": rows, "total": total}, err
}
