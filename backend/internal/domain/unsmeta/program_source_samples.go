package unsmeta

import (
	"context"
	"crypto/sha256"
	"encoding/json"
	"slices"
	"sort"
	"time"

	"backend/internal/repo"
	"backend/internal/streamexec"
	"gorm.io/gorm"
)

// SourceSampleCommit is one independently deduplicated pure Source result.
type SourceSampleCommit struct {
	Batch       ProgramCommit
	Fingerprint string
	Guard       func(*gorm.DB) error
	Claim       repo.ProgramSourceSampleClaim
	// Optional, only meaningful after a successful single-write collector commit.
	RepeatedTime *bool `json:"-"`
}

// CommitSourceSamples groups independent pure Source results in a single
// transaction. Each result retains its own receipt and timestamped Sample keys.
// The caller can fall back to independent commits if the batch fails.
func CommitSourceSamples(ctx context.Context, commits []SourceSampleCommit) error {
	commit, err := PrepareSourceSampleCommit(commits)
	if err != nil {
		return err
	}
	return commit(ctx)
}

// PrepareSourceSampleCommit normalizes a complete batch before the caller
// enters the ordered commit stage. Live metadata and receipts are checked in
// the returned transaction, using its own context.
func PrepareSourceSampleCommit(commits []SourceSampleCommit) (func(context.Context) error, error) {
	return prepareSourceSampleCommit(commits, nil)
}

type collectorBatchReceipt struct {
	key         repo.ProgramSourceBatchKey
	fingerprint string
	allowMirror bool
	created     *bool
}

// CommitStandardCollectorBatch writes the immutable ingress batch and its replay
// evidence together. Pending notifications are confirmed before RAW can be ACKed.
func CommitStandardCollectorBatch(ctx context.Context, key repo.ProgramSourceBatchKey, fingerprint string, commits []SourceSampleCommit, allowMirror bool) error {
	_, err := CommitStandardCollectorBatchWithOutcome(ctx, key, fingerprint, commits, allowMirror)
	return err
}

func CommitStandardCollectorBatchWithOutcome(ctx context.Context, key repo.ProgramSourceBatchKey, fingerprint string, commits []SourceSampleCommit, allowMirror bool) (bool, error) {
	return CommitStandardCollectorBatchWithDispatch(ctx, key, fingerprint, commits, allowMirror, nil)
}

func CommitStandardCollectorBatchWithDispatch(ctx context.Context, key repo.ProgramSourceBatchKey, fingerprint string, commits []SourceSampleCommit, allowMirror bool, dispatch func()) (bool, error) {
	started := time.Now()
	created := false
	commit, err := prepareSourceSampleCommit(commits, &collectorBatchReceipt{key: key, fingerprint: fingerprint, allowMirror: allowMirror, created: &created})
	streamexec.ObservePhase(ctx, "collector-batch-prepare-writes", started, len(commits))
	if err != nil {
		return false, err
	}
	started = time.Now()
	err = commit(ctx)
	streamexec.ObservePhase(ctx, "collector-batch-transaction", started, len(commits))
	if err != nil {
		return false, err
	}
	if created && dispatch != nil {
		dispatch()
	}
	return created, PublishCommittedCollectorBatch(ctx, key, len(commits))
}

// PublishCommittedCollectorBatch also handles a stored receipt on redelivery.
// Subsequent windows may finish SQL after this commit, while PubAck and RAW ACK
// remain ordered. No network operation runs inside the Sample transaction.
func PublishCommittedCollectorBatch(ctx context.Context, key repo.ProgramSourceBatchKey, count int) error {
	pipeline, _ := ctx.Value(sourceSampleOrderKey{}).(*SourceSampleOrder)
	// A replay can find an already committed receipt before its predecessor
	// finishes SQL. Preserve the transitive commit fence across that window.
	if err := pipeline.awaitCommit(ctx); err != nil {
		return err
	}
	pipeline.markCommit(true)
	started := time.Now()
	err := pipeline.await(ctx, false)
	streamexec.ObservePhase(ctx, "collector-batch-wait-publish", started, count)
	if err != nil {
		return err
	}
	started = time.Now()
	err = repo.FlushProgramSourceBatchNotifications(ctx, key)
	streamexec.ObservePhase(ctx, "collector-batch-publish", started, count)
	return err
}

