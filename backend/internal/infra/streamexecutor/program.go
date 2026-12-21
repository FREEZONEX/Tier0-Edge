package streamexecutor

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptrace"
	"strings"
	"sync/atomic"
	"time"

	"backend/internal/domain/sourcestream"
	"backend/internal/streamexec"
)

// ExecuteProgram uses the same isolated slots for registration, preview and execution.
// ExpectedManifest is a compiled version contract, not a caller-provided authorization grant.
func (c *Client) ExecuteProgram(parent context.Context, request streamexec.ProgramRequest, host streamexec.ProgramHost) (returned streamexec.ProgramResult, resultErr error) {
	if request.TimeoutMs < 1 || request.TimeoutMs > streamexec.MaxProgramTimeoutMs || len(request.Code) == 0 || len(request.Code) > streamexec.MaxCodeBytes || len(request.WorkerScope) > 256 {
		return streamexec.ProgramResult{}, streamexec.ErrInput
	}
	if !request.CheckOnly && request.ExpectedManifest == nil {
		return streamexec.ProgramResult{}, streamexec.ErrInput
	}
	// Waiting for an occupied slot is admission, not script execution. Keep it
	// bounded and cancelable without spending the next job's execution budget.
	queueCtx, queueCancel := context.WithTimeout(parent, streamexec.MaxExecutorTransportTimeout)
	started := time.Now()
	client, release, err := c.acquireScoped(queueCtx, request.WorkerScope)
	streamexec.ObservePhase(parent, "executor-wait", started, 1)
	queueCancel()
	if err != nil {
		return streamexec.ProgramResult{}, err
	}
	defer release()
	started = time.Now()
	defer func() { streamexec.ObservePhase(parent, "executor-exchange", started, 1) }()
	ctx, cancel := context.WithTimeout(parent, time.Duration(request.TimeoutMs)*time.Millisecond+streamexec.ExecutorTransportGrace)
	defer cancel()
	operationCtx, operationCancel := context.WithTimeout(parent, time.Duration(request.TimeoutMs)*time.Millisecond)
	defer operationCancel()
	reader, writer, closePipe := controlledPipe(ctx)
	defer closePipe()
	initial := make(chan error, 1)
	go func() {
		err := streamexec.WriteExchange(writer, streamexec.Exchange{Kind: "program-execute", ProgramRequest: &request})
		if err != nil {
			_ = writer.CloseWithError(err)
		}
		initial <- err
	}()
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, "http://executor/execute-controlled", reader)
	if err != nil {
		return streamexec.ProgramResult{}, err
	}
	req.Header.Set("Content-Type", "application/x-ndjson")
	var dispatched atomic.Bool
	req = req.WithContext(httptrace.WithClientTrace(ctx, &httptrace.ClientTrace{
		WroteHeaders: func() { dispatched.Store(true) },
	}))
	response, err := client.Do(req)
	if err != nil {
		if dispatched.Load() {
			return streamexec.ProgramResult{}, sourcestream.ErrUnknownResult
		}
		if ctx.Err() != nil {
			return streamexec.ProgramResult{}, errors.Join(sourcestream.ErrUnknownResult, streamexec.ErrTimeout)
		}
		return streamexec.ProgramResult{}, fmt.Errorf("%w: %v", sourcestream.ErrUnavailable, err)
	}
	defer response.Body.Close()
	if response.StatusCode != http.StatusOK {
		detail, _ := io.ReadAll(io.LimitReader(response.Body, 256))
		return streamexec.ProgramResult{}, fmt.Errorf("%w: status=%d body=%s", sourcestream.ErrUnavailable, response.StatusCode, strings.TrimSpace(string(detail)))
	}
	if err := <-initial; err != nil {
		return streamexec.ProgramResult{}, sourcestream.ErrUnknownResult
	}
	exchange := streamexec.NewExchangeReader(io.LimitReader(response.Body, streamexec.MaxProgramExchangeBytes))
	seen := map[int]bool{}
	var logs streamexec.ProgramLogBuffer
	defer func() {
		if resultErr != nil && request.CaptureLogs {
			returned.Logs = logs.Entries
		}
	}()
	httpReplySeen := false
	var httpReply json.RawMessage
	for {
		message, err := exchange.Read()
		// Charge the invocation up to receipt of its frame. EOF/slot release
		// happens after the result and uses the separate transport grace.
		// A result received late is still rejected before entering cleanup.
		if errors.Is(operationCtx.Err(), context.DeadlineExceeded) &&
			!(err == nil && message.Kind == "program-result" && message.ProgramResult.Error == streamexec.ErrTimeout.Error()) {
			// A transport deadline is not proof of a script failure. A pure
			// Source probe can safely retry; effectful executions must retain
			// their existing unknown-result fence. Only an explicit terminal
			// timeout from the child establishes a definitive script timeout.
			return streamexec.ProgramResult{}, errors.Join(sourcestream.ErrUnknownResult, streamexec.ErrTimeout)
		}
		if err == nil && message.Kind == "program-result" {
			if err := completeDuplex(writer, response.Body, func() error { _, err := exchange.Read(); return err }); err != nil {
				if ctx.Err() != nil {
					return streamexec.ProgramResult{}, errors.Join(sourcestream.ErrUnknownResult, streamexec.ErrTimeout)
				}
				return streamexec.ProgramResult{}, sourcestream.ErrUnknownResult
			}
		}
		if err != nil {
			if ctx.Err() != nil {
				return streamexec.ProgramResult{}, errors.Join(sourcestream.ErrUnknownResult, streamexec.ErrTimeout)
			}
			// Missing or corrupt IPC frames are not a terminal output validation
			// failure. The child may already have executed; preserve uncertainty
			// in the durable run and never replay this invocation automatically.
			return streamexec.ProgramResult{}, sourcestream.ErrUnknownResult
		}
		if message.Kind == "program-log" {
			if !request.CaptureLogs || request.CheckOnly || !logs.Append(*message.ProgramLog) {
				return streamexec.ProgramResult{}, streamexec.ErrOutput
			}
			continue
		}
		if message.Kind == "program-result" {
			result := *message.ProgramResult
			if result.Error != "" {
				return result, streamexec.WithScriptFailure(programResultError(result.Error), result.ScriptFailure)
			}
			if err := validateProgramResult(request, result); err != nil {
				return streamexec.ProgramResult{}, err
			}
			if len(httpReply) > 0 && !bytes.Equal(result.Data, httpReply) {
				return streamexec.ProgramResult{}, streamexec.ErrOutput
			}
			return result, nil
		}
		if request.CheckOnly || message.Kind != "program-call" || request.ExpectedManifest == nil ||
			seen[message.ProgramCall.ID] || !streamexec.AllowsProgramCall(*request.ExpectedManifest, *message.ProgramCall) {
			return streamexec.ProgramResult{}, streamexec.ErrSourceDenied
		}
		call := *message.ProgramCall
		if call.Kind == streamexec.HTTPReplyCallKind {
			if !request.AllowHTTPReply || httpReplySeen || call.ResourceRef != request.EntryID || streamexec.ValidateHTTPReply(call.Input) != nil {
				return streamexec.ProgramResult{}, streamexec.ErrSourceDenied
			}
			httpReplySeen = true
		}
		if request.ExpectedManifest.ReadOnlyRequest(request.EntryID) && !streamexec.ReadOnlyProgramCall(call) {
			return streamexec.ProgramResult{}, streamexec.ErrSourceDenied
		}
		seen[call.ID] = true
		reply := streamexec.SourceReply{ID: call.ID, Error: streamexec.ErrSourceCall.Error()}
		if host != nil {
			data, err := host(operationCtx, call)
			if errors.Is(operationCtx.Err(), context.DeadlineExceeded) {
				return streamexec.ProgramResult{}, errors.Join(sourcestream.ErrUnknownResult, streamexec.ErrTimeout)
			}
			if err == nil && len(data) > 0 && len(data) <= streamexec.MaxProgramDataBytes && json.Valid(data) {
				reply.Data, reply.Error = data, ""
				if call.Kind == streamexec.HTTPReplyCallKind {
					httpReply = append(json.RawMessage(nil), call.Input...)
				}
			}
		}
		if err := streamexec.WriteExchange(writer, streamexec.Exchange{Kind: "program-reply", ProgramReply: &reply}); err != nil {
			return streamexec.ProgramResult{}, sourcestream.ErrUnknownResult
		}
	}
}

