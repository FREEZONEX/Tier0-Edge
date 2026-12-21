package sourcestream

import (
	"context"
	"encoding/json"

	"backend/internal/repo"
)

// 读取持久投递结果，计算成功或本机受理不能替代云端提交回执。
func refreshCloudOutputSummary(ctx context.Context, runID string, summary map[string]any) error {
	targets, _ := summary["targets"].([]any)
	cloud := false
	for _, raw := range targets {
		target, _ := raw.(map[string]any)
		cloud = cloud || target["location"] == "cloud"
	}
	if !cloud {
		return nil
	}
	rows, err := repo.ProgramCloudOutputs(ctx, ctx, runID)
	if err != nil {
		return err
	}
	for _, row := range rows {
		var output repo.ProgramCloudEnvelope
		if json.Unmarshal(row.Payload, &output) != nil || output.RunID != runID || output.Ordinal < 0 || output.Ordinal >= len(targets) {
			return repo.ErrInvalidArgument
		}
		target, _ := targets[output.Ordinal].(map[string]any)
		if target["location"] != "cloud" || target["collectionId"] != output.Target.CollectionID {
			return repo.ErrConflict
		}
		target["eventId"], target["centerCommitted"] = row.EventID, row.Status == "done"
		target["status"] = "pendingUpload"
		if row.Status == "done" {
			target["status"] = "succeeded"
		} else if row.LastError != "" {
			code := cloudOutputErrorCode(row.LastError)
			target["errorCode"] = code
			if code != "CLOUD_OUTPUT_UNAVAILABLE" && code != "STREAM_OUTPUT_UNAVAILABLE" {
				target["status"] = "deliveryFailed"
			}
		}
	}
	all := len(targets) > 0
	for _, raw := range targets {
		target, _ := raw.(map[string]any)
		all = all && target["status"] == "succeeded"
	}
	if all {
		summary["commitScope"] = "cloudCommitted"
	}
	return nil
}

func cloudOutputErrorCode(code string) string {
	switch code {
	case "STREAM_OUTPUT_INVALID_REQUEST", "STREAM_OUTPUT_NODE_DENIED", "STREAM_OUTPUT_TARGET_DENIED", "STREAM_OUTPUT_EVENT_CONFLICT", "STREAM_OUTPUT_RECORD_CONFLICT", "STREAM_OUTPUT_CONFLICT", "STREAM_OUTPUT_TARGET_UNAVAILABLE", "STREAM_OUTPUT_SCHEMA_MISMATCH", "STREAM_OUTPUT_UNAVAILABLE":
		return code
	default:
		return "CLOUD_OUTPUT_UNAVAILABLE"
	}
}
