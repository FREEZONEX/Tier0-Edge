package unsmeta

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"sort"
	"strconv"
	"time"

	"backend/internal/repo"
	"backend/internal/streamexec"
	"github.com/google/uuid"
	"gorm.io/gorm"
)

// ProgramWrite targets a frozen collection, optionally through a records Topic.
// Record identity is explicit; a script cannot invent Source ownership.
type ProgramWrite struct {
	ProgramWriteOptions
	TopicID          string                   `json:"topicId,omitempty"`
	CollectionID     string                   `json:"collectionId"`
	Value            IngestValue              `json:"value"`
	ExpectedRevision *int64                   `json:"expectedRevision,omitempty"`
	CloudTarget      *repo.ProgramCloudTarget `json:"cloudTarget,omitempty"`
}

// Script revisions must round-trip through JavaScript numbers without rounding.
const MaxProgramExpectedRevision int64 = 9007199254740991

func (write *ProgramWrite) UnmarshalJSON(raw []byte) error {
	type plain ProgramWrite
	var value struct {
		plain
		ExpectedRevision json.RawMessage `json:"expectedRevision"`
	}
	if err := Parse(json.RawMessage(raw), &value); err != nil {
		return err
	}
	*write = ProgramWrite(value.plain)
	if len(value.ExpectedRevision) > 0 {
		var revision int64
		if string(value.ExpectedRevision) == "null" || json.Unmarshal(value.ExpectedRevision, &revision) != nil || revision < 0 || revision > MaxProgramExpectedRevision {
			return ErrInvalid
		}
		write.ExpectedRevision = &revision
	}
	return nil
}

// ProgramWriteOptions describes record mutation, separately from sampled data.
// An omitted mode retains the SDK's original whole-record replacement contract.
type ProgramWriteOptions struct {
	Mode  string   `json:"mode,omitempty"`
	Unset []string `json:"unset,omitempty"`
}

func (o ProgramWriteOptions) valid() bool {
	if o.Mode != "" && o.Mode != "create" && o.Mode != "upsert" && o.Mode != "update" && o.Mode != "replace" {
		return false
	}
	if len(o.Unset) > 128 || len(o.Unset) > 0 && o.Mode != "upsert" && o.Mode != "update" {
		return false
	}
	seen := map[string]bool{}
	for _, key := range o.Unset {
		if key == "" || len(key) > 128 || seen[key] || key == "__proto__" || key == "constructor" || key == "prototype" {
			return false
		}
		seen[key] = true
	}
	return true
}

type ProgramCommit struct {
	RunID                 string                        `json:"runId"`
	StreamID              int64                         `json:"streamId"`
	VersionID             int64                         `json:"versionId"`
	EntryID               string                        `json:"entryId"`
	ReceivedAt            int64                         `json:"receivedAt"`
	Writes                []ProgramWrite                `json:"writes"`
	Checkpoint            *repo.ProgramCheckpointCommit `json:"checkpoint,omitempty"`
	Lineage               []int64                       `json:"lineage,omitempty"`
	RolloutInput          repo.StreamRolloutInput       `json:"-"`
	SourceReplayExpiresAt int64                         `json:"-"`
}

func programWriteDocument(ctx context.Context, in any, write ProgramWrite) (Document, error) {
	if !ValidID(write.CollectionID) || write.TopicID != "" && !ValidID(write.TopicID) || !ValidID(write.Value.RecordID) {
		return Document{}, ErrInvalid
	}
	if write.TopicID != "" {
		row, err := repo.NewUnsMetaRepo(in).Get(ctx, write.TopicID, false, "topic")
		if err != nil {
			return Document{}, err
		}
		doc, err := decode(row)
		if err != nil {
			return Document{}, err
		}
		if doc.ViewMode == "fields" || len(doc.Fields) != 0 || doc.CollectionID != write.CollectionID {
			return Document{}, repo.ErrConflict
		}
	}
	_, doc, err := writableCollection(ctx, in, write.CollectionID)
	return doc, err
}