// IsRecordCreate identifies a standalone insert. The transaction still
// verifies local storage, schema, identity, indexes and delivery ownership.
func (w ProgramWrite) IsRecordCreate() bool {
	return w.CollectionID != "" && w.TopicID == "" && w.CloudTarget == nil &&
		w.Mode == "create" && w.Value.Record != nil && w.Value.Sample == nil &&
		w.ExpectedRevision == nil && len(w.Unset) == 0
}

func prepareSourceSampleCommit(commits []SourceSampleCommit, envelope *collectorBatchReceipt) (func(context.Context) error, error) {
	if len(commits) == 0 || len(commits) > repo.MaxProgramSourceSampleBatch {
		return nil, ErrInvalid
	}
	batches := commitsWithoutGuards(commits)
	if envelope == nil {
		raw, err := json.Marshal(batches)
		batches = nil
		if err != nil || len(raw) > 4*1024*1024 || decodeNumbers(raw, &batches) != nil {
			return nil, ErrData
		}
	} else {
		// The synchronous collector has already strictly decoded each output
		// with Parse, preserving json.Number. Only the normalized write slots
		// change here; no caller-owned slice or nested map is modified.
		for i := range batches {
			batches[i].Writes = slices.Clone(batches[i].Writes)
		}
	}
	order := make([]int, len(commits))
	count := 0
	withRecords := false
	createTable := ""
	for i, b := range batches {
		order[i] = i
		batches[i].RolloutInput = commits[i].Batch.RolloutInput
		if envelope == nil && (commits[i].Guard == nil || len(commits[i].Fingerprint) != sha256.Size*2) ||
			b.RunID == "" || len(b.RunID) > 64 || b.StreamID <= 0 || b.VersionID <= 0 || b.EntryID == "" ||
			len(b.EntryID) > 128 || b.ReceivedAt <= 0 || b.ReceivedAt > 253402300799999 ||
			len(b.Lineage) > 32 || b.Checkpoint != nil {
			return nil, ErrInvalid
		}
		run := commits[i].Claim.Run
		if run.ID != b.RunID || run.StreamID != b.StreamID || run.VersionID != b.VersionID || run.EntryID != b.EntryID {
			return nil, ErrInvalid
		}
		if envelope != nil {
			first, claim, key := commits[0].Claim, commits[i].Claim, envelope.key
			if b.StreamID != key.StreamID || b.VersionID != key.VersionID || b.EntryID != key.EntryID ||
				claim.OwnerID != first.OwnerID || claim.Version != first.Version || run.SourceID != first.Run.SourceID ||
				run.RolloutBindingIdentity != first.Run.RolloutBindingIdentity {
				return nil, ErrInvalid
			}
		}
		count += len(b.Writes)
		if envelope == nil && count > repo.MaxProgramSourceSampleBatch {
			return nil, ErrInvalid
		}
		for j, write := range b.Writes {
			// ProgramWrite.UnmarshalJSON already bounded and normalized this value
			// while decoding the batch, including exact numbers and revisions.
			normalized, err := validateDecodedProgramWrite(write, b.ReceivedAt)
			if err != nil || normalized.CloudTarget != nil || normalized.TopicID != "" {
				return nil, ErrData
			}
			record := normalized.Value.Record != nil
			if count == len(b.Writes) && j == 0 { // First actual write, after any filtered inputs.
				withRecords = record
			}
			if record != withRecords {
				return nil, ErrInvalid
			}
			if count == 1 && normalized.IsRecordCreate() {
				createTable = normalized.CollectionID
			}
			if createTable != "" {
				first := batches[0]
				if envelope != nil || len(b.Writes) != 1 || !normalized.IsRecordCreate() || normalized.CollectionID != createTable ||
					b.StreamID != first.StreamID || b.VersionID != first.VersionID || b.EntryID != first.EntryID {
					return nil, ErrInvalid
				}
			} else if record && (normalized.Mode != "upsert" || normalized.Value.Sample == nil || normalized.ExpectedRevision != nil || b.StreamID != batches[0].StreamID) {
				return nil, ErrInvalid
			}
			if envelope != nil && len(b.Writes) == 1 {
				normalized.Value.repeatedTime = commits[i].RepeatedTime
			}
			batches[i].Writes[j] = normalized
		}
	}
	if envelope == nil {
		sort.SliceStable(order, func(i, j int) bool { return batches[order[i]].StreamID < batches[order[j]].StreamID })
	}
	claims := make([]repo.ProgramSourceSampleClaim, len(order))
	receipts := make([]repo.ProgramSourceReceipt, len(order))
	rows := make([]repo.UnsSample, 0, count)
	for j, i := range order {
		b := batches[i]
		claims[j] = commits[i].Claim
		receipts[j] = repo.ProgramSourceReceipt{RunID: b.RunID, Fingerprint: commits[i].Fingerprint,
			Details: repo.ProgramSourceCommitDetails{InputReceivedAt: b.ReceivedAt, StreamID: b.StreamID, VersionID: b.VersionID, EntryID: b.EntryID, WriteCount: len(b.Writes), ReplayExpiresAt: repo.StreamRawExpiry(claims[j].Run.MessageID)}}
		for _, write := range b.Writes {
			rows = append(rows, programSampleRow(b, write))
		}
	}
	return func(ctx context.Context) error {
		return commitSourceSamples(ctx, batches, order, claims, receipts, rows, withRecords, envelope)
	}, nil
}

