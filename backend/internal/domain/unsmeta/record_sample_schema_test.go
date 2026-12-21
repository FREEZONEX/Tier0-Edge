package unsmeta

import (
	"context"
	"encoding/json"
	"errors"
	"strings"
	"sync"
	"testing"
	"time"

	"backend/internal/repo"
	"backend/internal/testkit"
	"github.com/stretchr/testify/require"
	"gorm.io/gorm"
)

func typedSampleSchema(value Schema) *Schema {
	closed := false
	return &Schema{Type: "object", Properties: map[string]Schema{"value": value}, Required: []string{"value"}, AdditionalProperties: &closed}
}

func TestSampleParentBatchRequiresEachLiveRecord(t *testing.T) {
	store, _ := testkit.NewTestDB(t)
	ctx := context.Background()
	service := New()
	created, err := service.CreateCollection(ctx, "", Document{Name: "Batch parents", RecordSchema: &Schema{Type: "object"}, SampleSchema: &Schema{Type: "object"}})
	require.NoError(t, err)
	collection := created["collection"].(repo.UnsMeta).ID
	for _, id := range []string{"first", "second"} {
		_, err := service.SaveRecord(ctx, collection, id, 0, map[string]any{})
		require.NoError(t, err)
	}
	locks := []repo.UnsRecordLock{{CollectionID: collection, RecordID: "first"}, {CollectionID: collection, RecordID: "first"}, {CollectionID: collection, RecordID: "second"}}
	docs := map[string]Document{collection: {SampleSchema: &Schema{Type: "object"}}}
	require.NoError(t, requireProgramSampleParents(store.UnsDB(), locks, docs, nil))
	missing := append(append([]repo.UnsRecordLock(nil), locks...), repo.UnsRecordLock{CollectionID: collection, RecordID: "missing"})
	require.ErrorIs(t, requireProgramSampleParents(store.UnsDB(), missing, docs, nil), repo.ErrNotFound)
	typedDocs := map[string]Document{collection: {SampleSchemaMode: RecordSampleSchemaMode, SampleSchema: &Schema{Type: "object"}}}
	require.NoError(t, requireProgramSampleParents(store.UnsDB(), locks, typedDocs, nil))
	require.NoError(t, store.UnsDB().Model(&repo.UnsRecord{}).Where("collection_id=? AND id=?", collection, "second").Update("deleted_at", time.Now()).Error)
	require.ErrorIs(t, requireProgramSampleParents(store.UnsDB(), locks, typedDocs, nil), repo.ErrNotFound)
	require.NoError(t, store.UnsDB().Where("collection_id=? AND id=?", collection, "second").Delete(&repo.UnsRecord{}).Error)
	require.ErrorIs(t, requireProgramSampleParents(store.UnsDB(), locks, docs, nil), repo.ErrNotFound)
}

func TestRecordSampleSchemaContract(t *testing.T) {
	defaultSchema := typedSampleSchema(Schema{Type: "string"})
	doc := Document{Name: "Points", RecordSchema: &Schema{Type: "object"}, SampleSchema: defaultSchema}
	row := map[string]any{"sampleSchema": true}
	schema, err := doc.EffectiveSampleSchema(row)
	require.NoError(t, err)
	require.Same(t, defaultSchema, schema)
	doc.SampleSchemaMode = "record"
	require.NoError(t, doc.Validate("collection"))
	require.ErrorIs(t, doc.Validate("topic"), ErrSchema)
	schema, err = doc.EffectiveSampleSchema(nil)
	require.NoError(t, err)
	require.Same(t, defaultSchema, schema)
	for _, bad := range []any{nil, true, map[string]any{"type": "object", "invalid": true}, map[string]any{"type": "boolean"}, map[string]any{"type": "object", "properties": map[string]any{"_meta": map[string]any{"type": "string"}}}} {
		_, err = doc.EffectiveSampleSchema(map[string]any{"sampleSchema": bad})
		require.ErrorIs(t, err, ErrSchema)
	}
	doc.Indexes = []IndexSpec{{Target: "samples", Path: "value"}}
	require.ErrorIs(t, doc.Validate("collection"), ErrSchema)
	doc.Indexes = nil
	doc.SampleSchemaMode = "typo"
	require.ErrorIs(t, doc.Validate("collection"), ErrSchema)
}