func normalizeProgramWrite(write ProgramWrite, receivedAt int64) (ProgramWrite, error) {
	if write.ExpectedRevision != nil && (*write.ExpectedRevision < 0 || *write.ExpectedRevision > MaxProgramExpectedRevision) {
		return write, ErrInvalid
	}
	raw, err := json.Marshal(write)
	var normalized ProgramWrite
	if err != nil || len(raw) > 256*1024 || decodeNumbers(raw, &normalized) != nil {
		return write, ErrData
	}
	return validateDecodedProgramWrite(normalized, receivedAt)
}

func validateDecodedProgramWrite(write ProgramWrite, receivedAt int64) (ProgramWrite, error) {
	if write.Value.Time == 0 {
		write.Value.Time = receivedAt
	}
	if write.Value.Time <= 0 || write.Value.Time > 253402300799999 || len(write.Value.Quality) > 64 || !write.ProgramWriteOptions.valid() {
		return write, ErrData
	}
	if write.Value.Record == nil && (write.Value.Sample == nil || write.Mode != "" || len(write.Unset) != 0 || write.ExpectedRevision != nil) {
		return write, ErrData
	}
	for _, key := range write.Unset {
		if _, exists := write.Value.Record[key]; exists {
			return write, ErrData
		}
	}
	return write, nil
}

func validateProgramWriteDocument(write ProgramWrite, doc Document) error {
	if write.Value.Record == nil {
		if doc.SampleSchema == nil || (doc.SampleSchemaMode != RecordSampleSchemaMode && validateSampleWithQuality(doc.SampleSchema, write.Value.Sample, write.Value.Quality) != nil) {
			return ErrData
		}
		return nil
	}
	if doc.RecordSchema == nil {
		return ErrData
	}
	schema := *doc.RecordSchema
	if write.Mode == "upsert" || write.Mode == "update" {
		// Required fields apply to the merged record, not the patch.
		schema.Required = nil
	}
	if !schema.accepts(write.Value.Record) || write.Value.Sample != nil && (doc.SampleSchema == nil || (doc.SampleSchemaMode != RecordSampleSchemaMode && validateSampleWithQuality(doc.SampleSchema, write.Value.Sample, write.Value.Quality) != nil)) {
		return ErrData
	}
	return nil
}

func PreviewProgramWrite(ctx context.Context, write ProgramWrite, receivedAt int64) (ProgramWrite, error) {
	write, err := normalizeProgramWrite(write, receivedAt)
	if err != nil {
		return write, err
	}
	doc, err := programWriteDocument(ctx, ctx, write)
	if err != nil {
		return write, err
	}
	err = validateProgramWriteDocument(write, doc)
	if err == nil && write.Value.Record == nil {
		_, err = requireProgramSampleParent(ctx, repo.GetUnsConn(ctx), write, doc)
	} else if err == nil && doc.SampleSchemaMode == RecordSampleSchemaMode {
		old, readErr := repo.NewUnsMetaRepo(ctx).Record(ctx, write.CollectionID, write.Value.RecordID)
		if readErr != nil && !errors.Is(readErr, repo.ErrNotFound) {
			return write, readErr
		}
		after, e := resolveProgramRecord(write, old)
		if e != nil {
			return write, e
		}
		if !doc.RecordSchema.accepts(after) || len(mustJSON(after)) > maxMetadataInputBytes {
			return write, ErrData
		}
		err = doc.validateRecordSamples(repo.GetUnsConn(ctx), old, after, write.Value.Sample, write.Value.Quality, false)
	}
	return write, err
}

// 这里只检查载荷形状，云端 Schema、当前授权及冲突必须由真正提交端判断。
func ValidateCloudProgramWrite(write ProgramWrite, receivedAt int64) error {
	var err error
	write, err = normalizeProgramWrite(write, receivedAt)
	if err != nil {
		return err
	}
	if write.Value.Record == nil || write.TopicID != "" || !ValidID(write.CollectionID) || !ValidID(write.Value.RecordID) || write.ExpectedRevision != nil || len(write.Unset) != 0 || write.Mode != "" && write.Mode != "create" && write.Mode != "upsert" && write.Mode != "replace" {
		return ErrInvalid
	}
	return nil
}

type ProgramFieldChange struct {
	Field        string `json:"field"`
	BeforeExists bool   `json:"beforeExists"`
	AfterExists  bool   `json:"afterExists"`
	Before       any    `json:"before"`
	After        any    `json:"after"`
}