func commitSourceSamples(ctx context.Context, batches []ProgramCommit, order []int, claims []repo.ProgramSourceSampleClaim, receipts []repo.ProgramSourceReceipt, prepared []repo.UnsSample, withRecords bool, envelope *collectorBatchReceipt) error {
	pipeline, _ := ctx.Value(sourceSampleOrderKey{}).(*SourceSampleOrder)
	independent, _ := ctx.Value(independentCollectorPartitionKey{}).(bool)
	started := time.Now()
	err := pipeline.await(ctx, withRecords)
	if envelope != nil {
		streamexec.ObservePhase(ctx, "collector-batch-wait-start", started, len(batches))
	}
	if err != nil {
		return err
	}
	return repo.NewUnsMetaRepo(ctx).SampleWriteTransaction(ctx, func(tx *gorm.DB) error {
		if err := lockMetadata(tx, true); err != nil {
			return err
		}
		if envelope != nil {
			// Older individual writers take the Stream lock before the receipt's
			// diagnostic counter. Keep the same order during mixed-version drains.
			started := time.Now()
			group, _ := ctx.Value(collectorGroupGuardKey{}).(*collectorGroupGuard)
			var err error
			if group != nil && group.claim != nil {
				err = repo.RecheckProgramSourceBatchOwner(tx, *group.claim, claims[0])
			} else {
				err = repo.GuardProgramSourceBatch(tx, claims[0], independent || pipeline != nil && withRecords)
				if err == nil && group != nil {
					claim := claims[0]
					group.claim = &claim
				}
			}
			streamexec.ObservePhase(ctx, "collector-batch-guard", started, len(batches))
			if err != nil {
				return err
			}
			policies, preloadedDocs, err := sourceSampleBatchPolicies(ctx, tx, batches, order, receipts, envelope.allowMirror, true)
			if err != nil {
				return err
			}
			started = time.Now()
			created, err := repo.ReserveProgramSourceBatch(tx, envelope.key, envelope.fingerprint, receipts)
			streamexec.ObservePhase(ctx, "collector-batch-reserve", started, len(batches))
			if err != nil || !created {
				return err
			}
			if envelope.created != nil {
				*envelope.created = true
			}
			err = repo.WithProgramSourceBatchNotifications(tx, envelope.key, func(tx *gorm.DB) error {
				err := writeSourceSampleBatches(ctx, tx, batches, order, claims, receipts, prepared, policies, preloadedDocs, withRecords, pipeline, true)
				started = time.Now()
				return err
			})
			streamexec.ObservePhase(ctx, "collector-batch-freeze-events", started, len(batches))
			if err != nil {
				return err
			}
			started = time.Now()
			err = pipeline.awaitCommit(ctx)
			streamexec.ObservePhase(ctx, "collector-batch-wait-commit", started, len(batches))
			return err
		}
		if err := repo.GuardProgramSourceSampleCommits(tx, claims, pipeline != nil && withRecords); err != nil {
			return err
		}
		policies, preloadedDocs, err := sourceSampleBatchPolicies(ctx, tx, batches, order, receipts, !withRecords, false)
		if err != nil {
			return err
		}
		if err := writeSourceSampleBatches(ctx, tx, batches, order, claims, receipts, prepared, policies, preloadedDocs, withRecords, pipeline, false); err != nil {
			return err
		}
		return pipeline.await(ctx, false)
	})
}

