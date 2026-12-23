package sourcestream

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"math/big"
	"reflect"
	"sync/atomic"
	"time"

	"backend/internal/contextx"
	"backend/internal/streamexec"
)

const SampleTimeoutMs = 10000

// SampleTest runs in the existing bounded executor pool. Registration and
// execution share a deadline; neither stage is given an external I/O host.
// Metadata permission checks remain the same as ordinary program compilation.
func (s *Service) SampleTest(ctx context.Context, document, input json.RawMessage, entryID string) (map[string]any, error) {
	subject, ok := contextx.SubjectFrom(ctx)
	if !ok || !contextx.HasResource(subject, "uns.stream.manage") {
		return nil, ErrForbidden
	}
	if len(input) == 0 || len(input) > streamexec.MaxJSONBytes || !json.Valid(input) || len(entryID) == 0 || len(entryID) > 64 {
		return nil, invalid("input/entryId", "JSON sample and entry required")
	}
	if err := exactSampleJSON(input); err != nil {
		return nil, err
	}
	if len(document) == 0 || len(document) > streamexec.MaxProgramDataBytes {
		return nil, invalid("document", "invalidJSON")
	}
	def, _, err := parseDocument[StreamDefinition](document)
	if err != nil {
		return nil, err
	}
	if err = def.ValidateDraft(); err != nil {
		return nil, err
	}
	if s == nil {
		return nil, ErrUnavailable
	}
	executor, ok := s.executor.(programV2Executor)
	if !ok {
		return nil, ErrUnavailable
	}
	snapshot, _ := json.Marshal([]any{document, entryID, input})
	digest := sha256.Sum256(snapshot)
	finish := func(result streamexec.ProgramResult, code string) map[string]any {
		status := "completed"
		if code != "" {
			status = "failed"
		}
		outputs := make([]map[string]any, 0, len(result.Outputs))
		for _, output := range result.Outputs {
			value := map[string]any{"topicId": output.TopicID, "data": output.Data, "stage": "buffered"}
			if output.CollectionID != "" {
				value["collectionId"] = output.CollectionID
			}
			if output.Space != "" {
				value["space"] = output.Space
			}
			outputs = append(outputs, value)
		}
		logs := result.Logs
		if logs == nil {
			logs = []streamexec.Log{}
		}
		view := map[string]any{"status": status, "errorCode": code, "snapshot": hex.EncodeToString(digest[:]), "entryId": entryID,
			"data": result.Data, "writePreview": outputs, "logs": logs, "durationMs": result.DurationMs, "mode": "isolated-sample"}
		if result.ScriptFailure != nil {
			view["scriptFailure"] = result.ScriptFailure
		}
		return view
	}
	bounded, cancel := context.WithTimeout(ctx, SampleTimeoutMs*time.Millisecond)
	defer cancel()
	def.Script.TimeoutMs = min(def.Script.TimeoutMs, SampleTimeoutMs)
	if def.ProgramSources == nil && def.ProgramSourceBindings == nil {
		// An empty Cloud binding list is still authoritative; script literals
		// cannot invent Source authority for sample execution.
		def.ProgramSources = []ProgramSourceBinding{}
	}
	manifest, _, err := s.compileProgramV2(bounded, def, false)
	if err != nil {
		var validation *ValidationError
		if errors.As(err, &validation) && (validation.Field == "sources" || validation.Field == "sources.resources") {
			return finish(streamexec.ProgramResult{}, "SAMPLE_SOURCE_BINDING_INVALID"), nil
		}
		if isSampleExecutionError(err) {
			return finish(streamexec.ProgramResult{ScriptFailure: streamexec.ScriptFailureOf(err)}, sampleErrorCode(err)), nil
		}
		return nil, err
	}
	selected := streamexec.ProgramEntry{}
	for _, entry := range manifest.Entries {
		if entry.ID == entryID {
			selected = entry
			break
		}
	}
	if selected.ID == "" {
		return finish(streamexec.ProgramResult{}, "SAMPLE_ENTRY_NOT_FOUND"), nil
	}
	var blocked atomic.Bool
	_, checkpoint := withProgramCheckpoint(bounded, json.RawMessage(`null`))
	request := streamexec.ProgramRequest{CaptureLogs: true, SourceAliases: def.sourceAliases(), Code: def.Script.Code, TimeoutMs: def.Script.TimeoutMs,
		EntryID: entryID, Input: input, Context: def.pointContext(selected.SourceID, input, map[string]any{"sample": true}), ExpectedManifest: &manifest, AllowHTTPReply: selected.Kind == "http-request"}
	result, err := executor.ExecuteProgram(bounded, request, func(callCtx context.Context, call streamexec.ProgramCall) (json.RawMessage, error) {
		if request.AllowHTTPReply && call.Kind == streamexec.HTTPReplyCallKind && call.ResourceRef == entryID {
			if err := streamexec.ValidateHTTPReply(call.Input); err != nil {
				return nil, err
			}
			return json.RawMessage(`null`), nil
		}
		if call.Kind == "checkpoint.get" || call.Kind == "checkpoint.set" {
			// Pure sample-local buffering, never load or persist a checkpoint.
			return checkpoint.call(callCtx, call, "", entryID, true)
		}
		blocked.Store(true)
		return nil, streamexec.ErrSourceCall
	})
	redactExecution(ctx, input, result.Logs, err)
	if blocked.Load() {
		return finish(streamexec.ProgramResult{Logs: result.Logs}, "SAMPLE_EXTERNAL_IO_BLOCKED"), nil
	}
	if err != nil {
		return finish(streamexec.ProgramResult{Logs: result.Logs, ScriptFailure: streamexec.ScriptFailureOf(err)}, sampleErrorCode(err)), nil
	}
	if result.Error != "" || !reflect.DeepEqual(manifest, result.Manifest) || validateProgramV2Outputs(manifest, result) != nil || manifest.ValidateRequestEffects(entryID, result) != nil {
		return finish(streamexec.ProgramResult{Logs: result.Logs}, "SAMPLE_EXECUTION_FAILED"), nil
	}
	return finish(result, ""), nil
}