type ProgramWritePreview struct {
	RecordID string               `json:"recordId"`
	Mode     string               `json:"mode"`
	Status   string               `json:"status"`
	Revision int64                `json:"revision"`
	Error    string               `json:"error,omitempty"`
	Changes  []ProgramFieldChange `json:"changes"`
}

// PreviewProgramWrites requires the caller to authorize record reads. It never
// reserves a commit, emits events or persists samples. Repeated identities see
// preceding simulated writes in one repeatable-read database snapshot.
func PreviewProgramWrites(ctx context.Context, writes []ProgramWrite, receivedAt int64) ([]ProgramWritePreview, error) {
	if len(writes) > 1000 || len(mustJSON(writes)) > 256*1024 {
		return nil, ErrData
	}
	previews := make([]ProgramWritePreview, 0, len(writes))
	err := WithProgramReadTransaction(ctx, func(readCtx context.Context) error {
		rows := map[string]repo.UnsRecord{}
		sampled := map[string]bool{}
		bytesRead, resultBytes := 0, 0
		for _, input := range writes {
			write, err := normalizeProgramWrite(input, receivedAt)
			if err != nil {
				return err
			}
			if err := repo.RequireLocalCollectionRead(readCtx, write.CollectionID); err != nil {
				return err
			}
			key := write.CollectionID + "/" + write.Value.RecordID
			old, loaded := rows[key]
			if !loaded {
				// Bound each JSON value inside PostgreSQL before loading it.
				err := repo.GetUnsConn(readCtx).WithContext(readCtx).Model(&repo.UnsRecord{}).
					Select("id, collection_id, source_id, revision, CASE WHEN octet_length(data::text) <= 262144 THEN data ELSE NULL END AS data").
					Where("collection_id=? AND id=?", write.CollectionID, write.Value.RecordID).Take(&old).Error
				if err != nil && !errors.Is(err, gorm.ErrRecordNotFound) {
					return err
				}
				bytesRead += len(old.Data)
				if old.ID != "" && len(old.Data) == 0 || bytesRead > 256*1024 {
					return ErrData
				}
				rows[key] = old
			}
			preview := ProgramWritePreview{RecordID: write.Value.RecordID, Mode: write.Mode, Revision: old.Revision, Changes: []ProgramFieldChange{}}
			if preview.Mode == "" {
				preview.Mode = "replace"
			}
			var after map[string]any
			doc, err := programWriteDocument(readCtx, readCtx, write)
			if err == nil {
				err = validateProgramWriteDocument(write, doc)
			}
			if write.Value.Record == nil {
				preview.Mode = "sample"
				if err == nil {
					_, err = programSampleStorage(repo.GetUnsConn(readCtx), write)
				}
				if err == nil && old.ID == "" {
					err = repo.ErrNotFound
				}
				if err == nil && doc.SampleSchemaMode == RecordSampleSchemaMode {
					var schema *Schema
					schema, err = doc.RecordSampleSchema(old.Data)
					if err == nil {
						err = validateSampleWithQuality(schema, write.Value.Sample, write.Value.Quality)
					}
				}
			} else if err == nil {
				after, err = resolveProgramRecord(write, old)
			}
			if err == nil && write.Value.Record != nil {
				if !doc.RecordSchema.accepts(after) || len(mustJSON(after)) > 256*1024 {
					err = ErrData
				} else if doc.SampleSchemaMode == RecordSampleSchemaMode {
					err = doc.validateRecordSamples(repo.GetUnsConn(readCtx), old, after, write.Value.Sample, write.Value.Quality, sampled[key])
				}
			}
			if err != nil {
				preview.Status, preview.Error = "error", "invalidData"
				switch {
				case errors.Is(err, ErrReferenced):
					preview.Error = "managedRecord"
				case errors.Is(err, repo.ErrNotFound):
					preview.Error = "notFound"
				case errors.Is(err, repo.ErrConflict):
					preview.Error = "conflict"
				}
			} else if write.Value.Record == nil {
				preview.Status = "unchanged"
			} else {
				before := map[string]any{}
				if old.ID != "" && decodeNumbers(old.Data, &before) != nil {
					return ErrData
				}
				keys := map[string]bool{}
				for key := range before {
					keys[key] = true
				}
				for key := range after {
					keys[key] = true
				}
				ordered := make([]string, 0, len(keys))
				for key := range keys {
					ordered = append(ordered, key)
				}
				sort.Strings(ordered)
				for _, field := range ordered {
					beforeValue, beforeExists := before[field]
					afterValue, afterExists := after[field]
					if beforeExists != afterExists || !equalJSONValues(beforeValue, afterValue) {
						preview.Changes = append(preview.Changes, ProgramFieldChange{field, beforeExists, afterExists, beforeValue, afterValue})
					}
				}
				preview.Status = "unchanged"
				if old.ID == "" {
					preview.Status, old.Revision = "created", 1
				} else if len(preview.Changes) > 0 {
					preview.Status, old.Revision = "updated", old.Revision+1
				}
				old.ID, old.CollectionID, old.Data = write.Value.RecordID, write.CollectionID, mustJSON(after)
				rows[key] = old
			}
			if err == nil && doc.SampleSchemaMode == RecordSampleSchemaMode && write.Value.Sample != nil {
				sampled[key] = true
			}
			resultBytes += len(mustJSON(preview))
			if resultBytes > 256*1024 {
				return ErrData
			}
			previews = append(previews, preview)
		}
		return nil
	})
	return previews, err
}

