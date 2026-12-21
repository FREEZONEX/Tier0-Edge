package unsv2

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"testing"
	"time"

	"backend/internal/contextx"
	"backend/internal/domain/unsmeta"
	"backend/internal/repo"
	"backend/internal/testkit"
	"github.com/jackc/pgx/v5/pgconn"
	testrequire "github.com/stretchr/testify/require"
	"gorm.io/gorm"
)

// A malformed legacy/raw value must not change which condition fails first.
// Use real PostgreSQL because SQL CASE evaluation and numeric casts matter.
func TestTransactionConditionsPreserveSQLShortCircuit(t *testing.T) {
	nativeEdgeTestProduct(t)
	store, _ := testkit.NewTestDB(t)
	ctx := contextx.WithSubject(context.Background(), contextx.Subject{UserID: 1, ResourceKeys: map[string]struct{}{"uns.read": {}}})
	metadata := unsmeta.New()
	created, err := metadata.CreateCollection(ctx, "", unsmeta.Document{Name: "condition-short-circuit", RecordSchema: &unsmeta.Schema{
		Type: "object", Properties: map[string]unsmeta.Schema{"label": {Type: "string"}, "amount": {Type: "number"}},
	}})
	testrequire.NoError(t, err)
	collectionID := created["collection"].(repo.UnsMeta).ID
	_, err = metadata.SaveRecord(ctx, collectionID, "row", 0, map[string]any{"label": "actual", "amount": 1})
	testrequire.NoError(t, err)
	// Deliberately model damaged pre-existing storage without weakening the API.
	testrequire.NoError(t, store.UnsDB().Model(&repo.UnsRecord{}).Where("collection_id=? AND id=?", collectionID, "row").Update("data", json.RawMessage(`{"label":"actual","amount":"not-a-number"}`)).Error)
	service := New(metadata, nil)
	check := func(label string) error {
		return store.UnsDB().Transaction(func(tx *gorm.DB) error {
			if err := tx.Exec("SELECT pg_advisory_xact_lock_shared(814206108)").Error; err != nil {
				return err
			}
			if err := repo.LockUnsRecords(tx, repo.UnsRecordLock{CollectionID: collectionID, RecordID: "row"}); err != nil {
				return err
			}
			var change Change
			raw, err := json.Marshal(map[string]any{"opId": "check", "action": "record.check", "collectionId": collectionID, "id": "row", "conditions": []map[string]any{
				{"field": "data.label", "op": "eq", "value": label},
				{"field": "data.amount", "op": "gt", "value": 0},
			}})
			if err != nil {
				return err
			}
			if err = json.Unmarshal(raw, &change); err != nil {
				return err
			}
			_, err = service.recordTransaction(repo.WithUnsTransaction(ctx, tx), tx, change)
			return err
		})
	}
	var fault *Fault
	testrequire.ErrorAs(t, check("different"), &fault)
	testrequire.Equal(t, "CONDITION_FAILED", fault.Code)
	testrequire.NotNil(t, fault.ConditionIndex)
	testrequire.Equal(t, 0, *fault.ConditionIndex)
	var pgError *pgconn.PgError
	testrequire.True(t, errors.As(check("actual"), &pgError), "the later predicate must still execute when prior conditions pass")
	testrequire.Equal(t, "22P02", pgError.Code)
}

// Published bindings must keep scalar-only targets and the existing dependency
// graph, including when several values target one serialized JSON field.
func TestCloudResultBindingValidation(t *testing.T) {
	change := Change{Action: "record.create", Data: json.RawMessage(`{"audit":"{\"one\":0,\"two\":0,\"object\":{}}"}`), Bindings: []ResultBinding{
		{Path: "data.audit", JSONPath: "/one", Ref: "read", ResultPath: "transactionTime", Format: "iso8601"},
		{Path: "data.audit", JSONPath: "/two", Ref: "read", ResultPath: "revision"},
	}}
	testrequire.NoError(t, validateBindings(change))
	for _, binding := range []ResultBinding{
		{Path: "data.audit", JSONPath: "/missing", Ref: "read", ResultPath: "revision"},
		{Path: "data.audit", JSONPath: "/object", Ref: "read", ResultPath: "revision"},
		{Path: "data.audit", JSONPath: "/one", Ref: "read", ResultPath: "revision", Format: "iso8601"},
		{Path: "data.audit", JSONPath: "/one", Ref: "read", ResultPath: "transactionTime", Format: "local"},
	} {
		invalid := change
		invalid.Bindings = []ResultBinding{binding}
		testrequire.Error(t, validateBindings(invalid))
	}
	duplicate := change
	duplicate.Bindings = append(append([]ResultBinding(nil), change.Bindings...), change.Bindings[0])
	testrequire.Error(t, validateBindings(duplicate))
	for _, path := range []string{"update/$inc/count", "update/$set/missing", "update/$set/object"} {
		_, err := bindUpdateValue(json.RawMessage(`{"$set":{"count":0,"object":{}}}`), path, 1, true)
		testrequire.Error(t, err)
	}
	_, err := bindUpdateValue(json.RawMessage(`{"$set":{"count":0}}`), "update/$set/count", map[string]any{"$gt": 0}, true)
	testrequire.Error(t, err, "result objects cannot become update operators")
	_, err = bindUpdateValue(json.RawMessage(`{"$setOnInsert":{"count":0}}`), "update/$setOnInsert/count", 7, true)
	testrequire.NoError(t, err)
	limit := Change{Action: "record.create", Bindings: make([]ResultBinding, ResultBindingMaxItems)}
	testrequire.NoError(t, validateTransactionFields(limit))
	limit.Bindings = append(limit.Bindings, ResultBinding{})
	testrequire.Error(t, validateTransactionFields(limit))
}

