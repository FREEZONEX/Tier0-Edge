package sourcestream

import (
	"context"
	"encoding/json"
	"errors"
	"strconv"
	"time"

	"backend/internal/contextx"
	"backend/internal/repo"
	"backend/internal/streamexec"
)

// This preview stops at the trigger. It cannot execute actions or consume the
// live Stream's deadband/window state. Each point contributes at most one value.
func (s *Service) previewTags(ctx context.Context, def StreamDefinition, m streamexec.ProgramManifest, entry streamexec.ProgramEntry, mode json.RawMessage, legacyADS bool) (map[string]any, error) {
	subject, ok := contextx.SubjectFrom(ctx)
	if !ok || !contextx.HasResource(subject, "uns.stream.execute") ||
		!contextx.HasResource(subject, "uns.source.manage") || subject.AuthType == "apiKey" && subject.APIKeyPermission == "read_only" {
		return nil, ErrForbidden
	}
	var method string
	if json.Unmarshal(mode, &method) != nil || method != "poll" && method != "subscribe" {
		return nil, invalid("input.tagPreview", "invalid")
	}
	if len(m.Entries) != 1 || len(m.Sources) != 1 || len(m.Topics) != 0 ||
		entry.Kind != "source-event" || len(entry.ResourceRefs) == 0 || len(entry.ResourceRefs) > 64 || def.pointOutput == nil || len(def.pointOutput.Tags) == 0 || len(def.pointOutput.Tags) > 64 {
		return nil, invalid("input.tagPreview", "invalid")
	}
	binding := def.programSourceBinding(entry.SourceID, entry.SourceAlias)
	id, err := strconv.ParseInt(entry.SourceID, 10, 64)
	if err != nil || id <= 0 || binding.Target != nil || binding.ConfigRevision <= 0 {
		return nil, ErrForbidden
	}
	ctx, cancel := context.WithTimeout(ctx, 5*time.Second)
	defer cancel()
	source, cred, current, err := s.connectionSnapshot(ctx, id, nil)
	if err != nil {
		return nil, err
	}
	if binding.ConfigRevision != current.ConfigRevision {
		return nil, repo.ErrConflict
	}
	if string(source.Protocol) != current.Protocol || !source.SupportsPollingRound() || (legacyADS || method == "subscribe") && source.Protocol != ADS {
		return nil, ErrForbidden
	}
	plan := ExecutionPlan{ExecutionRef: ExecutionRef{SourceID: id, SourceRevision: current.ConfigRevision}, Definition: def, Entry: &entry, Manifest: &m}
	if err := plan.validatePointOutput(source); err != nil {
		return nil, err
	}
	conn, err := plan.programWatchSource(source)
	if err != nil {
		return nil, err
	}
	if source.Protocol == ADS {
		if conn.WatchIndustrial == nil || method == "subscribe" && conn.WatchIndustrial.Method != "subscribe" {
			return nil, ErrForbidden
		}
		conn.WatchIndustrial.Method = method
	}
	runtime, ok := s.runtime.(interface {
		PollOnce(context.Context, int64, RuntimeSource, Credential, func(SourceInput) error) error
		Watch(context.Context, int64, RuntimeSource, Credential, func(SourceInput) error) error
	})
	if !ok {
		return nil, ErrUnavailable
	}
	ctx = context.WithValue(ctx, watchConfigRevisionKey{}, current.ConfigRevision)
	out := plan.NewPointOutput()
	samples := map[string]any{}
	done := errors.New("point preview complete")
	emit := func(in SourceInput) error {
		tags := def.pointOutput.byResource[in.ResourceRef]
		if len(tags) == 0 || legacyADS && len(tags) != 1 {
			return ErrVendorResponse
		}
		key := tags[0].TagCode
		if legacyADS {
			key = in.ResourceRef
		}
		if _, seen := samples[key]; seen {
			return nil
		}
		events := out.process(in, time.UnixMilli(in.ReceivedAt), true)
		if len(events) != len(tags) {
			return ErrVendorResponse
		}
		for i, tag := range tags {
			key, raw := tag.TagCode, tag.rawValue(in.Data)
			if legacyADS {
				key, raw = in.ResourceRef, in.Data
			}
			samples[key] = map[string]any{"raw": raw, "data": events[i].Data}
		}
		if method == "subscribe" && len(samples) == len(def.pointOutput.Tags) {
			return done
		}
		return nil
	}
	if method == "subscribe" {
		err = runtime.Watch(ctx, id, conn, cred, emit)
		if errors.Is(err, done) || errors.Is(ctx.Err(), context.DeadlineExceeded) && errors.Is(err, context.DeadlineExceeded) {
			err = nil
		}
	} else {
		err = runtime.PollOnce(ctx, id, conn, cred, emit)
	}
	if err != nil {
		return nil, tagPreviewError(err)
	}
	if len(samples) == 0 {
		return nil, errors.New("SourceStream.runError.SOURCE_PREVIEW_NO_SAMPLE")
	}
	return map[string]any{"dryRun": true, "sideEffects": false, "externalRequests": true, "sourceInputMode": "live-read", "manifest": m, "entryId": entry.ID, "targets": []any{}, "result": map[string]any{"data": samples}}, nil
}

// Only expose known diagnostic keys. A native error can contain addresses,
// driver messages or untrusted device data.
func tagPreviewError(err error) error {
	switch {
	case errors.Is(err, ErrSourcePointRejected):
		return errors.New("SourceStream.pointRejected")
	case errors.Is(err, ErrSourceTransportDisconnected):
		return errors.New("SourceStream.runError.SOURCE_DEVICE_CONNECT_FAILED")
	case errors.Is(err, ErrUnavailable):
		return ErrUnavailable
	case errors.Is(err, ErrForbidden):
		return ErrForbidden
	case errors.Is(err, repo.ErrConflict):
		return repo.ErrConflict
	case errors.Is(err, context.Canceled):
		return context.Canceled
	}
	if d := SourceReadDiagnostic(err); d != nil {
		switch d.Code {
		case "SOURCE_READ_TIMEOUT", "SOURCE_CONNECTION_REFUSED", "SOURCE_DEVICE_CONNECT_FAILED", "SOURCE_PREVIEW_NO_SAMPLE":
			return errors.New("SourceStream.runError." + d.Code)
		}
	}
	return errors.New("SourceStream.runError.SOURCE_READ_FAILED")
}