// CommitProgram atomically accepts a frozen output batch and its cursor on this
// node. Storage policy routes each output to local business rows, a durable
// upload event, or both in this transaction. Center delivery is asynchronous;
// multiple outputs do not require a transaction spanning the Edge and center.
// Replay returns false before resolving today's bindings, schemas or Sources.
func CommitProgram(ctx context.Context, batch ProgramCommit) (bool, error) {
	return commitProgram(ctx, batch, nil, nil)
}

// CommitProgramWithCompletion commits task completion with the business rows.
// A matching receipt skips current schema/Source checks but still completes a
// historical pending task; a completion failure rolls back the entire write.
func CommitProgramWithCompletion(ctx context.Context, batch ProgramCommit, complete func(*gorm.DB) error) (bool, error) {
	if complete == nil {
		return false, ErrInvalid
	}
	return commitProgram(ctx, batch, complete, nil)
}

type sourceProgramCommit struct {
	fingerprint string
	guard       func(*gorm.DB) error
}

// CommitSourceProgram accepts pure computation in one durable transaction.
// The input receipt, Record/Sample writes and checkpoint CAS commit together;
// no admitted Run or frozen Task is required before evaluating pure code.
func CommitSourceProgram(ctx context.Context, batch ProgramCommit, fingerprint string, guard func(*gorm.DB) error) (bool, error) {
	if len(fingerprint) != sha256.Size*2 || guard == nil {
		return false, ErrInvalid
	}
	return commitProgram(ctx, batch, nil, &sourceProgramCommit{fingerprint, guard})
}

