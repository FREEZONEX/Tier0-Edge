package sourcestream

import (
	"context"
	"encoding/hex"
	"encoding/json"
	"strconv"
	"strings"

	"backend/internal/domain/unsmeta"
	"backend/internal/streamexec"
)

type partitionedCollectorContextKey struct{}
type partitionedCollectorLaneKey struct{}

func WithPartitionedCollector(ctx context.Context) context.Context {
	return context.WithValue(ctx, partitionedCollectorContextKey{}, true)
}

func WithPartitionedCollectorLane(ctx context.Context, lane int) context.Context {
	return context.WithValue(WithPartitionedCollector(ctx), partitionedCollectorLaneKey{}, lane)
}

func CollectorPointIdentity(raw RawInput) (string, bool) {
	if raw.SourceID <= 0 || !strings.HasPrefix(raw.Input.ResourceRef, "opcua:") {
		return "", false
	}
	data, rawJSON := raw.Input.Data.(json.RawMessage)
	// JSON string escaping can expand a byte to six bytes; larger inputs keep
	// the original marshal-and-size check before the partition decision.
	if !rawJSON || len(data) > streamexec.MaxJSONBytes/6 {
		var err error
		data, err = json.Marshal(raw.Input.Data)
		if err != nil {
			return "", false
		}
	}
	if len(data) == 0 || len(data) > streamexec.MaxJSONBytes {
		return "", false
	}
	var input struct {
		RecordID string `json:"recordId"`
	}
	if json.Unmarshal(data, &input) != nil || len(input.RecordID) != 64 || strings.ToLower(input.RecordID) != input.RecordID {
		return "", false
	}
	digest, err := hex.DecodeString(input.RecordID)
	if err != nil || len(digest) != 32 {
		return "", false
	}
	return input.RecordID, true
}

func collectorPartitionWritesMatch(raws []RawInput, commits []unsmeta.SourceSampleCommit) bool {
	if len(raws) == 0 || len(raws) != len(commits) {
		return false
	}
	for i, raw := range raws {
		id, ok := CollectorPointIdentity(raw)
		if !ok {
			return false
		}
		for _, write := range commits[i].Batch.Writes {
			if write.Value.RecordID != id || write.Value.Sample == nil || write.CloudTarget != nil || write.TopicID != "" {
				return false
			}
		}
	}
	return true
}

func CanPartitionCollectorPlan(plan ExecutionPlan) bool {
	if plan.pointMQTT != nil {
		return plan.pointMQTT.partitioned
	}
	if plan.Entry == nil || plan.SourceID <= 0 || plan.SourceRevision <= 0 || len(plan.Entry.ResourceRefs) == 0 {
		return false
	}
	for _, ref := range plan.Entry.ResourceRefs {
		if !strings.HasPrefix(ref, "opcua:") || len(ref) <= len("opcua:") || strings.ContainsAny(ref, "+#") {
			return false
		}
	}
	binding := plan.programSourceBinding()
	var identity bool
	if binding.Target != nil || binding.SourceID != strconv.FormatInt(plan.SourceID, 10) || binding.ConfigRevision != plan.SourceRevision ||
		json.Unmarshal(binding.Acquisition["pointIdentity"], &identity) != nil || !identity {
		return false
	}
	if IsBatchableSourcePlan(plan) {
		return streamexec.PointKeyedSourceProgram(plan.Definition.Script.Code)
	}
	if !isDeferredMQTTPotentialPlan(plan) {
		return false
	}
	for alias, source := range plan.Definition.sourceAliases() {
		if source.ID != strconv.FormatInt(plan.SourceID, 10) && streamexec.PointKeyedDeferredMQTTProgram(plan.Definition.Script.Code, map[string]bool{alias: true}) {
			return true
		}
	}
	return false
}