func TestStoredNullableSampleQueryTypes(t *testing.T) {
	row := func(typ string) repo.UnsMeta {
		return repo.UnsMeta{Data: json.RawMessage(`{"name":"Readings","recordSchema":{"type":"object"},"sampleSchema":{"type":"object","properties":{"series":{"type":"array","items":{"type":` + typ + `,"enum":[9007199254740993]}}}}}`)}
	}
	for _, typ := range []string{`["integer","null"]`, `["null","integer"]`} {
		stored := row(typ)
		doc, err := decodeSampleQueryDefinition(stored)
		require.NoError(t, err)
		items := doc.SampleSchema.Properties["series"].Items
		require.Equal(t, "integer", items.Type)
		require.Equal(t, json.Number("9007199254740993"), items.Enum[0])
		_, err = decode(stored)
		require.Error(t, err, "the strict metadata/write reader must not accept the query projection")
	}
	for _, typ := range []string{`["integer","string"]`, `["null","null"]`, `["integer"]`, `["number","integer","null"]`, `[{}, "null"]`, `["object","null"]`} {
		_, err := decodeSampleQueryDefinition(row(typ))
		require.ErrorIs(t, err, ErrSchema, typ)
	}
	stored := row(`["null","integer"]`)
	stored.Data = json.RawMessage(strings.Replace(string(stored.Data), `"recordSchema":{"type":"object"}`, `"recordSchema":{"type":["object","null"]}`, 1))
	_, err := decodeSampleQueryDefinition(stored)
	require.Error(t, err, "unrelated malformed metadata must still be rejected")
}

func TestRecordWriteWithIndependentNullableSample(t *testing.T) {
	store, _ := testkit.NewTestDB(t)
	db := store.UnsDB()
	ctx := context.Background()
	service := New()
	const def = `{"name":"Meters","recordSchema":{"type":"object","properties":{"serial":{"type":"string"}},"required":["serial"]},"sampleSchema":{"type":"object","properties":{"rpm":{"type":["integer","null"]}}}}`
	require.NoError(t, db.Exec(`INSERT INTO uns_meta(kind,id,data,created_at,updated_at) VALUES ('collection','meters',?::jsonb,1,1)`, def).Error)

	_, err := service.SaveRecord(ctx, "meters", "pump", 0, map[string]any{"serial": 42})
	var mismatch *SchemaMismatchError
	require.ErrorAs(t, err, &mismatch)
	require.Equal(t, "/serial", mismatch.Path)
	created, err := service.SaveRecord(ctx, "meters", "pump", 0, map[string]any{"serial": "QA"})
	require.NoError(t, err)
	require.EqualValues(t, 1, created.Revision)
	var unchanged bool
	require.NoError(t, db.Raw(`SELECT data = ?::jsonb FROM uns_meta WHERE kind='collection' AND id='meters'`, def).Scan(&unchanged).Error)
	require.True(t, unchanged, "creating a Record must preserve the stored Sample definition")

	// A per-Record Sample declaration is not independent of the Record payload.
	require.NoError(t, db.Exec(`UPDATE uns_meta SET data=data || '{"sampleSchemaMode":"record"}'::jsonb WHERE kind='collection' AND id='meters'`).Error)
	_, err = service.SaveRecord(ctx, "meters", "pump", 1, map[string]any{"serial": "updated"})
	require.ErrorIs(t, err, ErrSchema)
	current, err := repo.NewUnsMetaRepo(ctx).Record(ctx, "meters", "pump")
	require.NoError(t, err)
	require.EqualValues(t, 1, current.Revision)
	require.JSONEq(t, `{"serial":"QA"}`, string(current.Data))
}