func sourceSampleBatchPolicies(ctx context.Context, tx *gorm.DB, batches []ProgramCommit, order []int, receipts []repo.ProgramSourceReceipt, allowMirror, sealed bool) (map[string]repo.CollectionStoragePolicy, map[string]Document, error) {
	// A receipt for a synchronized Collection represents durable Edge
	// acceptance. A later Fleet receipt represents the center commit.
	policies := make(map[string]repo.CollectionStoragePolicy)
	preloadedDocs := make(map[string]Document)
	for position, i := range order {
		receipts[position].Details.LocalAcceptance = false
		for _, write := range batches[i].Writes {
			policy, found := policies[write.CollectionID]
			if !found {
				doc, cachedPolicy, handled, cacheErr := cachedWritableLocalSampleCollection(ctx, tx, write.CollectionID)
				// Replayed receipts bypass document validation; fresh writes use the normal validation path on a cache miss.
				if cacheErr != nil {
					handled = false
				}
				if handled {
					policy = cachedPolicy
					preloadedDocs[write.CollectionID] = doc
				} else {
					var err error
					policy, err = repo.CollectionStorage(tx, write.CollectionID)
					if err != nil {
						return nil, nil, err
					}
				}
				policies[write.CollectionID] = policy
			}
			if policy.Mode != "local" {
				if !allowMirror || sealed && policy.Mode != "both" {
					return nil, nil, ErrInvalid
				}
				receipts[position].Details.LocalAcceptance = true
			}
		}
	}
	return policies, preloadedDocs, nil
}