func commitProgram(ctx context.Context, batch ProgramCommit, complete func(*gorm.DB) error, source *sourceProgramCommit) (bool, error) {
	if batch.RunID == "" || len(batch.RunID) > 64 || batch.StreamID <= 0 || batch.VersionID <= 0 || batch.EntryID == "" || len(batch.EntryID) > 128 || batch.ReceivedAt <= 0 || batch.ReceivedAt > 253402300799999 || len(batch.Writes) > 1000 || len(batch.Lineage) > 32 {
		return false, ErrInvalid
	}
	raw, err := json.Marshal(batch)
	var frozen ProgramCommit
	if err != nil || len(raw) > streamexec.MaxProgramDataBytes || decodeNumbers(raw, &frozen) != nil {
		return false, ErrData
	}
	frozen.RolloutInput = batch.RolloutInput
	frozen.SourceReplayExpiresAt = batch.SourceReplayExpiresAt
	batch = frozen
	for i := range batch.Writes {
		batch.Writes[i], err = normalizeProgramWrite(batch.Writes[i], batch.ReceivedAt)
		if err != nil {
			return false, err
		}
	}
	if batch.Checkpoint != nil {
		if batch.Checkpoint.StreamID != batch.StreamID || batch.Checkpoint.EntryID != batch.EntryID || batch.Checkpoint.RunID != batch.RunID {
			return false, ErrInvalid
		}
		batch.Checkpoint.Digest = ""
	}
	digestBytes := sha256.Sum256(mustJSON(batch))
	digest := hex.EncodeToString(digestBytes[:])
	checkReceipt := func() (bool, error) {
		if source != nil {
			return repo.ProgramSourceCommitted(ctx, batch.RunID, source.fingerprint)
		}
		return repo.ProgramMetadataCommitted(ctx, batch.RunID, digest)
	}
	if committed, err := checkReceipt(); err != nil || committed {
		if err == nil && committed && complete != nil {
			err = repo.NewUnsMetaRepo(ctx).Transaction(ctx, func(tx *gorm.DB) error {
				if err := lockMetadata(tx, true); err != nil {
					return err
				}
				return complete(tx)
			})
		}
		return false, err
	}
	if batch.Checkpoint != nil {
		batch.Checkpoint.Digest = digest
	}
	committed := false
	err = repo.NewUnsMetaRepo(ctx).Transaction(ctx, func(tx *gorm.DB) error {
		if err := lockMetadata(tx, true); err != nil {
			return err
		}
		if source != nil {
			if committed, err := repo.ProgramSourceCommitted(tx, batch.RunID, source.fingerprint); err != nil || committed {
				return err
			}
			if err := source.guard(tx); err != nil {
				return err
			}
		}
		var created bool
		var err error
		if source == nil {
			created, err = repo.ReserveProgramMetadataCommit(tx, batch.RunID, digest)
		} else {
			details := repo.ProgramSourceCommitDetails{InputReceivedAt: batch.ReceivedAt, StreamID: batch.StreamID, VersionID: batch.VersionID, EntryID: batch.EntryID, WriteCount: len(batch.Writes), ReplayExpiresAt: batch.SourceReplayExpiresAt}
			seen := make(map[string]struct{}, len(batch.Writes))
			for _, write := range batch.Writes {
				if write.CloudTarget != nil {
					details.LocalAcceptance = true
					details.VisibleRun = true
					continue
				}
				if _, ok := seen[write.CollectionID]; ok {
					continue
				}
				seen[write.CollectionID] = struct{}{}
				policy, e := repo.CollectionStorage(tx, write.CollectionID)
				if e != nil {
					return e
				}
				details.LocalAcceptance = details.LocalAcceptance || policy.Mode != "local"
				details.VisibleRun = details.VisibleRun || policy.Mode != "local"
			}
			created, err = repo.ReserveProgramSourceCommit(tx, batch.RunID, source.fingerprint, details)
		}
		if err != nil {
			return err
		}
		if !created {
			if complete != nil {
				return complete(tx)
			}
			return nil
		}
		var finish func() error
		if batch.Checkpoint != nil {
			newCursor, callback, err := repo.LockProgramCheckpointGORM(ctx, tx, *batch.Checkpoint)
			if err != nil {
				return err
			}
			if !newCursor {
				return repo.ErrConflict
			}
			finish = callback
		}
		locks := make([]repo.UnsRecordLock, 0, len(batch.Writes))
		documents := make([]Document, len(batch.Writes))
		var sampleTimes []time.Time
		for i, write := range batch.Writes {
			if write.CloudTarget != nil {
				if !write.CloudTarget.Valid() || write.CloudTarget.CollectionID != write.CollectionID {
					return ErrInvalid
				}
				if err := ValidateCloudProgramWrite(write, batch.ReceivedAt); err != nil {
					return err
				}
				continue
			}
			doc, err := programWriteDocument(ctx, tx, write)
			if err != nil {
				return err
			}
			if err := validateProgramWriteDocument(write, doc); err != nil {
				return err
			}
			// The shared metadata gate keeps this schema/binding stable until
			// commit. Validate the merged Record against the same document.
			documents[i] = doc
			if write.Value.Sample != nil && doc.SamplePolicy.StoreHistory() {
				sampleTimes = append(sampleTimes, time.UnixMilli(write.Value.Time))
			}
			locks = append(locks, repo.UnsRecordLock{CollectionID: write.CollectionID, RecordID: write.Value.RecordID})
		}
		if err := repo.PrepareUnsSampleWrites(tx, sampleTimes...); err != nil {
			return err
		}
		if err := repo.LockUnsRecords(tx, locks...); err != nil {
			return err
		}
		for ordinal, write := range batch.Writes {
			if err := commitProgramWrite(ctx, tx, batch, ordinal, write, documents[ordinal]); err != nil {
				return err
			}
		}
		if finish != nil {
			if err := finish(); err != nil {
				return err
			}
		}
		if complete != nil {
			if err := complete(tx); err != nil {
				return err
			}
		}
		committed = true
		return nil
	})
	return committed && err == nil, err
}