func TestMirroredRecordSampleValidationRollsBackDelivery(t *testing.T) {
	store, _ := testkit.NewTestDB(t)
	require.NoError(t, repo.ConfigureResourceEventPublisher(store.UnsDB(), func(context.Context, string, string, []byte) error { return nil }))
	ctx := context.Background()
	service := New()
	table, err := service.Save(ctx, "points", "collection", 0, Document{Name: "Points", RecordSchema: &Schema{Type: "object"}, SampleSchema: &Schema{Type: "object"}, SampleSchemaMode: RecordSampleSchemaMode})
	require.NoError(t, err)
	db := store.UnsDB()
	require.NoError(t, repo.SaveGlobalStorage(db, repo.GlobalStoragePolicy{ID: "edge", Mode: "both", CenterID: "center", Revision: 1}))
	require.NoError(t, repo.SaveStorageSyncScope(db, repo.StorageSyncScope{ID: "edge", Mode: "selected", CollectionIDs: []string{table.ID}, Revision: 1}))
	require.NoError(t, db.Create(&repo.StorageCollectionMapping{CollectionID: table.ID, CenterID: "center", TargetCollectionID: "target", SourceRevision: table.Revision}).Error)

	now := time.Now().UnixMilli()
	write := ProgramWrite{CollectionID: table.ID, ProgramWriteOptions: ProgramWriteOptions{Mode: "upsert"},
		Value: IngestValue{RecordID: "running", Time: now, Record: map[string]any{"sampleSchema": typedSampleSchema(Schema{Type: "boolean"})}, Sample: map[string]any{"value": true}}}
	accepted, err := CommitProgram(ctx, ProgramCommit{RunID: "first-reading", StreamID: 1, VersionID: 1, EntryID: "collect", ReceivedAt: now, Writes: []ProgramWrite{write}})
	require.NoError(t, err)
	require.True(t, accepted)
	next := SampleInput{RecordID: "running", Time: now + 1, Data: map[string]any{"value": false}}
	bad := SampleInput{RecordID: "running", Time: now + 2, Data: map[string]any{"value": "off"}}
	_, err = service.AppendSamples(ctx, table.ID, []SampleInput{next, bad})
	require.ErrorIs(t, err, ErrData)
	counts := func(want int64) {
		t.Helper()
		var count int64
		require.NoError(t, db.Table("uns_collection_storage_outbox").Count(&count).Error)
		require.Equal(t, want, count)
		require.NoError(t, db.Model(&repo.UnsSample{}).Where("collection_id=?", table.ID).Count(&count).Error)
		require.Equal(t, want, count)
	}
	counts(1)
	_, err = service.AppendSamples(ctx, table.ID, []SampleInput{next})
	require.NoError(t, err)
	counts(2)
}

