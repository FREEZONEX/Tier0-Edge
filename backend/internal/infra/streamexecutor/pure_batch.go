package streamexecutor

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"reflect"
	"strings"
	"time"

	"backend/internal/domain/sourcestream"
	"backend/internal/streamexec"
)

func (c *Client) PureProgramRequestBatchLimit(request streamexec.ProgramRequest) int {
	return streamexec.PureProgramBatchLimit(request)
}

func (c *Client) ExecutePureProgramBatch(parent context.Context, requests []streamexec.ProgramRequest) ([]streamexec.ProgramResult, error) {
	if len(requests) == 0 || len(requests) > streamexec.PureProgramBatchLimit(requests[0]) {
		return nil, streamexec.ErrInput
	}
	scope := streamexec.ProgramProcessScope(requests[0])
	if scope == "" {
		return nil, streamexec.ErrInput
	}
	inputs := make([]streamexec.PureProgramBatchInput, len(requests))
	for i, request := range requests {
		if request.AllowHTTPReply || request.CheckOnly || request.TimeoutMs != requests[0].TimeoutMs ||
			request.Code != requests[0].Code || request.EntryID != requests[0].EntryID || request.WorkerScope != requests[0].WorkerScope ||
			!reflect.DeepEqual(request.ExpectedManifest, requests[0].ExpectedManifest) || !reflect.DeepEqual(request.SourceAliases, requests[0].SourceAliases) {
			return nil, streamexec.ErrInput
		}
		inputs[i] = streamexec.PureProgramBatchInput{Input: request.Input, Context: request.Context}
	}
	template := requests[0]
	template.Input, template.Context = nil, nil
	fullBatch := streamexec.PureProgramBatch{Template: template, Inputs: inputs}
	compactBatch := streamexec.PureProgramBatch{WorkerScope: scope, Inputs: inputs}
	queueCtx, cancelQueue := context.WithTimeout(parent, streamexec.MaxExecutorTransportTimeout)
	client, release, err := c.acquireScoped(queueCtx, requests[0].WorkerScope)
	cancelQueue()
	if err != nil {
		return nil, err
	}
	defer release()
	ctx, cancel := context.WithTimeout(parent, streamexec.MaxExecutorTransportTimeout)
	defer cancel()
	initialized := c.scopeInitialized(scope)
	batch := fullBatch
	if initialized {
		batch = compactBatch
	}
	var resp *http.Response
	for attempt := 0; ; attempt++ {
		body, err := json.Marshal(batch)
		if err != nil || len(body) > streamexec.MaxPureProgramBatchBytes {
			return nil, streamexec.ErrInput
		}
		req, err := http.NewRequestWithContext(ctx, http.MethodPost, "http://executor/execute-pure-batch", bytes.NewReader(body))
		if err != nil {
			return nil, err
		}
		req.Header.Set("Content-Type", "application/json")
		resp, err = client.Do(req)
		if err != nil {
			if ctx.Err() != nil {
				return nil, ctx.Err()
			}
			return nil, fmt.Errorf("%w: %v", sourcestream.ErrUnavailable, err)
		}
		if resp.StatusCode == http.StatusConflict && initialized {
			_ = resp.Body.Close()
			initialized = false
			batch = fullBatch
			continue
		}
		if resp.StatusCode == http.StatusServiceUnavailable {
			_ = resp.Body.Close()
			delay := min(time.Duration(1<<min(attempt, 5))*5*time.Millisecond, 160*time.Millisecond)
			timer := time.NewTimer(delay)
			select {
			case <-ctx.Done():
				timer.Stop()
				return nil, ctx.Err()
			case <-timer.C:
			}
			continue
		}
		break
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		detail, _ := io.ReadAll(io.LimitReader(resp.Body, 256))
		return nil, fmt.Errorf("%w: status=%d body=%s", sourcestream.ErrUnavailable, resp.StatusCode, strings.TrimSpace(string(detail)))
	}
	raw, err := io.ReadAll(io.LimitReader(resp.Body, streamexec.MaxPureProgramBatchBytes+1))
	if err != nil || len(raw) > streamexec.MaxPureProgramBatchBytes {
		return nil, streamexec.ErrOutput
	}
	var result streamexec.PureProgramBatchResult
	if json.Unmarshal(raw, &result) != nil || len(result.Results) != len(requests) || len(result.ManifestDigests) != 0 && len(result.ManifestDigests) != len(requests) {
		return nil, streamexec.ErrOutput
	}
	first := requests[0]
	stateless := len(first.DeferredMQTTSources) == 0 && streamexec.StatelessSourceProgram(first.Code) || len(first.DeferredMQTTSources) > 0 && streamexec.DeferredMQTTEligible(first)
	manifest, err := json.Marshal(first.ExpectedManifest)
	if err != nil {
		return nil, streamexec.ErrOutput
	}
	emptyManifest, err := json.Marshal(streamexec.ProgramManifest{})
	if err != nil {
		return nil, streamexec.ErrOutput
	}
	sum := sha256.Sum256(manifest)
	manifestDigest := hex.EncodeToString(sum[:])
	for i, item := range result.Results {
		if item.Error != "" || item.Checkpoint != nil {
			return nil, streamexec.ErrOutput
		}
		if i == 0 || !stateless {
			if validateProgramResult(requests[i], item) != nil {
				return nil, streamexec.ErrOutput
			}
			continue
		}
		if len(result.ManifestDigests) == 0 || result.ManifestDigests[i] != manifestDigest || !reflect.DeepEqual(item.Manifest, streamexec.ProgramManifest{}) {
			return nil, streamexec.ErrOutput
		}
		encoded, err := json.Marshal(item)
		if err != nil || validateCompactProgramResultWithEligibility(requests[i], item, len(encoded), len(emptyManifest), len(manifest), true) != nil {
			return nil, streamexec.ErrOutput
		}
		result.Results[i].Manifest = *first.ExpectedManifest
	}
	c.markScopeInitialized(scope)
	return result.Results, nil
}