func validateProgramResult(request streamexec.ProgramRequest, result streamexec.ProgramResult) error {
	raw, err := json.Marshal(result)
	if err != nil || len(raw) > streamexec.MaxProgramDataBytes {
		return streamexec.ErrOutput
	}
	if request.ExpectedManifest != nil {
		expected, _ := json.Marshal(request.ExpectedManifest)
		actual, _ := json.Marshal(result.Manifest)
		if string(expected) != string(actual) {
			return streamexec.ErrOutput
		}
	}
	return validateProgramResultEffects(request, result)
}

func validateCompactProgramResult(request streamexec.ProgramRequest, result streamexec.ProgramResult, manifest []byte) error {
	result.Manifest = streamexec.ProgramManifest{}
	raw, err := json.Marshal(result)
	if err != nil {
		return streamexec.ErrOutput
	}
	empty, err := json.Marshal(result.Manifest)
	if err != nil {
		return streamexec.ErrOutput
	}
	return validateCompactProgramResultWithEligibility(request, result, len(raw), len(empty), len(manifest), len(request.DeferredMQTTSources) == 0 || streamexec.DeferredMQTTEligible(request))
}

func validateCompactProgramResultWithEligibility(request streamexec.ProgramRequest, result streamexec.ProgramResult, resultBytes, emptyManifestBytes, manifestBytes int, eligible bool) error {
	if request.ExpectedManifest == nil || resultBytes-emptyManifestBytes+manifestBytes > streamexec.MaxProgramDataBytes {
		return streamexec.ErrOutput
	}
	result.Manifest = *request.ExpectedManifest
	return validateProgramResultEffectsWithEligibility(request, result, eligible)
}