// Real PostgreSQL verifies a single transaction clock, immutable read snapshots,
// write/replay semantics and denial before any bound write can commit.
func TestCloudResultBindingsTransaction(t *testing.T) {
	nativeEdgeTestProduct(t)
	store, _ := testkit.NewTestDB(t)
	testrequire.NoError(t, repo.ConfigureResourceEventPublisher(store.UnsDB(), func(context.Context, string, string, []byte) error { return nil }))
	ctx := graphContext("uns.read", "uns.write")
	metadata := unsmeta.New()
	_, err := metadata.Save(ctx, "binding-data", "collection", 0, unsmeta.Document{Name: "Result bindings", RecordSchema: &unsmeta.Schema{
		Type: "object", Properties: map[string]unsmeta.Schema{"counter": {Type: "number"}, "stamp": {Type: "integer"}, "audit": {Type: "string"}},
	}})
	testrequire.NoError(t, err)
	_, err = metadata.SaveRecord(ctx, "binding-data", "source", 0, map[string]any{"counter": 7, "stamp": 0, "audit": `{"time":0,"one":0,"two":0}`})
	testrequire.NoError(t, err)
	service := New(metadata, func(_ context.Context, subject contextx.Subject) (contextx.Subject, error) { return subject, nil })
	var batch Batch
	testrequire.NoError(t, Decode([]byte(`{"mode":"sync","idempotencyKey":"binding-replay","items":[
		{"opId":"check","action":"record.check","collectionId":"binding-data","id":"source"},
		{"opId":"read","action":"record.read","collectionId":"binding-data","id":"source"},
		{"opId":"absent","action":"record.check","collectionId":"binding-data","id":"absent","exists":false},
		{"opId":"copy","action":"record.create","collectionId":"binding-data","id":"copy","data":{"counter":0,"stamp":0,"audit":"{\"time\":0,\"one\":0,\"two\":0}"},"bindings":[
			{"path":"data.stamp","ref":"check","resultPath":"transactionTime"},
			{"path":"data.audit","jsonPath":"/time","ref":"read","resultPath":"transactionTime","format":"iso8601"},
			{"path":"data.audit","jsonPath":"/one","ref":"read","resultPath":"data.counter"},
			{"path":"data.audit","jsonPath":"/two","ref":"read","resultPath":"revision"}]},
		{"opId":"update","action":"record.update","collectionId":"binding-data","id":"source","expectedRevision":1,"update":{"$set":{"counter":0,"stamp":0}},"bindings":[
			{"path":"update/$set/counter","ref":"read","resultPath":"data.counter"},
			{"path":"update/$set/stamp","ref":"check","resultPath":"transactionTime"}]}
	]}`), &batch))
	out, err := service.Apply(ctx, batch)
	testrequire.NoError(t, err)
	testrequire.Equal(t, "committed", out.Status)
	results := map[string]Result{}
	for _, result := range out.Results {
		results[result.OpID] = result
	}
	testrequire.NotNil(t, results["check"].TransactionTime)
	stamp := *results["check"].TransactionTime
	testrequire.Equal(t, results["check"].TransactionTime, results["read"].TransactionTime)
	testrequire.Equal(t, results["check"].TransactionTime, results["absent"].TransactionTime)
	testrequire.Nil(t, results["update"].TransactionTime)
	testrequire.LessOrEqual(t, stamp, time.Now().UnixMilli())
	row, err := repo.NewUnsMetaRepo(ctx).Record(ctx, "binding-data", "copy")
	testrequire.NoError(t, err)
	var data struct {
		Stamp int64  `json:"stamp"`
		Audit string `json:"audit"`
	}
	testrequire.NoError(t, json.Unmarshal(row.Data, &data))
	testrequire.Equal(t, stamp, data.Stamp)
	testrequire.JSONEq(t, fmt.Sprintf(`{"time":%q,"one":7,"two":1}`, time.UnixMilli(stamp).UTC().Format("2006-01-02T15:04:05.000Z")), data.Audit)
	source, err := repo.NewUnsMetaRepo(ctx).Record(ctx, "binding-data", "source")
	testrequire.NoError(t, err)
	testrequire.NoError(t, json.Unmarshal(source.Data, &data))
	testrequire.Equal(t, stamp, data.Stamp)
	replay, err := service.Apply(ctx, batch)
	testrequire.NoError(t, err)
	testrequire.True(t, replay.Replayed)
	testrequire.Equal(t, out.Results, replay.Results)
	batch.IdempotencyKey = "binding-denied"
	_, err = service.Apply(graphContext("uns.write"), batch)
	testrequire.Error(t, err, "binding sources still require Collection read permission")
	var count int64
	testrequire.NoError(t, store.UnsDB().Model(&repo.UnsRecord{}).Where("collection_id=?", "binding-data").Count(&count).Error)
	testrequire.EqualValues(t, 2, count)
}