func commitProgramWrite(ctx context.Context, tx *gorm.DB, batch ProgramCommit, ordinal int, write ProgramWrite, doc Document) error {
	if write.CloudTarget != nil {
		mode := write.Mode
		if mode == "" {
			mode = "replace"
		}
		raw, err := json.Marshal(write.Value)
		if err != nil {
			return err
		}
		eventID := uuid.NewSHA1(uuid.NameSpaceOID, []byte(programOutputID(batch.RunID, ordinal, "cloud:"+write.CollectionID, write.Value.RecordID))).String()
		return repo.EnqueueProgramCloudOutput(ctx, tx, repo.ProgramCloudEnvelope{Target: *write.CloudTarget, RunID: batch.RunID, StreamID: batch.StreamID, VersionID: batch.VersionID, Ordinal: ordinal,
			Delivery: repo.ProgramCloudDelivery{EventID: eventID, Mode: mode, Value: raw}})
	}
	if write.Value.Record == nil {
		return commitProgramSample(ctx, tx, batch, ordinal, write, doc)
	}
	policy, err := repo.CollectionStorage(tx, write.CollectionID)
	if err != nil {
		return err
	}
	if write.Value.Sample != nil && !doc.SamplePolicy.StoreHistory() && policy.Mode != "local" {
		return repo.ErrStorageOperation
	}
	if policy.Mode != "local" {
		if write.ExpectedRevision != nil || len(write.Unset) > 0 && !collectorSnapshotCleanup(write) || (write.Mode != "" && write.Mode != "replace" && write.Mode != "create" && write.Mode != "upsert") {
			return repo.ErrStorageOperation
		}
	}
	old, err := recordForWrite(tx, write.CollectionID, write.Value.RecordID)
	if err != nil && !errors.Is(err, repo.ErrNotFound) {
		return err
	}
	compare := write.Mode == "upsert" && (len(write.Unset) > 0 || len(write.Value.Record) == 0)
	after, changed, err := resolveProgramRecordPatch(write, old, compare)
	if err != nil {
		return err
	}
	if doc.RecordSchema == nil || !doc.RecordSchema.accepts(after) || len(mustJSON(after)) > 256*1024 {
		return ErrData
	}
	if doc.SampleSchemaMode == RecordSampleSchemaMode {
		if err := doc.validateRecordSamples(tx, old, after, write.Value.Sample, write.Value.Quality, false); err != nil {
			return err
		}
	}
	write.Value.Record = after
	if policy.Mode != "local" {
		// Replicate the validated, locked after-image so partial upserts retain
		// the same fields locally and at the center.
		kind := "upsert"
		if write.Mode == "create" {
			kind = "create"
		}
		writeCtx := ctx
		var deliveries *[]repo.CollectionStorageDelivery
		if batch.RolloutInput.BindingIdentity != "" && len(write.Value.Sample) != 0 {
			writeCtx, deliveries = repo.CaptureCollectionDelivery(ctx)
		}
		only, err := RouteCollectionWrite(writeCtx, tx, write.CollectionID, programOutputID(batch.RunID, ordinal, write.CollectionID, write.Value.RecordID), kind, write.Value)
		if err != nil {
			return err
		}
		if deliveries != nil {
			for _, delivery := range *deliveries {
				repo.RecordCollectionDelivery(ctx, delivery)
				sample := repo.StreamRolloutSample{RunID: batch.RunID, Ordinal: ordinal, SampleTime: write.Value.Time}
				if err := repo.RecordStreamRolloutSample(tx, batch.RolloutInput, sample, batch.StreamID, batch.VersionID,
					batch.EntryID, write.Value.RecordID, write.Value.Sample, delivery); err != nil {
					return err
				}
			}
		}
		if only {
			return nil
		}
	}
	now := time.Now().UnixMilli()
	if old.ID == "" {
		row := repo.UnsRecord{CollectionID: write.CollectionID, ID: write.Value.RecordID, Data: mustJSON(write.Value.Record), Revision: 1, CreatedAt: now, UpdatedAt: now}
		if err := tx.Create(&row).Error; err != nil {
			return err
		}
	} else if changed {
		var previous any
		if err := decodeNumbers(old.Data, &previous); err != nil {
			return err
		}
		if old.DeletedAt.Valid || !equalJSONValues(previous, write.Value.Record) {
			if err := tx.Unscoped().Model(&old).Updates(recordWriteColumns(old, mustJSON(write.Value.Record), now)).Error; err != nil {
				return err
			}
		}
	}
	id := programOutputID(batch.RunID, ordinal, write.CollectionID, write.Value.RecordID)
	change := "record"
	if write.Value.Sample != nil {
		change = "record-sample"
		if !changed {
			write.Value.Record = nil
			change = "sample"
		}
		if !doc.SamplePolicy.StoreHistory() {
			stageProgramSample(tx, programSourceSampleEvent(batch, write, id), false, doc.SamplePolicy.PublishRealtime())
		} else {
			row := programSampleRow(batch, write)
			inserted, err := repo.InsertSamples(tx, []repo.UnsSample{row})
			if err != nil {
				return err
			}
			stageProgramSample(tx, programSourceSampleEvent(batch, write, id), len(inserted) == 0, doc.SamplePolicy.PublishRealtime())
			if len(inserted) == 0 {
				if !changed {
					return nil
				}
				change = "record"
				write.Value.Sample = nil
			}
		}
	}
	return repo.EnqueueMetadataResourceEvents(ctx, tx, repo.MetadataResourceEvent{MessageID: id, CollectionID: write.CollectionID, RecordID: write.Value.RecordID,
		StreamID: batch.StreamID, VersionID: batch.VersionID, EntryID: batch.EntryID, ReceivedAt: batch.ReceivedAt, Data: write.Value, Change: change, Lineage: batch.Lineage})
}