func validateProgramResultEffects(request streamexec.ProgramRequest, result streamexec.ProgramResult) error {
	return validateProgramResultEffectsWithEligibility(request, result, len(request.DeferredMQTTSources) == 0 || streamexec.DeferredMQTTEligible(request))
}

func validateProgramResultEffectsWithEligibility(request streamexec.ProgramRequest, result streamexec.ProgramResult, eligible bool) error {
	if len(request.DeferredMQTTSources) > 0 && !eligible {
		return streamexec.ErrOutput
	}
	if streamexec.ValidateDeferredMQTTPublishes(request, result) != nil {
		return streamexec.ErrOutput
	}
	if request.CheckOnly && (len(result.Outputs) > 0 || len(result.Data) > 0 || len(result.Logs) > 0) {
		return streamexec.ErrOutput
	}
	if result.Manifest.ValidateRequestEffects(request.EntryID, result) != nil {
		return streamexec.ErrOutput
	}
	allowed := map[string]streamexec.ProgramTopic{}
	for _, topic := range result.Manifest.Topics {
		if !topic.Valid() {
			return streamexec.ErrOutput
		}
		allowed[topic.Key()] = topic
	}
	for _, output := range result.Outputs {
		ref := output.UNSReference()
		declared, ok := allowed[ref.Key()]
		if !ref.ValidIdentity() || !ok || !declared.Writable() || declared.Canonical() != ref.Canonical() || declared.TopicID != output.TopicID || declared.CollectionID != output.CollectionID || len(output.Data) == 0 || !json.Valid(output.Data) {
			return streamexec.ErrOutput
		}
	}
	return nil
}