func TestTypedSamplesPerRecord(t *testing.T) {
	store, _ := testkit.NewTestDB(t)
	require.NoError(t, repo.ConfigureResourceEventPublisher(store.UnsDB(), func(context.Context, string, string, []byte) error { return nil }))
	ctx := context.Background()
	svc := New()
	target, err := svc.CreateCollection(ctx, "", Document{Name: "Plant points", RecordSchema: &Schema{Type: "object"}, SampleSchema: typedSampleSchema(Schema{Type: "string"}), SampleSchemaMode: "record"})
	require.NoError(t, err)
	cid := target["collection"].(repo.UnsMeta).ID
	now := time.Now().UnixMilli()
	point := func(id string, data map[string]any, value any, offset int64) ProgramWrite {
		return ProgramWrite{CollectionID: cid, ProgramWriteOptions: ProgramWriteOptions{Mode: "upsert"}, Value: IngestValue{RecordID: id, Record: data, Time: now + offset, Sample: map[string]any{"value": value}}}
	}
	commit := func(id string, writes ...ProgramWrite) error {
		_, err := CommitProgram(ctx, ProgramCommit{RunID: id, StreamID: 10, VersionID: 1, EntryID: "collect", ReceivedAt: now, Writes: writes})
		return err
	}
	count := func(want int64) {
		t.Helper()
		var n int64
		require.NoError(t, store.UnsDB().Model(&repo.UnsSample{}).Where("collection_id=?", cid).Count(&n).Error)
		require.Equal(t, want, n)
	}
	record := func(value Schema) map[string]any {
		return map[string]any{"sampleSchema": typedSampleSchema(value)}
	}
	number := record(Schema{Type: "number", Unit: "°C"})
	boolean := record(Schema{Type: "boolean"})
	array := record(Schema{Type: "array", Items: &Schema{Type: "object", Properties: map[string]Schema{"axis": {Type: "integer"}}, Required: []string{"axis"}}})
	require.NoError(t, commit("mixed-points", point("temperature", number, 18.5, 0), point("running", boolean, true, 0), point("axes", array, []any{map[string]any{"axis": 12}}, 0), point("label", map[string]any{}, "A", 0)))
	count(4)
	first, err := repo.NewUnsMetaRepo(ctx).Record(ctx, cid, "temperature")
	require.NoError(t, err)
	samples, err := svc.Samples(ctx, cid, "temperature", now, now+1, 1, 10)
	require.NoError(t, err)
	require.JSONEq(t, `{"value":18.5}`, string(samples["list"].([]map[string]any)[0]["data"].(json.RawMessage)))
	_, err = svc.SaveRecord(ctx, cid, "temperature", first.Revision, boolean)
	require.ErrorIs(t, err, ErrSchemaInUse)
	require.NoError(t, commit("partial", point("temperature", map[string]any{"label": "inlet"}, 21, 1)))
	require.ErrorIs(t, commit("atomic", point("would-roll-back", boolean, false, 2), point("axes", map[string]any{}, []any{map[string]any{"axis": false}}, 2)), ErrData)
	_, err = repo.NewUnsMetaRepo(ctx).Record(ctx, cid, "would-roll-back")
	require.ErrorIs(t, err, repo.ErrNotFound)
	direct := []SampleInput{{RecordID: "running", Time: now + 3, Data: map[string]any{"value": false}}, {RecordID: "temperature", Time: now + 3, Data: map[string]any{"value": false}}}
	_, err = svc.AppendSamples(ctx, cid, direct)
	require.ErrorIs(t, err, ErrData)
	_, err = svc.AppendFleetSamples(ctx, cid, direct)
	require.ErrorIs(t, err, ErrData)
	count(5)
	_, err = svc.AppendSamples(ctx, cid, direct[:1])
	require.NoError(t, err)
	sampleOnly := point("running", nil, "wrong", 3)
	sampleOnly.Mode = ""
	_, err = PreviewProgramWrite(ctx, sampleOnly, now)
	require.ErrorIs(t, err, ErrData)
	preview, err := PreviewProgramWrites(ctx, []ProgramWrite{point("draft", boolean, false, 4), point("draft", number, 1, 5)}, now)
	require.NoError(t, err)
	require.Equal(t, "created", preview[0].Status)
	require.Equal(t, "error", preview[1].Status)
	m := Mapping{CollectionID: cid, RecordID: "mapped", RecordPath: "record", SampleEnabled: true, SamplePath: "sample"}
	payload := map[string]any{"record": boolean, "sample": map[string]any{"value": 0}}
	require.ErrorIs(t, CommitMapped(ctx, "mapped-bad", m, payload, now+6), ErrData)
	payload["sample"] = map[string]any{"value": true}
	require.NoError(t, CommitMapped(ctx, "mapped-accepted", m, payload, now+6))
	count(7)
	// The direct, pure Source path can write a Sample without repeating the Record definition.
	source := ProgramCommit{RunID: "source-sample", StreamID: 11, VersionID: 1, EntryID: "read", ReceivedAt: now + 7, Writes: []ProgramWrite{sampleOnly}}
	_, err = CommitSourceProgram(ctx, source, strings.Repeat("0", 64), func(*gorm.DB) error { return nil })
	require.ErrorIs(t, err, ErrData)
	source.Writes[0].Value.Time = now + 7
	source.Writes[0].Value.Sample["value"] = false
	_, err = CommitSourceProgram(ctx, source, strings.Repeat("0", 64), func(*gorm.DB) error { return nil })
	require.NoError(t, err)
	count(8)

	// The grouped Source fast path fetches definitions for distinct Records at once.
	locks := []repo.UnsRecordLock{{CollectionID: cid, RecordID: "temperature"}, {CollectionID: cid, RecordID: "running"}}
	docs := map[string]Document{cid: {SampleSchemaMode: RecordSampleSchemaMode, SampleSchema: &Schema{Type: "object"}}}
	events := []repo.MetadataResourceEvent{
		{CollectionID: cid, RecordID: "temperature", Data: IngestValue{Sample: map[string]any{"value": json.Number("20.1")}}},
		{CollectionID: cid, RecordID: "running", Data: IngestValue{Sample: map[string]any{"value": false}}},
	}
	require.NoError(t, requireProgramSampleParents(store.UnsDB(), locks, docs, events))
	events[1].Data = events[0].Data
	require.ErrorIs(t, requireProgramSampleParents(store.UnsDB(), locks, docs, events), ErrData)

	unused, err := svc.SaveRecord(ctx, cid, "unused", 0, number)
	require.NoError(t, err)
	_, err = svc.SaveRecord(ctx, cid, "unused", unused.Revision, boolean)
	require.NoError(t, err)
	_, err = svc.Save(ctx, "", "topic", 0, Document{Name: "Selected point", ViewMode: "fields", Fields: []FieldBinding{{Name: "running", Kind: "sample", CollectionID: cid, RecordID: "unused", FieldPath: "value"}}})
	require.NoError(t, err)
	_, err = svc.SaveRecord(ctx, cid, "unused", unused.Revision+1, number)
	require.ErrorIs(t, err, ErrSchemaInUse)

	// Row locks order the first append versus a simultaneous redefinition. Either can
	// succeed, but they must never leave a number in the history of a boolean Record.
	unused, err = svc.SaveRecord(ctx, cid, "race", 0, number)
	require.NoError(t, err)
	var appendErr, changeErr error
	var wg sync.WaitGroup
	wg.Add(2)
	go func() {
		defer wg.Done()
		_, appendErr = svc.AppendSamples(ctx, cid, []SampleInput{{RecordID: "race", Time: now, Data: map[string]any{"value": 8}}})
	}()
	go func() {
		defer wg.Done()
		_, changeErr = svc.SaveRecord(ctx, cid, "race", unused.Revision, boolean)
	}()
	wg.Wait()
	require.True(t, appendErr == nil && errors.Is(changeErr, ErrSchemaInUse) || changeErr == nil && errors.Is(appendErr, ErrData), "append=%v, schema change=%v", appendErr, changeErr)
}

