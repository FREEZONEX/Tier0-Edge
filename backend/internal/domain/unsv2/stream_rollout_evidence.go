package unsv2

import (
	"context"
	"encoding/json"
	"errors"
	"strconv"
	"strings"

	"backend/internal/contextx"
	"backend/internal/domain/unsmeta"
	"backend/internal/repo"

	"gorm.io/gorm"
)

// StreamRolloutEvidenceGet is an Edge-only read for one frozen release.
const StreamRolloutEvidenceGet = "streamRolloutEvidenceGet"

type streamRolloutEvidenceRequest struct {
	ID         string `json:"id"`
	TargetID   string `json:"targetId"`
	Generation string `json:"generation"`
}

func (s *Service) streamRolloutEvidence(ctx context.Context, raw json.RawMessage) (any, error) {
	subject, found := contextx.SubjectFrom(ctx)
	op, _ := fleetNativeOperation(StreamRolloutEvidenceGet)
	if !found || subject.FleetTask == nil || subject.FleetTask.Scope != "runtime.execute" || !ResourceAllowed(ctx, op) {
		return nil, problem("FORBIDDEN", "Stream evidence requires Fleet manage permission")
	}
	var req streamRolloutEvidenceRequest
	if err := Decode(raw, &req); err != nil {
		return nil, err
	}
	streamID, err := rolloutPositiveID(req.ID)
	if err != nil || !rolloutEvidenceText(req.TargetID, 128) || !rolloutEvidenceText(req.Generation, 128) {
		return nil, repo.ErrInvalidArgument
	}
	if repo.StreamHidden(ctx, streamID) {
		return nil, problem("FORBIDDEN", "Stream access restricted")
	}
	centerID := strings.TrimPrefix(subject.FleetTask.NodeID, "center:")
	binding, sample, err := repo.NewSourceStreamRepo(ctx).StreamRolloutEvidence(ctx,
		centerID, subject.FleetTask.GrantID, req.TargetID, req.Generation, streamID)
	if errors.Is(err, gorm.ErrRecordNotFound) {
		return map[string]any{"state": "unknown"}, nil
	}
	if err != nil {
		return nil, err
	}
	if sample.EventID == "" {
		return map[string]any{"state": "waiting"}, nil
	}
	return map[string]any{
		"state": "produced", "streamId": req.ID, "versionId": strconv.FormatInt(binding.VersionID, 10),
		"targetId": binding.TargetID, "generation": binding.Generation, "sourceId": strconv.FormatInt(binding.SourceID, 10),
		"entryId": binding.EntryID, "resourceRef": binding.ResourceRef, "collectionId": binding.CollectionID,
		"targetCollectionId": binding.TargetCollectionID, "recordId": binding.RecordID,
		"runId": sample.RunID, "ordinal": sample.Ordinal, "eventId": sample.EventID,
		"inputReceivedAt": sample.InputReceivedAt, "sampleTime": sample.SampleTime,
	}, nil
}

type fleetRolloutEvidenceBinding struct {
	TargetID           string `json:"targetId"`
	Generation         string `json:"generation"`
	SourceID           string `json:"sourceId"`
	EntryID            string `json:"entryId"`
	ResourceRef        string `json:"resourceRef"`
	CollectionID       string `json:"collectionId"`
	TargetCollectionID string `json:"targetCollectionId"`
	RecordID           string `json:"recordId"`
	SampleField        string `json:"sampleField"`
}

func fleetReleaseOperation(name string) bool {
	return name == "streamProgramDeploy" || name == "streamProgramRollback"
}

// Validate the native fields against the shared lifecycle schema and retain
// Fleet-specific fields in the signed request.
func validateFleetResourceRequest(op ResourceOperation, raw []byte) (map[string]json.RawMessage, error) {
	switch op.Name {
	case "sourceProbe":
		return validateFleetSourceProbeRequest(op, raw)
	case "streamProgramList":
		return validateFleetStreamProgramListRequest(op, raw)
	}
	if !fleetReleaseOperation(op.Name) {
		return validateResourceRequest(op, raw)
	}
	var request map[string]json.RawMessage
	if err := Decode(raw, &request); err != nil {
		return nil, err
	}
	binding, exists := request["rolloutEvidence"]
	if !exists {
		return validateResourceRequest(op, raw)
	}
	if _, err := decodeFleetRolloutBinding(binding); err != nil {
		return nil, err
	}
	delete(request, "rolloutEvidence")
	native, err := json.Marshal(request)
	if err != nil {
		return nil, err
	}
	fields, err := validateResourceRequest(op, native)
	if err == nil {
		fields["rolloutEvidence"] = binding
	}
	return fields, err
}

func decodeFleetRolloutBinding(raw json.RawMessage) (repo.StreamRolloutBinding, error) {
	var value fleetRolloutEvidenceBinding
	if err := Decode(raw, &value); err != nil {
		return repo.StreamRolloutBinding{}, err
	}
	sourceID, err := rolloutPositiveID(value.SourceID)
	if err != nil || !rolloutEvidenceText(value.TargetID, 128) || !rolloutEvidenceText(value.Generation, 128) ||
		!rolloutEvidenceText(value.EntryID, 128) || !rolloutEvidenceText(value.ResourceRef, 2048) ||
		!rolloutEvidenceText(value.SampleField, 128) || !unsmeta.ValidID(value.CollectionID) ||
		!unsmeta.ValidID(value.TargetCollectionID) || !unsmeta.ValidID(value.RecordID) {
		return repo.StreamRolloutBinding{}, invalid("rolloutEvidence", "valid frozen target and device signal required")
	}
	return repo.StreamRolloutBinding{
		TargetID: value.TargetID, Generation: value.Generation, SourceID: sourceID, EntryID: value.EntryID,
		ResourceRef: value.ResourceRef, CollectionID: value.CollectionID, TargetCollectionID: value.TargetCollectionID,
		RecordID: value.RecordID, SampleField: value.SampleField,
	}, nil
}

func rolloutEvidenceText(value string, maximum int) bool {
	return len(value) > 0 && len(value) <= maximum && strings.TrimSpace(value) == value && !strings.ContainsAny(value, "\r\n\t\x00")
}

func rolloutPositiveID(raw string) (int64, error) {
	value, err := strconv.ParseInt(raw, 10, 64)
	if err != nil || value < 1 || strconv.FormatInt(value, 10) != raw {
		return 0, repo.ErrInvalidArgument
	}
	return value, nil
}
