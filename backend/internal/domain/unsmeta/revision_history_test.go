package unsmeta

import (
	"context"
	"encoding/json"
	"testing"

	"backend/internal/contextx"
	"backend/internal/repo"
	"backend/internal/testkit"
	"github.com/stretchr/testify/require"
)

func TestMetadataRevisionCaptureDiffAndRollback(t *testing.T) {
	store, _ := testkit.NewTestDB(t)
	require.NoError(t, repo.ConfigureResourceEventPublisher(store.UnsDB(), func(context.Context, string, string, []byte) error { return nil }))

	ctx := contextx.WithSubject(context.Background(), contextx.Subject{
		UserID:   7,
		UserName: "alice",
		AuthType: "session",
	})
	svc := New()

	// v1: create collection
	v1Schema := &Schema{
		Type: "object",
		Properties: map[string]Schema{
			"name": {Type: "string", Title: "名称"},
			"temp": {Type: "number", Unit: "°C"},
		},
		Required: []string{"name"},
	}
	created, err := svc.Save(ctx, "line-metrics", "collection", 0, Document{
		Name:         "Line Metrics",
		Description:  "Initial table",
		RecordSchema: v1Schema,
		SampleSchema: typedSampleSchema(Schema{Type: "number", Unit: "°C"}),
	})
	require.NoError(t, err)
	require.EqualValues(t, 1, created.Revision)

	// v2: widen schema (add optional field "pressure" and update description)
	v2Schema := &Schema{
		Type: "object",
		Properties: map[string]Schema{
			"name":     {Type: "string", Title: "名称"},
			"temp":     {Type: "number", Unit: "°C"},
			"pressure": {Type: "number", Unit: "bar"},
		},
		Required: []string{"name"},
	}
	v2, err := svc.Save(WithChangeReason(ctx, "Add pressure field"), created.ID, "collection", 1, Document{
		Name:         "Line Metrics v2",
		Description:  "Added pressure",
		RecordSchema: v2Schema,
		SampleSchema: typedSampleSchema(Schema{Type: "number", Unit: "°C"}),
	})
	require.NoError(t, err)
	require.EqualValues(t, 2, v2.Revision)

	// Verify revision list has v2 and v1 with operator & summary
	page, err := svc.ListRevisions(ctx, "collection", created.ID, 1, 20)
	require.NoError(t, err)
	require.EqualValues(t, 2, page.CurrentRevision)
	require.EqualValues(t, 2, page.Total)
	require.Len(t, page.Items, 2)
	require.EqualValues(t, 2, page.Items[0].Revision)
	require.Equal(t, "update", page.Items[0].Action)
	require.Equal(t, "alice", page.Items[0].OperatorName)
	require.Equal(t, "Add pressure field", page.Items[0].ChangeReason)
	require.EqualValues(t, 1, page.Items[1].Revision)
	require.Equal(t, "create", page.Items[1].Action)

	// Verify structured diff v1 -> v2
	diffResp, err := svc.DiffRevisions(ctx, "collection", created.ID, 1, 2)
	require.NoError(t, err)
	require.Contains(t, diffResp.Diff.ChangedFields, "name")
	require.Contains(t, diffResp.Diff.ChangedFields, "description")
	require.Contains(t, diffResp.Diff.ChangedFields, "recordSchema")
	require.Len(t, diffResp.Diff.RecordSchemaChanges, 1)
	require.Equal(t, "pressure", diffResp.Diff.RecordSchemaChanges[0].Field)
	require.Equal(t, "added", diffResp.Diff.RecordSchemaChanges[0].Change)
	require.Equal(t, "bar", diffResp.Diff.RecordSchemaChanges[0].AfterUnit)

	// Insert a record that satisfies both v1 and v2 (no pressure field)
	_, err = svc.SaveRecord(ctx, created.ID, "r1", 0, map[string]any{"name": "M1", "temp": 24.5})
	require.NoError(t, err)

	// Rollback to v1 creates forward revision v3 (succeeds because existing record matches v1 schema)
	v3, rbDiff, err := svc.RollbackRevision(ctx, "collection", created.ID, 1, 2, "Revert to v1")
	require.NoError(t, err)
	require.EqualValues(t, 3, v3.Revision)
	require.EqualValues(t, 2, rbDiff.RolledBackFrom)
	require.EqualValues(t, 1, rbDiff.RolledBackTo)
	var v3Doc Document
	require.NoError(t, json.Unmarshal(v3.Data, &v3Doc))
	require.Equal(t, "Line Metrics", v3Doc.Name)
	require.NotContains(t, v3Doc.RecordSchema.Properties, "pressure")

	// Stale expectedRevision is rejected with ErrConflict
	_, _, err = svc.RollbackRevision(ctx, "collection", created.ID, 1, 2, "stale")
	require.ErrorIs(t, err, repo.ErrConflict)

	// Archive (v4) and Restore (v5) are captured in revision history
	v4, err := svc.State(ctx, created.ID, 3, false, "collection")
	require.NoError(t, err)
	require.EqualValues(t, 4, v4.Revision)
	v5, err := svc.State(ctx, created.ID, 4, true, "collection")
	require.NoError(t, err)
	require.EqualValues(t, 5, v5.Revision)

	page, err = svc.ListRevisions(ctx, "collection", created.ID, 1, 20)
	require.NoError(t, err)
	require.EqualValues(t, 5, page.Total)
	require.Equal(t, []string{"restore", "archive", "rollback", "update", "create"}, []string{
		page.Items[0].Action, page.Items[1].Action, page.Items[2].Action, page.Items[3].Action, page.Items[4].Action,
	})
}

func TestMetadataRevisionRollbackRejectsIncompatibleExistingRecord(t *testing.T) {
	store, _ := testkit.NewTestDB(t)
	require.NoError(t, repo.ConfigureResourceEventPublisher(store.UnsDB(), func(context.Context, string, string, []byte) error { return nil }))
	ctx := context.Background()
	svc := New()

	closed := false
	v1Schema := &Schema{
		Type:                 "object",
		Properties:           map[string]Schema{"name": {Type: "string"}},
		Required:             []string{"name"},
		AdditionalProperties: &closed,
	}
	created, err := svc.Save(ctx, "strict-table", "collection", 0, Document{Name: "Strict", RecordSchema: v1Schema})
	require.NoError(t, err)

	v2Schema := &Schema{
		Type: "object",
		Properties: map[string]Schema{
			"name":  {Type: "string"},
			"extra": {Type: "integer"},
		},
		Required:             []string{"name"},
		AdditionalProperties: &closed,
	}
	_, err = svc.Save(ctx, created.ID, "collection", 1, Document{Name: "Strict", RecordSchema: v2Schema})
	require.NoError(t, err)

	// Record uses the v2-only field "extra"; v1 has additionalProperties:false
	_, err = svc.SaveRecord(ctx, created.ID, "r1", 0, map[string]any{"name": "A", "extra": 42})
	require.NoError(t, err)

	// Rollback to v1 MUST fail with ErrSchemaInUse rather than leaving invalid data behind
	_, _, err = svc.RollbackRevision(ctx, "collection", created.ID, 1, 2, "should fail")
	require.ErrorIs(t, err, ErrSchemaInUse)
}