func writeSourceSampleBatches(ctx context.Context, tx *gorm.DB, batches []ProgramCommit, order []int, claims []repo.ProgramSourceSampleClaim, receipts []repo.ProgramSourceReceipt, prepared []repo.UnsSample, policies map[string]repo.CollectionStoragePolicy, preloadedDocs map[string]Document, withRecords bool, pipeline *SourceSampleOrder, batchReserved bool) error {
	var created map[string]bool
	var err error
	if !batchReserved {
		created, err = repo.ReserveProgramSourceCommits(tx, receipts)
		if err != nil {
			return err
		}
	}
	locks := make([]repo.UnsRecordLock, 0, len(prepared))
	times := make([]time.Time, 0, len(prepared))
	rows := make([]repo.UnsSample, 0, len(prepared))
	notifications := make([]repo.MetadataResourceEvent, 0, len(prepared))
	var recordWrites []ProgramWrite
	collectionDocs := make(map[string]Document)
	var enforceUniqueIndexes bool
	hasMirrors := false
	offset := 0
	for position, i := range order {
		b := batches[i]
		batchRows := prepared[offset : offset+len(b.Writes)]
		offset += len(b.Writes)
		if !batchReserved && !created[b.RunID] {
			continue
		}
		if len(b.Writes) == 0 {
			run := claims[position].Run
			repo.StageCommittedProgramSample(tx, repo.CommittedProgramSample{ExecutionOnly: true,
				StreamID: run.StreamID, VersionID: run.VersionID, SourceID: run.SourceID, RunID: run.ID, EntryID: run.EntryID,
				ResourceRef: run.InputResourceRef, Generation: run.RolloutBindingIdentity, ReceivedAt: run.InputReceivedAt})
		}
		for ordinal, write := range b.Writes {
			// Topic views require their own binding checks. The plain Collection
			// path can use a single schema and storage lookup per Collection.
			if write.TopicID != "" {
				return ErrInvalid
			}
			doc, exists := collectionDocs[write.CollectionID]
			if !exists {
				policy := policies[write.CollectionID]
				hasMirrors = hasMirrors || policy.Mode == "both"
				if !(batchReserved && policy.Mode == "both") {
					if err := validateProgramSampleStorage(policy); err != nil {
						return err
					}
				}
				var preloaded bool
				doc, preloaded = preloadedDocs[write.CollectionID]
				if !preloaded {
					doc, err = programWriteDocument(ctx, tx, write)
					if err != nil {
						return err
					}
				}
				if withRecords {
					for _, index := range doc.Indexes {
						if index.Unique {
							if !batchReserved {
								return ErrInvalid // Legacy windows fall back to ordered inputs.
							}
							enforceUniqueIndexes = true
						}
					}
				}
				collectionDocs[write.CollectionID] = doc
			}
			if !ValidID(write.Value.RecordID) {
				return ErrInvalid
			}
			if err := validateProgramWriteDocument(write, doc); err != nil {
				return err
			}
			locks = append(locks, repo.UnsRecordLock{CollectionID: write.CollectionID, RecordID: write.Value.RecordID})
			row := batchRows[ordinal]
			rows = append(rows, row)
			if write.Value.Sample == nil {
				if policies[write.CollectionID].Mode != "local" || batchReserved || doc.SampleSchemaMode == RecordSampleSchemaMode {
					return ErrInvalid
				}
			} else if doc.SamplePolicy.StoreHistory() {
				times = append(times, row.Time)
			} else if policies[write.CollectionID].Mode != "local" {
				return repo.ErrStorageOperation
			}
			id := programOutputID(b.RunID, ordinal, write.CollectionID, write.Value.RecordID)
			notifications = append(notifications, programSourceSampleEvent(b, write, id))
			if withRecords {
				recordWrites = append(recordWrites, write)
			}
		}
	}
	if len(rows) == 0 {
		return nil
	}
	// A single MQTT delivery can fan out to many tag Samples. Prepare all
	// chunks before taking any Record locks, within this one transaction.
	started := time.Now()
	prepareWrites := repo.PrepareUnsSampleWrites
	if independent, _ := ctx.Value(independentCollectorPartitionKey{}).(bool); batchReserved && independent {
		prepareWrites = repo.PrepareIndependentSampleWrites
	}
	for group := range slices.Chunk(times, repo.MaxProgramSourceSampleBatch) {
		if err := prepareWrites(tx, group...); err != nil {
			return err
		}
	}
	streamexec.ObservePhase(ctx, "collector-batch-prepare-storage", started, len(rows))
	started = time.Now()
	if err := repo.LockUnsRecords(tx, locks...); err != nil {
		return err
	}
	streamexec.ObservePhase(ctx, "collector-batch-lock-records", started, len(rows))
	if withRecords {
		if recordWrites[0].Value.Sample == nil {
			return writeSourceRecordCreates(ctx, tx, recordWrites, notifications)
		}
		if enforceUniqueIndexes && !hasMirrors {
			// A unique field can depend on a preceding edit to a different
			// Record. Use the indexed writer in input order under this receipt.
			for _, i := range order {
				for ordinal, write := range batches[i].Writes {
					if err := commitProgramWrite(ctx, tx, batches[i], ordinal, write, collectionDocs[write.CollectionID]); err != nil {
						return err
					}
				}
			}
			return nil
		}
		// Unique fields can conflict across distinct Record IDs. Only plain
		// collectors may let their successor start before this window finishes.
		if !hasMirrors {
			pipeline.locked()
		}
		return writeSourceRecordSamples(ctx, tx, collectionDocs, recordWrites, rows, notifications, policies, hasMirrors, enforceUniqueIndexes)
	}
	started = time.Now()
	if err := requireProgramSampleParents(tx, locks, collectionDocs, notifications); err != nil {
		return err
	}
	streamexec.ObservePhase(ctx, "collector-batch-check-parents", started, len(rows))
	type sampleWrites struct {
		rows   []repo.UnsSample
		events []repo.MetadataResourceEvent
	}
	local := sampleWrites{}
	mirrored := make(map[string]*sampleWrites)
	events := make(map[string][]repo.MetadataResourceEvent)
	for i, row := range rows {
		if !collectionDocs[row.CollectionID].SamplePolicy.StoreHistory() {
			event := notifications[i]
			stageProgramSample(tx, event, false, collectionDocs[row.CollectionID].SamplePolicy.PublishRealtime())
			events[row.CollectionID] = append(events[row.CollectionID], event)
			continue
		}
		group := &local
		if policies[row.CollectionID].Mode == "both" {
			group = mirrored[row.CollectionID]
			if group == nil {
				group = &sampleWrites{}
				mirrored[row.CollectionID] = group
			}
		}
		group.rows = append(group.rows, row)
		group.events = append(group.events, notifications[i])
	}
	insert := func(group sampleWrites, policy repo.CollectionStoragePolicy) error {
		if err := authorizeCollectionStorageWrite(tx, policy); err != nil {
			return err
		}
		started := time.Now()
		directBackfill := batchReserved && policy.Mode == "both"
		var keys map[repo.SampleKey]bool
		var err error
		if directBackfill {
			keys, err = repo.InsertCollectorSamplesWithBackfill(tx, policy, group.rows)
		} else {
			keys, err = repo.InsertSamples(tx, group.rows)
		}
		streamexec.ObservePhase(ctx, "collector-batch-insert-samples", started, len(group.rows))
		if err != nil {
			return err
		}
		var deliveries []SampleInput
		for i, event := range group.events {
			key := group.rows[i].Key()
			inserted := keys == nil || keys[key]
			stageProgramSample(tx, event, !inserted, collectionDocs[event.CollectionID].SamplePolicy.PublishRealtime())
			if !inserted {
				continue
			}
			delete(keys, key)
			events[event.CollectionID] = append(events[event.CollectionID], event)
			if policy.Mode == "both" && !batchReserved {
				data := event.Data.(IngestValue)
				deliveries = append(deliveries, SampleInput{RecordID: data.RecordID, Time: data.Time, Quality: data.Quality, Data: data.Sample})
			}
		}
		if len(deliveries) > 0 {
			return routeCollectionSamples(ctx, tx, policy, deliveries)
		}
		return nil
	}
	if err := insert(local, repo.CollectionStoragePolicy{}); err != nil {
		return err
	}
	for collection, group := range mirrored {
		if err := insert(*group, policies[collection]); err != nil {
			return err
		}
	}
	started = time.Now()
	for collection, batch := range events {
		if err := repo.EnqueueCollectionEventBatch(ctx, tx, collection, batch); err != nil {
			return err
		}
	}
	streamexec.ObservePhase(ctx, "collector-batch-enqueue-events", started, len(rows))
	return nil
}

