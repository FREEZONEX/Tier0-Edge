package sourcestream

import (
	"context"
	"encoding/json"
	"slices"

	"backend/internal/repo"
	"backend/internal/streamexec"
)

// Speculative computation is limited to the stateless deferred-MQTT path. The
// per-envelope validation, transactional fences and receipts still run later.
func (s *Service) prepareCollectorGroupResults(ctx context.Context, group *collectorPreparedGroup, executor pureBatchExecutor, request streamexec.ProgramRequest, ref ExecutionRef, def StreamDefinition, resources *sourceResourceIndex, sink StreamSink, batchLimit int) error {
	template, err := json.Marshal(request)
	if err != nil || len(template) > streamexec.MaxPureProgramBatchBytes {
		return ErrBatchUnsupported
	}
	type location struct {
		batch string
		index int
	}
	var requests []streamexec.ProgramRequest
	var locations []location
	results := make(map[string][]streamexec.ProgramResult, len(group.batches))
	bytes := len(template)
	flush := func() error {
		if len(requests) == 0 {
			return nil
		}
		computed, err := s.executeCollectorBatch(ctx, executor, requests, true, true)
		if err != nil {
			if ctx.Err() != nil {
				return ctx.Err()
			}
			return ErrBatchUnsupported
		}
		for i, location := range locations {
			results[location.batch][location.index] = computed[i]
		}
		requests, locations = nil, nil
		bytes = len(template)
		return nil
	}
	for _, batch := range group.batches {
		if len(batch.Inputs) == 0 || len(batch.Inputs) > MaxRawSampleWindowSize {
			return ErrBatchUnsupported
		}
		results[batch.BatchID] = make([]streamexec.ProgramResult, len(batch.Inputs))
		for i, raw := range batch.Inputs {
			if !repo.IsDurableRawMessageID(raw.MessageID) || raw.SourceID != ref.SourceID || len(raw.Plans) != 1 || raw.Plans[0] != ref ||
				raw.Trigger != "" && raw.Trigger != SourceTrigger || raw.TopicID != 0 || raw.CollectionID != "" || raw.MetadataTopicID != "" ||
				raw.Input.ReceivedAt <= 0 || validateRaw(raw, sink) != nil || !resources.matches(raw.Input.ResourceRef) || slices.Contains(raw.Lineage, ref.StreamID) {
				return ErrBatchUnsupported
			}
			input, err := json.Marshal(raw.Input.Data)
			if err != nil || len(input) > streamexec.MaxJSONBytes {
				return ErrBatchUnsupported
			}
			meta, err := collectorMemberContext(def, ref, raw, input)
			if err != nil {
				return ErrBatchUnsupported
			}
			size := len(input) + len(meta) + 64
			if len(requests) == batchLimit || bytes+size > streamexec.MaxPureProgramBatchBytes {
				if err := flush(); err != nil {
					return err
				}
			}
			if bytes+size > streamexec.MaxPureProgramBatchBytes {
				return ErrBatchUnsupported
			}
			member := request
			member.Input, member.Context = input, meta
			requests = append(requests, member)
			locations = append(locations, location{batch.BatchID, i})
			bytes += size
		}
	}
	if err := flush(); err != nil {
		return err
	}
	group.results = results
	return nil
}
