package sourcestream

import (
	"context"
	"strconv"
	"time"

	"backend/internal/contextx"
	"backend/internal/repo"
	"backend/internal/streamexec"
)

type deferredMQTTDispatch struct {
	sourceID   int64
	revision   int64
	def        SourceDefinition
	credential Credential
	resource   string
	input      any
}

func (s *Service) prepareDeferredMQTTDispatch(ctx context.Context, streamID, versionID, inputSourceID int64, entryID string, call streamexec.ProgramCall) (deferredMQTTDispatch, error) {
	return s.prepareFencedDeferredMQTTDispatch(ctx, streamID, versionID, inputSourceID, entryID, call, nil, nil)
}

func (s *Service) prepareFencedDeferredMQTTDispatch(ctx context.Context, streamID, versionID, inputSourceID int64, entryID string, call streamexec.ProgramCall, verifiedVersion *repo.StreamVersion, point *pointMQTTBatch) (deferredMQTTDispatch, error) {
	var result deferredMQTTDispatch
	if s.runtime == nil || streamID <= 0 || versionID <= 0 || inputSourceID <= 0 || entryID == "" {
		return result, ErrUnavailable
	}
	if subject, ok := contextx.SubjectFrom(ctx); ok && !contextx.HasResource(subject, "uns.stream.execute") {
		return result, ErrForbidden
	}
	if err := checkControlExecution(ctx); err != nil {
		return result, err
	}
	r := repo.NewSourceStreamRepo(ctx)
	var version repo.StreamVersion
	var err error
	if verifiedVersion == nil {
		started := time.Now()
		stream, err := r.Stream(ctx, streamID)
		streamexec.ObservePhase(ctx, "deferred-auth-stream", started, 1)
		if err != nil || stream.Status != "enabled" {
			return result, ErrForbidden
		}
		started = time.Now()
		version, err = r.Version(ctx, streamID, versionID)
		streamexec.ObservePhase(ctx, "deferred-auth-version", started, 1)
		if err != nil || version.ActivatedAt <= 0 {
			return result, ErrForbidden
		}
	} else {
		version = *verifiedVersion
		if version.StreamID != streamID || version.ID != versionID || version.ActivatedAt <= 0 {
			return result, ErrForbidden
		}
	}
	started := time.Now()
	manifest, err := version.ProgramV2Manifest()
	if err != nil || len(manifest.Entries) != 1 || manifest.Entries[0].ID != entryID {
		return result, streamexec.ErrSourceDenied
	}
	id, err := strconv.ParseInt(call.SourceID, 10, 64)
	if err != nil || id <= 0 {
		return result, streamexec.ErrSourceDenied
	}
	var original repo.Source
	if point != nil {
		// The dispatch transaction has already locked the two Sources and
		// validated their contracts. The MQTT subscriber never writes a table.
		if verifiedVersion == nil || call.SourceAlias != "" {
			return result, streamexec.ErrSourceDenied
		}
		if err := s.checkPointMQTTTarget(ctx, version, manifest, point, call); err != nil {
			return result, err
		}
	} else {
		bindings, err := version.ProgramV2Bindings()
		if err != nil {
			return result, err
		}
		started = time.Now()
		err = repo.ValidateProgramV2Bindings(ctx, manifest, bindings)
		streamexec.ObservePhase(ctx, "deferred-auth-bindings", started, 1)
		if err != nil {
			return result, err
		}
		started = time.Now()
		sources, err := r.ProgramVersionSources(ctx, version)
		streamexec.ObservePhase(ctx, "deferred-auth-sources", started, 1)
		if err != nil {
			return result, err
		}
		started = time.Now()
		var description deferredProgramDescription
		allowed := deferredMQTTBatchCandidateWithDefinition(version, inputSourceID, sources, &description)
		streamexec.ObservePhase(ctx, "deferred-auth-candidate", started, 1)
		if len(allowed) != 1 {
			return result, streamexec.ErrSourceDenied
		}
		request := streamexec.ProgramRequest{Code: description.code, SourceAliases: description.aliases, EntryID: entryID, ExpectedManifest: &manifest, DeferredMQTTSources: allowed}
		if streamexec.ValidateDeferredMQTTPublishes(request, streamexec.ProgramResult{DeferredPublishes: []streamexec.ProgramCall{call}}) != nil {
			return result, streamexec.ErrSourceDenied
		}
		for _, source := range sources {
			if source.ID == id {
				original = source
				break
			}
		}
	}
	if err := s.checkAppRequestCall(ctx, version, entryID, call); err != nil {
		return result, err
	}
	started = time.Now()
	connection, credential, current, err := s.connectionSnapshot(ctx, id, nil)
	streamexec.ObservePhase(ctx, "deferred-auth-connection", started, 1)
	if err != nil {
		return result, err
	}
	if point != nil {
		if current.ID != id || current.ConfigRevision != point.targetRevision {
			return result, repo.ErrConflict
		}
	} else if current.ID != original.ID || current.ConfigRevision != original.ConfigRevision || current.Protocol != original.Protocol ||
		current.Builtin != original.Builtin || current.DesiredState != original.DesiredState || current.DeletedAt != original.DeletedAt ||
		current.Resources != original.Resources || current.Document != original.Document {
		return result, repo.ErrConflict
	}
	var resources []NativeResource
	if current.DecodeProgramResources(&resources) != nil {
		return result, streamexec.ErrSourceDenied
	}
	snapshots, err := version.Sources()
	if err != nil {
		return result, err
	}
	var frozenDeclared []string
	for _, snapshot := range snapshots {
		if snapshot.SourceID == id {
			frozenDeclared = snapshot.DeclaredResources
			break
		}
	}
	resource := deferredMQTTResolveResource(current, connection, resources, call.ResourceRef, frozenDeclared)
	if resource == nil {
		return result, streamexec.ErrSourceDenied
	}
	input, err := programV2Operation(connection, resource, call)
	if err != nil {
		return result, err
	}
	return deferredMQTTDispatch{sourceID: id, revision: current.ConfigRevision, def: connection, credential: credential, resource: resource.ID, input: input}, nil
}
