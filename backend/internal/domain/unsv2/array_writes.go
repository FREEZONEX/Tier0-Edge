package unsv2

import (
	"context"
	"encoding/json"
	"fmt"
	"strings"

	"backend/internal/domain/unsmeta"
	"gorm.io/gorm"
)

func metadataArrayResource(operation ResourceOperation) bool {
	return !operation.Runtime && (strings.HasPrefix(operation.Mutation, "meta.") || operation.Mutation == "stream.publish")
}
func arrayResource(operation ResourceOperation) bool {
	return metadataArrayResource(operation) || operation.Resource == "record" && contains([]string{"record.create", "record.update", "record.replace", "record.delete"}, operation.Mutation) || operation.Mutation == "sample.append"
}

// Legacy single-object HTTP requests remain readable, but discovery, MCP and
// generated clients advertise only the canonical items array contract.
func normalizeResourceWrite(operation ResourceOperation, raw []byte) ([]byte, bool, string, error) {
	if operation.Mutation == "" || operation.Runtime {
		return raw, false, "", nil
	}
	var fields map[string]json.RawMessage
	if err := Decode(raw, &fields); err != nil {
		return nil, false, "", err
	}
	if operation.Mutation == "sample.append" {
		if _, err := sampleAppendRecordID(fields); err != nil {
			return nil, false, "", err
		}
	}
	var legacyKey string
	if value, ok := fields["idempotencyKey"]; ok {
		if err := json.Unmarshal(value, &legacyKey); err != nil {
			return nil, false, "", invalid("idempotencyKey", "optional key must be a string")
		}
		delete(fields, "idempotencyKey")
	}
	legacySingle := false
	if arrayResource(operation) {
		if _, ok := fields["items"]; !ok {
			legacySingle = true
			item := map[string]json.RawMessage{}
			for key, value := range fields {
				if (key != "collectionId" || metadataArrayResource(operation)) && (key != "recordId" || operation.Mutation != "sample.append") && key != "dryRun" && key != "mode" && key != "allowPartial" {
					item[key] = value
					delete(fields, key)
				}
			}
			fields["items"], _ = json.Marshal([]any{item})
		}
	}
	normalized, err := json.Marshal(fields)
	return normalized, legacySingle, legacyKey, err
}

func (s *Service) arrayResourceWrite(ctx context.Context, operation ResourceOperation, fields map[string]json.RawMessage, legacySingle bool) (any, error) {
	var partial bool
	_ = json.Unmarshal(fields["allowPartial"], &partial)
	if partial {
		return s.partialResourceWrite(ctx, operation, fields)
	}
	batch, err := resourceArrayBatch(operation, fields, legacySingle)
	if err != nil {
		return nil, err
	}
	syncLimit := SyncItems
	if operation.Mutation == "sample.append" {
		syncLimit = SampleAppendSyncItems
	}
	out, err := s.applyWithSyncLimit(ctx, batch, syncLimit)
	if err != nil {
		return nil, err
	}
	if legacySingle {
		response := map[string]any{"status": out.Status, "replayed": out.Replayed}
		if out.JobID != "" {
			response["jobId"] = out.JobID
		}
		if len(out.Results) > 0 {
			response["result"] = out.Results[0]
		}
		return response, nil
	}
	return out, nil
}

func (s *Service) tryAppendSampleBatch(ctx context.Context, tx *gorm.DB, p *plan, individualSemantics bool) (map[int]Result, error) {
	if len(p.Items) < 2 || p.Items[0].Action != "sample.append" {
		return nil, nil
	}
	first := p.Items[0]
	samples := make([]unsmeta.SampleInput, 0, len(p.Items))
	for _, index := range p.Order {
		item := p.Items[index]
		if item.Action != "sample.append" || item.CollectionID != first.CollectionID || item.RecordID != first.RecordID ||
			len(item.Bindings) != 0 || len(item.Filter) != 0 || item.ReturnDocument != "" || item.ManagedBy != nil || item.Kind != "" {
			return nil, nil
		}
		var data map[string]any
		if err := decodeChangeData(item.Data, &data); err != nil {
			return nil, nil
		}
		samples = append(samples, unsmeta.SampleInput{RecordID: item.RecordID.ID, Time: item.Time, Quality: item.Quality, Data: data})
	}
	// Each item has the same target and permission requirements. The existing
	// per-item path provides the original diagnostics if this check fails.
	authorize := batchMutationAuthorizer(ctx, len(samples))
	if err := authorize(first); err != nil {
		return nil, nil
	}
	written, err := s.metadata.AppendPrelockedSamples(ctx, tx, first.CollectionID.ID, first.RecordID.ID, samples, individualSemantics)
	if written == nil || err != nil {
		return nil, err
	}
	byItem := make(map[int]Result, len(written.Written))
	for i, index := range p.Order {
		item := p.Items[index]
		result := Result{OpID: item.OpID, Action: item.Action, CollectionID: item.CollectionID.ID, RecordID: item.RecordID.ID, Time: item.Time, Status: "unchanged",
			Delivery: &WriteDelivery{State: "localCompleted", LocalCommitted: true}}
		if written.Written[i] {
			result.Status = "appended"
		}
		if written.Mode != "local" {
			result.Status = "pendingUpload"
		}
		// Window staging has no per-item delivery IDs, matching the ordinary path.
		if written.Written[i] && i < len(written.DeliveryIDs) && len(written.DeliveryIDs[i]) > 0 {
			ids := written.DeliveryIDs[i]
			result.Delivery = &WriteDelivery{State: "pendingUpload", LocalCommitted: true, Pending: len(ids), EventIDs: ids}
		}
		byItem[index] = result
	}
	return byItem, nil
}