func isSampleExecutionError(err error) bool {
	for _, known := range []error{context.Canceled, context.DeadlineExceeded, streamexec.ErrTimeout, streamexec.ErrSyntax, streamexec.ErrInput, streamexec.ErrExecution, streamexec.ErrOutput, streamexec.ErrSourceDenied} {
		if errors.Is(err, known) {
			return true
		}
	}
	return false
}

func sampleErrorCode(err error) string {
	if errors.Is(err, streamexec.ErrSourceDenied) {
		return "SAMPLE_EXTERNAL_IO_BLOCKED"
	}
	if errors.Is(err, context.Canceled) {
		return "SAMPLE_CANCELLED"
	}
	if errors.Is(err, streamexec.ErrTimeout) || errors.Is(err, context.DeadlineExceeded) {
		return "SAMPLE_TIMEOUT"
	}
	return "SAMPLE_EXECUTION_FAILED"
}

// Cloud's JSON protocol rejects numbers changed by conversion into JavaScript.
func exactSampleJSON(raw json.RawMessage) error {
	decoder := json.NewDecoder(bytes.NewReader(raw))
	decoder.UseNumber()
	var value any
	if decoder.Decode(&value) != nil {
		return invalid("input", "invalidJSON")
	}
	var exact func(any) bool
	exact = func(value any) bool {
		switch value := value.(type) {
		case json.Number:
			rational, ok := new(big.Rat).SetString(value.String())
			if !ok || new(big.Rat).Abs(rational).Cmp(big.NewRat(9007199254740991, 1)) > 0 {
				return false
			}
			number, err := value.Float64()
			if err != nil {
				return false
			}
			raw, err := json.Marshal(number)
			if err != nil {
				return false
			}
			roundTrip, ok := new(big.Rat).SetString(string(raw))
			return ok && rational.Cmp(roundTrip) == 0
		case map[string]any:
			for _, child := range value {
				if !exact(child) {
					return false
				}
			}
		case []any:
			for _, child := range value {
				if !exact(child) {
					return false
				}
			}
		}
		return true
	}
	if !exact(value) {
		return invalid("input", "JSON number exceeds the exact cloud protocol range; use a schema-declared string")
	}
	return nil
}