func commitsWithoutGuards(commits []SourceSampleCommit) []ProgramCommit {
	batches := make([]ProgramCommit, len(commits))
	for i, commit := range commits {
		batches[i] = commit.Batch
	}
	return batches
}

func requireProgramSampleParents(tx *gorm.DB, locks []repo.UnsRecordLock, docs map[string]Document, events []repo.MetadataResourceEvent) error {
	keys := make(map[repo.UnsRecordLock]struct{}, len(locks))
	var values, typed [][]any
	for _, lock := range locks {
		if _, ok := keys[lock]; !ok {
			keys[lock] = struct{}{}
			if docs[lock.CollectionID].SampleSchemaMode == RecordSampleSchemaMode {
				typed = append(typed, []any{lock.CollectionID, lock.RecordID})
			} else {
				values = append(values, []any{lock.CollectionID, lock.RecordID})
			}
		}
	}
	if len(typed) > 0 {
		var parents []repo.UnsRecord
		err := tx.Select("id,collection_id, CASE WHEN data->'sampleSchema' IS NULL THEN '{}'::jsonb ELSE jsonb_build_object('sampleSchema',data->'sampleSchema') END AS data").Where("(collection_id,id) IN ?", typed).Find(&parents).Error
		if err != nil {
			return err
		}
		if len(parents) != len(typed) {
			return repo.ErrNotFound
		}
		schemas := make(map[repo.UnsRecordLock]*Schema, len(typed))
		for _, parent := range parents {
			schema, err := docs[parent.CollectionID].RecordSampleSchema(parent.Data)
			if err != nil {
				return err
			}
			schemas[repo.UnsRecordLock{CollectionID: parent.CollectionID, RecordID: parent.ID}] = schema
		}
		for _, event := range events {
			if schema, ok := schemas[repo.UnsRecordLock{CollectionID: event.CollectionID, RecordID: event.RecordID}]; ok {
				value := event.Data.(IngestValue)
				if err := validateSampleWithQuality(schema, value.Sample, value.Quality); err != nil {
					return err
				}
			}
		}
	}
	if len(values) == 0 {
		return nil
	}
	encoded, err := json.Marshal(values)
	if err != nil {
		return err
	}
	var count int64
	if err := tx.Raw(`SELECT count(*) FROM jsonb_array_elements(?::jsonb) AS wanted(value)
		JOIN public.uns_record AS record ON record.collection_id=wanted.value->>0 AND record.id=wanted.value->>1
		WHERE record.deleted_at IS NULL`, string(encoded)).Scan(&count).Error; err != nil {
		return err
	}
	if count != int64(len(values)) {
		return repo.ErrNotFound
	}
	return nil
}

