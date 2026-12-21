package streamexecutor

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"io"
	"reflect"
	"time"

	"backend/internal/streamexec"
)

func (e *Local) PureProgramBatchLimit(code string) int {
	if streamexec.StatelessSourceProgram(code) {
		return streamexec.MaxStatelessProgramBatch
	}
	return streamexec.MaxPureProgramBatch
}

func (e *Local) PureProgramRequestBatchLimit(request streamexec.ProgramRequest) int {
	if streamexec.DeferredMQTTEligible(request) {
		return streamexec.MaxStatelessProgramBatch
	}
	return e.PureProgramBatchLimit(request.Code)
}

func (e *Local) ExecutePureProgramBatch(parent context.Context, requests []streamexec.ProgramRequest) ([]streamexec.ProgramResult, error) {
	if len(requests) == 0 {
		return nil, streamexec.ErrInput
	}
	first := requests[0]
	eligible := len(first.DeferredMQTTSources) == 0 || streamexec.DeferredMQTTEligible(first)
	if !eligible {
		return nil, streamexec.ErrInput
	}
	if len(requests) > e.PureProgramRequestBatchLimit(first) {
		return nil, streamexec.ErrInput
	}
	if first.AllowHTTPReply || first.CaptureLogs || first.CheckOnly || first.ExpectedManifest == nil || streamexec.ProgramProcessScope(first) == "" {
		return nil, streamexec.ErrInput
	}
	found := false
	for _, entry := range first.ExpectedManifest.Entries {
		if entry.ID == first.EntryID {
			found = entry.Kind == "source-event" && entry.Request == nil
		}
	}
	if !found {
		return nil, streamexec.ErrInput
	}
	manifest, err := json.Marshal(first.ExpectedManifest)
	if err != nil {
		return nil, streamexec.ErrInput
	}
	emptyManifest, err := json.Marshal(streamexec.ProgramManifest{})
	if err != nil {
		return nil, streamexec.ErrInput
	}
	template := first
	template.Input, template.Context = nil, nil
	encodedTemplate, err := json.Marshal(template)
	if err != nil {
		return nil, streamexec.ErrInput
	}
	inputBytes := len(encodedTemplate)
	for _, request := range requests {
		if len(request.Input) == 0 || len(request.Input) > streamexec.MaxJSONBytes || !json.Valid(request.Input) ||
			len(request.Context) > streamexec.MaxJSONBytes || len(request.Context) > 0 && !json.Valid(request.Context) {
			return nil, streamexec.ErrInput
		}
		inputBytes += len(request.Input) + len(request.Context) + 64
		if inputBytes > streamexec.MaxPureProgramBatchBytes {
			return nil, streamexec.ErrInput
		}
	}
	sum := sha256.Sum256(manifest)
	manifestDigest := hex.EncodeToString(sum[:])
	for _, request := range requests {
		if request.AllowHTTPReply || request.CaptureLogs || request.CheckOnly || request.TimeoutMs != first.TimeoutMs ||
			request.Code != first.Code || request.EntryID != first.EntryID || request.WorkerScope != first.WorkerScope ||
			!reflect.DeepEqual(request.ExpectedManifest, first.ExpectedManifest) || !reflect.DeepEqual(request.SourceAliases, first.SourceAliases) ||
			!reflect.DeepEqual(request.DeferredMQTTSources, first.DeferredMQTTSources) {
			return nil, streamexec.ErrInput
		}
	}
	release, err := e.acquireExecution(parent)
	if err != nil {
		return nil, err
	}
	defer release()
	started := time.Now()
	defer func() { streamexec.ObservePhase(parent, "executor-exchange", started, len(requests)) }()
	ctx, cancel := context.WithTimeout(parent, streamexec.MaxExecutorTransportTimeout)
	defer cancel()
	process, err := e.startSession(ctx, "-controlled-session")
	if err != nil {
		return nil, err
	}
	var writerDone chan error
	defer func() {
		process.abort()
		if writerDone != nil {
			<-writerDone
		}
	}()
	stopClosing := context.AfterFunc(ctx, process.closePipes)
	defer stopClosing()
	reader := streamexec.NewExchangeReader(process.stdout)
	results := make([]streamexec.ProgramResult, len(requests))
	outputBytes := 0
	stateless := len(first.DeferredMQTTSources) == 0 && streamexec.StatelessSourceProgram(first.Code) || len(first.DeferredMQTTSources) > 0 && eligible
	frame := func(i int) streamexec.Exchange {
		sequence := i + 1
		if i == 0 {
			message := streamexec.Exchange{Kind: "program-execute", Sequence: sequence, ProgramRequest: &requests[i]}
			if stateless {
				message.Kind = "program-pure-start"
				message.CompactFirst = true
			}
			return message
		}
		return streamexec.Exchange{Kind: "program-next", Sequence: sequence, ProgramInput: &streamexec.PureProgramBatchInput{Input: requests[i].Input, Context: requests[i].Context}}
	}
	if stateless {
		writerDone = make(chan error, 1)
		go func(done chan<- error) {
			defer process.closeInputNow()
			for i := range requests {
				if err := streamexec.WriteExchange(process.stdin, frame(i)); err != nil {
					done <- err
					return
				}
			}
			done <- nil
		}(writerDone)
	}
	for i := range requests {
		sequence := i + 1
		if !stateless {
			if err := streamexec.WriteExchange(process.stdin, frame(i)); err != nil {
				return nil, programTransportError(ctx)
			}
		}
		reader.ResetBudget()
		result, err := reader.Read()
		if err != nil || result.Sequence != sequence {
			return nil, programTransportError(ctx)
		}
		if result.Kind == "program-call" || result.Kind == "program-log" {
			return nil, streamexec.ErrInput
		}
		if result.Kind != "program-result" || result.ProgramResult == nil || result.ProgramResult.Checkpoint != nil {
			return nil, streamexec.ErrOutput
		}
		if result.ProgramResult.Error != "" {
			if stateless {
				return nil, streamexec.ErrInput
			}
			return nil, streamexec.ErrOutput
		}
		encoded, err := json.Marshal(result.ProgramResult)
		if err != nil {
			return nil, streamexec.ErrOutput
		}
		outputBytes += len(encoded)
		if i == 0 && result.ManifestDigest != "" {
			outputBytes += len(manifest) - len(emptyManifest)
		}
		if outputBytes > streamexec.MaxPureProgramBatchBytes {
			return nil, streamexec.ErrInput
		}
		if i == 0 && result.ManifestDigest == "" {
			if err := validateProgramResult(requests[i], *result.ProgramResult); err != nil {
				return nil, err
			}
		} else {
			if (i == 0 && !stateless) || result.ManifestDigest != manifestDigest || !reflect.DeepEqual(result.ProgramResult.Manifest, streamexec.ProgramManifest{}) {
				return nil, streamexec.ErrOutput
			}
			if err := validateCompactProgramResultWithEligibility(requests[i], *result.ProgramResult, len(encoded), len(emptyManifest), len(manifest), eligible); err != nil {
				return nil, err
			}
			result.ProgramResult.Manifest = *first.ExpectedManifest
		}
		ready, err := reader.Read()
		if err != nil || ready.Kind != "program-ready" || ready.Sequence != sequence || !emptyProgramResult(*ready.ProgramResult) {
			return nil, programTransportError(ctx)
		}
		results[i] = *result.ProgramResult
	}
	if writerDone != nil {
		err := <-writerDone
		writerDone = nil
		if err != nil {
			return nil, programTransportError(ctx)
		}
	} else {
		process.closeInputNow()
	}
	if _, err := reader.Read(); !errors.Is(err, io.EOF) || ctx.Err() != nil {
		return nil, programTransportError(ctx)
	}
	if err := process.finish(ctx); err != nil {
		return nil, programTransportError(ctx)
	}
	return results, nil
}