func programSampleRow(batch ProgramCommit, write ProgramWrite) repo.UnsSample {
	return repo.UnsSample{CollectionID: write.CollectionID, RecordID: write.Value.RecordID,
		StreamID: strconv.FormatInt(batch.StreamID, 10), Epoch: strconv.FormatInt(batch.VersionID, 10), ProducerID: "stream:" + strconv.FormatInt(batch.StreamID, 10) + ":" + batch.EntryID,
		Time: time.UnixMilli(write.Value.Time), ReceivedAt: time.UnixMilli(batch.ReceivedAt), Data: mustJSON(write.Value.Sample), Quality: write.Value.Quality}
}

func programSampleStorage(tx *gorm.DB, write ProgramWrite) (repo.CollectionStoragePolicy, error) {
	policy, err := repo.CollectionStorage(tx, write.CollectionID)
	if err != nil {
		return policy, err
	}
	return policy, validateProgramSampleStorage(policy)
}

func validateProgramSampleStorage(policy repo.CollectionStoragePolicy) error {
	if policy.Mode == "local" {
		return nil
	}
	if policy.Mode != "both" {
		return repo.ErrStorageOperation
	}
	if policy.TargetCollectionID == "" || policy.CenterID == "" {
		return repo.ErrStorageDefinitionPending
	}
	return nil
}

func requireProgramSampleParent(ctx context.Context, tx *gorm.DB, write ProgramWrite, doc Document) (repo.CollectionStoragePolicy, error) {
	policy, err := programSampleStorage(tx, write)
	if err != nil {
		return policy, err
	}
	if doc.SampleSchemaMode == RecordSampleSchemaMode {
		parent, err := repo.NewUnsMetaRepo(tx).Record(ctx, write.CollectionID, write.Value.RecordID)
		if err != nil {
			return policy, err
		}
		schema, err := doc.RecordSampleSchema(parent.Data)
		if err != nil {
			return policy, err
		}
		return policy, validateSampleWithQuality(schema, write.Value.Sample, write.Value.Quality)
	}
	var exists bool
	if err := tx.WithContext(ctx).Model(&repo.UnsRecord{}).Select("count(*) > 0").
		Where("collection_id=? AND id=? AND deleted_at IS NULL", write.CollectionID, write.Value.RecordID).
		Scan(&exists).Error; err != nil {
		return policy, err
	}
	if !exists {
		return policy, repo.ErrNotFound
	}
	return policy, nil
}