func programSourceSampleEvent(batch ProgramCommit, write ProgramWrite, id string) repo.MetadataResourceEvent {
	return repo.MetadataResourceEvent{MessageID: id, CollectionID: write.CollectionID, RecordID: write.Value.RecordID,
		StreamID: batch.StreamID, VersionID: batch.VersionID, EntryID: batch.EntryID, ReceivedAt: batch.ReceivedAt,
		Data: write.Value, Change: "sample", Lineage: batch.Lineage, ObservationSourceID: batch.RolloutInput.SourceID,
		ObservationRunID: batch.RunID, StreamBindingIdentity: batch.RolloutInput.BindingIdentity}
}

func stageProgramSample(tx *gorm.DB, event repo.MetadataResourceEvent, repeatedTime, realtimeEnabled bool) {
	data := event.Data.(IngestValue)
	if data.repeatedTime != nil {
		*data.repeatedTime = repeatedTime
	}
	repo.StageCommittedProgramSample(tx, repo.CommittedProgramSample{
		RunID: event.ObservationRunID, StreamID: event.StreamID, VersionID: event.VersionID, SourceID: event.ObservationSourceID,
		EntryID: event.EntryID, CollectionID: event.CollectionID, RecordID: event.RecordID,
		Generation: event.StreamBindingIdentity, Quality: data.Quality, Values: data.Sample,
		ReceivedAt: event.ReceivedAt, SampleTimeMS: data.Time, RepeatedTime: repeatedTime, RealtimeEnabled: realtimeEnabled,
	})
}

// Called only after the ordinary window has locked the identities, checked
// ownership and schemas, and removed committed deliveries. Any conflict rolls
// back receipts and events as well, before the worker retries in input order.
func writeSourceRecordCreates(ctx context.Context, tx *gorm.DB, writes []ProgramWrite, events []repo.MetadataResourceEvent) error {
	safe, err := canBatchRecordCreates(tx)
	if err != nil {
		return err
	}
	if !safe {
		return ErrInvalid
	}
	now := time.Now().UnixMilli()
	rows := make([]repo.UnsRecord, len(writes))
	for i, w := range writes {
		data := mustJSON(w.Value.Record)
		if len(data) > 256*1024 {
			return ErrData
		}
		rows[i] = repo.UnsRecord{CollectionID: w.CollectionID, ID: w.Value.RecordID, Data: data, Revision: 1, CreatedAt: now, UpdatedAt: now}
		events[i].Change = "record"
	}
	if err := repo.WriteProgramRecords(tx, rows, nil, now); err != nil {
		return err
	}
	return repo.StageProgramWindowEvents(ctx, tx, events)
}