func resourceArrayBatch(operation ResourceOperation, fields map[string]json.RawMessage, legacySingle bool) (Batch, error) {
	batch := Batch{IdempotencyKey: resourceString(fields, "idempotencyKey"), Mode: resourceString(fields, "mode")}
	_ = json.Unmarshal(fields["dryRun"], &batch.DryRun)
	if operation.Mutation == "sample.append" {
		recordID, samples, err := sampleAppendItems(fields)
		if err != nil {
			return Batch{}, err
		}
		collection := Identity{ID: resourceString(fields, "collectionId")}
		parent := Identity{ID: recordID}
		batch.Items = make([]Change, len(samples))
		for i, sample := range samples {
			opID := fmt.Sprintf("item-%d", i)
			if legacySingle {
				opID = operation.Name
			}
			batch.Items[i] = Change{OpID: opID, Action: operation.Mutation, CollectionID: collection,
				RecordID: parent, Time: sample.Time, Quality: sample.Quality, Data: sample.Data}
		}
		return batch, nil
	}
	var items []struct {
		ID               string           `json:"id"`
		ExpectedRevision int64            `json:"expectedRevision"`
		Data             json.RawMessage  `json:"data"`
		Operations       []FieldOperation `json:"operations"`
		Conditions       []RecordFilter   `json:"conditions"`
		Filter           json.RawMessage  `json:"filter"`
		Selection        string           `json:"selection"`
		Sort             []RecordOrder    `json:"sort"`
		ReturnDocument   string           `json:"returnDocument"`
		Time             int64            `json:"time"`
		Quality          string           `json:"quality"`
	}
	if err := json.Unmarshal(fields["items"], &items); err != nil {
		return Batch{}, invalid("items", "invalid write items")
	}
	if metadataArrayResource(operation) {
		var metadataItems []map[string]json.RawMessage
		if err := json.Unmarshal(fields["items"], &metadataItems); err != nil {
			return Batch{}, invalid("items", "invalid metadata items")
		}
		for i, item := range metadataItems {
			change, err := resourceChange(operation, item)
			if err != nil {
				return Batch{}, itemFault(i, change, err)
			}
			if !legacySingle {
				change.OpID = fmt.Sprintf("item-%d", i)
			}
			batch.Items = append(batch.Items, change)
		}
	} else {
		for i, item := range items {
			opID := fmt.Sprintf("item-%d", i)
			if legacySingle {
				opID = operation.Name
			}
			batch.Items = append(batch.Items, Change{OpID: opID, Action: operation.Mutation, CollectionID: Identity{ID: resourceString(fields, "collectionId")}, ID: Identity{ID: item.ID}, ExpectedRevision: item.ExpectedRevision, Data: item.Data, Operations: item.Operations, Conditions: item.Conditions, Filter: item.Filter, Selection: item.Selection, Sort: item.Sort, ReturnDocument: item.ReturnDocument, Time: item.Time, Quality: item.Quality})
		}
	}
	return batch, nil
}

func sampleAppendRecordID(fields map[string]json.RawMessage) (string, error) {
	var recordID string
	if json.Unmarshal(fields["recordId"], &recordID) != nil || !unsmeta.ValidID(recordID) {
		return "", invalid("recordId", "a valid request-level recordId is required for all samples")
	}
	return recordID, nil
}

// Decode the array with a fixed target before any partial job is queued. Item-level
// identities are rejected even when they equal the outer recordId: there is
// only one target rule and no silent fallback or override.
func sampleAppendItems(fields map[string]json.RawMessage) (string, []SampleBatchItem, error) {
	recordID, err := sampleAppendRecordID(fields)
	if err != nil {
		return "", nil, err
	}
	var items []SampleBatchItem
	if err := Decode(fields["items"], &items); err != nil {
		return "", nil, transactionPath(err, "items/")
	}
	if len(items) < 1 || len(items) > MaxItems {
		return "", nil, invalid("items", fmt.Sprintf("1 to %d samples required", MaxItems))
	}
	return recordID, items, nil
}