// The caller holds the record lock, so removal cannot race with the append.
func commitProgramSample(ctx context.Context, tx *gorm.DB, batch ProgramCommit, ordinal int, write ProgramWrite, doc Document) error {
	policy, err := requireProgramSampleParent(ctx, tx, write, doc)
	if err != nil {
		return err
	}
	if err := authorizeCollectionStorageWrite(tx, policy); err != nil {
		return err
	}
	id := programOutputID(batch.RunID, ordinal, write.CollectionID, write.Value.RecordID)
	if !doc.SamplePolicy.StoreHistory() {
		if policy.Mode != "local" {
			return repo.ErrStorageOperation
		}
		event := programSourceSampleEvent(batch, write, id)
		stageProgramSample(tx, event, false, doc.SamplePolicy.PublishRealtime())
		return repo.EnqueueMetadataResourceEvents(ctx, tx, event)
	}
	row := programSampleRow(batch, write)
	inserted, err := repo.InsertSamples(tx, []repo.UnsSample{row})
	if err != nil {
		return err
	}
	event := programSourceSampleEvent(batch, write, id)
	stageProgramSample(tx, event, len(inserted) == 0, doc.SamplePolicy.PublishRealtime())
	if len(inserted) == 0 {
		return nil
	}
	if policy.Mode == "both" {
		sample := SampleInput{RecordID: write.Value.RecordID, Time: write.Value.Time, Quality: write.Value.Quality, Data: write.Value.Sample}
		if err := routeCollectionSamples(ctx, tx, policy, []SampleInput{sample}); err != nil {
			return err
		}
	}
	return repo.EnqueueMetadataResourceEvents(ctx, tx, event)
}

// resolveProgramRecord is shared by preview and the locked commit path. Top-level
// sets preserve other fields; nested objects are explicit whole-field values.
func resolveProgramRecord(write ProgramWrite, old repo.UnsRecord) (map[string]any, error) {
	after, _, err := resolveProgramRecordPatch(write, old, false)
	return after, err
}

// A caller comparing a patch must supply the complete previous row.
func resolveProgramRecordPatch(write ProgramWrite, old repo.UnsRecord, compare bool) (map[string]any, bool, error) {
	if old.SourceID != nil {
		return nil, false, ErrReferenced
	}
	if old.DeletedAt.Valid {
		old = repo.UnsRecord{}
	}
	if write.ExpectedRevision != nil && ((*write.ExpectedRevision == 0 && old.ID != "") || (*write.ExpectedRevision > 0 && (old.ID == "" || old.Revision != *write.ExpectedRevision))) {
		return nil, false, repo.ErrConflict
	}
	if write.Mode == "create" && old.ID != "" {
		return nil, false, repo.ErrConflict
	}
	if write.Mode == "update" && old.ID == "" {
		return nil, false, repo.ErrNotFound
	}
	after := map[string]any{}
	if old.ID != "" && (write.Mode == "upsert" || write.Mode == "update") {
		if err := decodeNumbers(old.Data, &after); err != nil {
			return nil, false, err
		}
	}
	changed := !compare || old.ID == ""
	for key, value := range write.Value.Record {
		if !changed {
			prior, ok := after[key]
			changed = !ok || !equalJSONValues(prior, value)
		}
		after[key] = value
	}
	for _, key := range write.Unset {
		if _, ok := after[key]; ok {
			changed = true
			delete(after, key)
		}
	}
	return after, changed, nil
}

func programOutputID(runID string, ordinal int, collectionID, recordID string) string {
	sum := sha256.Sum256(mustJSON([]any{runID, ordinal, collectionID, recordID}))
	return "program-output-" + hex.EncodeToString(sum[:])
}