func TestNonGoodQualityEmptySampleValidation(t *testing.T) {
	schema := typedSampleSchema(Schema{Type: "number"})
	// Good or missing quality still requires declared fields.
	require.Error(t, validateSampleWithQuality(schema, map[string]any{}, ""))
	require.Error(t, validateSampleWithQuality(schema, map[string]any{}, "Good"))
	require.Error(t, validateSampleWithQuality(schema, map[string]any{}, "GoodLocalOverride"))
	// Explicit non-Good quality allows empty {} without fabricating a value.
	require.NoError(t, validateSampleWithQuality(schema, map[string]any{}, "BadSensorFailure"))
	require.NoError(t, validateSampleWithQuality(schema, map[string]any{}, "UncertainLastUsableValue"))
	require.NoError(t, validateSampleWithQuality(schema, map[string]any{}, "BadCommunicationError"))
	// Non-empty payload with bad quality still must satisfy schema (prevents corrupt payloads).
	require.Error(t, validateSampleWithQuality(schema, map[string]any{"value": "wrong"}, "BadSensorFailure"))
	require.Error(t, validateSampleWithQuality(schema, nil, "BadSensorFailure"))

	store, _ := testkit.NewTestDB(t)
	require.NoError(t, repo.ConfigureResourceEventPublisher(store.UnsDB(), func(context.Context, string, string, []byte) error { return nil }))
	ctx := context.Background()
	svc := New()
	target, err := svc.CreateCollection(ctx, "", Document{
		Name:             "Quality points",
		RecordSchema:     &Schema{Type: "object"},
		SampleSchema:     &Schema{Type: "object"},
		SampleSchemaMode: RecordSampleSchemaMode,
	})
	require.NoError(t, err)
	cid := target["collection"].(repo.UnsMeta).ID
	now := time.Now().UnixMilli()
	numSchema := typedSampleSchema(Schema{Type: "number", Unit: "°C"})

	// Good -> Bad ({} with BadSensorFailure) -> Good sequence through CommitProgram.
	_, err = CommitProgram(ctx, ProgramCommit{
		RunID: "q-good-1", StreamID: 20, VersionID: 1, EntryID: "collect", ReceivedAt: now,
		Writes: []ProgramWrite{{
			CollectionID: cid, ProgramWriteOptions: ProgramWriteOptions{Mode: "upsert"},
			Value: IngestValue{
				RecordID: "temp", Time: now, Quality: "Good",
				Record: map[string]any{"name": "Temp", "current": map[string]any{"value": 21.5}, "quality": "Good", "sampleSchema": numSchema},
				Sample: map[string]any{"value": 21.5},
			},
		}},
	})
	require.NoError(t, err)

	_, err = CommitProgram(ctx, ProgramCommit{
		RunID: "q-bad-1", StreamID: 20, VersionID: 1, EntryID: "collect", ReceivedAt: now + 1000,
		Writes: []ProgramWrite{{
			CollectionID: cid, ProgramWriteOptions: ProgramWriteOptions{Mode: "upsert"},
			Value: IngestValue{
				RecordID: "temp", Time: now + 1000, Quality: "BadSensorFailure",
				Record: map[string]any{"name": "Temp", "current": map[string]any{}, "quality": "BadSensorFailure", "sampleSchema": numSchema},
				Sample: map[string]any{},
			},
		}},
	})
	require.NoError(t, err)

	// Empty sample with Good quality must still be rejected.
	_, err = CommitProgram(ctx, ProgramCommit{
		RunID: "q-good-empty", StreamID: 20, VersionID: 1, EntryID: "collect", ReceivedAt: now + 1500,
		Writes: []ProgramWrite{{
			CollectionID: cid, ProgramWriteOptions: ProgramWriteOptions{Mode: "upsert"},
			Value: IngestValue{
				RecordID: "temp", Time: now + 1500, Quality: "Good",
				Record: map[string]any{"name": "Temp", "current": map[string]any{}, "quality": "Good", "sampleSchema": numSchema},
				Sample: map[string]any{},
			},
		}},
	})
	require.ErrorIs(t, err, ErrData)

	// AppendSamples also accepts empty {} for Bad/Uncertain quality and rejects for Good.
	_, err = svc.AppendSamples(ctx, cid, []SampleInput{{RecordID: "temp", Time: now + 2000, Quality: "UncertainLastUsableValue", Data: map[string]any{}}})
	require.NoError(t, err)
	_, err = svc.AppendSamples(ctx, cid, []SampleInput{{RecordID: "temp", Time: now + 2100, Quality: "Good", Data: map[string]any{}}})
	require.ErrorIs(t, err, ErrData)

	// Verify stored samples preserve quality and empty {} payload without leaking prior 21.5.
	page, err := svc.Samples(ctx, cid, "temp", now, now+3000, 1, 10)
	require.NoError(t, err)
	list := page["list"].([]map[string]any)
	require.Len(t, list, 3)
	require.Equal(t, "UncertainLastUsableValue", list[0]["quality"])
	require.JSONEq(t, `{}`, string(list[0]["data"].(json.RawMessage)))
	require.Equal(t, "BadSensorFailure", list[1]["quality"])
	require.JSONEq(t, `{}`, string(list[1]["data"].(json.RawMessage)))
	require.Equal(t, "Good", list[2]["quality"])
	require.JSONEq(t, `{"value":21.5}`, string(list[2]["data"].(json.RawMessage)))

	// Verify CommitMapped extracts quality before validating empty sample.
	m := Mapping{CollectionID: cid, RecordID: "mapped-bad-q", RecordPath: "record", SampleEnabled: true, SamplePath: "sample", QualityPath: "quality"}
	require.NoError(t, CommitMapped(ctx, "mapped-bad-q-1", m, map[string]any{
		"record":  map[string]any{"sampleSchema": numSchema},
		"sample":  map[string]any{},
		"quality": "BadCommunicationError",
	}, now+2500))
}
