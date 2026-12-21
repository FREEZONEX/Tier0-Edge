package unstemplate

import (
	"archive/zip"
	"context"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"backend/internal/contextx"
	"backend/internal/domain/asset"
	"backend/internal/domain/unsmeta"
	"backend/internal/domain/unsv2"
	"backend/internal/repo"
	"backend/internal/testkit"

	"github.com/google/uuid"
	"github.com/stretchr/testify/require"
)

func writeTestTemplate(t *testing.T, withTree bool, recordCount int) string {
	t.Helper()
	dir := t.TempDir()
	path := filepath.Join(dir, "template.zip")
	f, err := os.Create(path)
	if err != nil {
		t.Fatal(err)
	}
	zw := zip.NewWriter(f)
	write := func(name string, value any) {
		w, err := zw.Create(name)
		if err != nil {
			t.Fatal(err)
		}
		raw, err := json.Marshal(value)
		if err != nil {
			t.Fatal(err)
		}
		if _, err := w.Write(raw); err != nil {
			t.Fatal(err)
		}
	}
	templateID := uuid.NewString()
	collectionID := uuid.NewString()
	recordSchema := json.RawMessage(`{"type":"object","properties":{"value":{"type":"number"}},"required":["value"],"additionalProperties":false}`)
	meta := Meta{FormatVersion: 1, TemplateID: templateID, Name: "Template", Version: 1, ExportedAt: "2026-11-30T00:00:00Z"}
	write(MetaFile, meta)
	tree := Tree{FormatVersion: 1, Nodes: []TreeNode{}}
	if withTree {
		tree.Nodes = []TreeNode{{
			ID:       uuid.NewString(),
			Kind:     "directory",
			Document: json.RawMessage(`{"schemaVersion":1,"name":"Plant A"}`),
		}}
	}
	write(TreeFile, tree)
	manifest := Manifest{
		FormatVersion: 1,
		ExportedAt:    meta.ExportedAt,
		Source:        ManifestSource{AppID: templateID},
		Collections: []CollectionEntry{{
			CollectionID: collectionID,
			File:         collectionID + ".ndjson",
			Name:         "Readings",
			DirectoryPath: func() []string {
				if withTree {
					return []string{"Plant A"}
				}
				return nil
			}(),
			RecordSchema:  recordSchema,
			Indexes:       json.RawMessage(`[]`),
			RecordCount:   recordCount,
			ExportedCount: recordCount,
		}},
	}
	write(ManifestFile, manifest)
	writer, err := zw.Create(CollectionsDir + collectionID + ".ndjson")
	require.NoError(t, err)
	encoder := json.NewEncoder(writer)
	for i := 1; i <= recordCount; i++ {
		require.NoError(t, encoder.Encode(Record{ID: uuid.NewString(), Data: json.RawMessage(fmt.Sprintf(`{"value":%d}`, i))}))
	}
	if err := zw.Close(); err != nil {
		t.Fatal(err)
	}
	if err := f.Close(); err != nil {
		t.Fatal(err)
	}
	return path
}

func TestParseTemplateAndSelect(t *testing.T) {
	for _, withTree := range []bool{true, false} {
		path := writeTestTemplate(t, withTree, 1)
		parsed, err := parseTemplate(context.Background(), path)
		if err != nil {
			t.Fatalf("parseTemplate(withTree=%v): %v", withTree, err)
		}
		collectionID := parsed.manifest.Collections[0].CollectionID
		tree, collections, err := selectTemplate(parsed, ImportOptions{})
		if err != nil {
			t.Fatal(err)
		}
		if len(collections) != 1 || !collections[collectionID] {
			t.Fatalf("select all collections = %v", collections)
		}
		if withTree && len(tree) != 1 {
			t.Fatalf("select all tree nodes = %v", tree)
		}
		tree, collections, err = selectTemplate(parsed, ImportOptions{CollectionIDs: []string{collectionID}})
		if err != nil {
			t.Fatal(err)
		}
		if len(tree) != 0 || len(collections) != 1 {
			t.Fatalf("collection-only selection tree=%v collections=%v", tree, collections)
		}
		parsed.close()
	}
}

func TestValidateManifestAllowsTemplateOnlyCollection(t *testing.T) {
	path := writeTestTemplate(t, false, 1)
	parsed, err := parseTemplate(context.Background(), path)
	if err != nil {
		t.Fatal(err)
	}
	defer parsed.close()
	entry := parsed.manifest.Collections[0]
	entry.File = ""
	entry.ExportedCount = 0
	entry.RecordCount = 1
	parsed.manifest.Collections[0] = entry
	if err := validateManifest(context.Background(), parsed); err != nil {
		t.Fatalf("template-only collection must validate: %v", err)
	}
}

func TestValidateTemplateRejectsBadRecord(t *testing.T) {
	path := writeTestTemplate(t, true, 1)
	parsed, err := parseTemplate(context.Background(), path)
	if err != nil {
		t.Fatal(err)
	}
	defer parsed.close()
	entry := parsed.manifest.Collections[0]
	entry.ExportedCount = 2
	entry.RecordCount = 2
	parsed.manifest.Collections[0] = entry
	if err := scanRecordFile(context.Background(), parsed, entry); err == nil {
		t.Fatal("expected record count mismatch")
	}
}

func writeCustomRecordTemplate(t *testing.T, exportedCount int, writeNDJSON func(w *zip.Writer, name string)) string {
	t.Helper()
	path := filepath.Join(t.TempDir(), "custom.zip")
	f, err := os.Create(path)
	if err != nil {
		t.Fatal(err)
	}
	zw := zip.NewWriter(f)
	writeJSON := func(name string, value any) {
		w, err := zw.Create(name)
		if err != nil {
			t.Fatal(err)
		}
		raw, err := json.Marshal(value)
		if err != nil {
			t.Fatal(err)
		}
		if _, err := w.Write(raw); err != nil {
			t.Fatal(err)
		}
	}
	templateID := uuid.NewString()
	collectionID := uuid.NewString()
	recordSchema := json.RawMessage(`{"type":"object","properties":{"v":{"type":"string"}},"additionalProperties":false}`)
	meta := Meta{FormatVersion: 1, TemplateID: templateID, Name: "BombTest", Version: 1, ExportedAt: "2026-12-01T00:00:00Z"}
	writeJSON(MetaFile, meta)
	writeJSON(TreeFile, Tree{FormatVersion: 1, Nodes: []TreeNode{}})
	writeJSON(ManifestFile, Manifest{
		FormatVersion: 1,
		ExportedAt:    meta.ExportedAt,
		Source:        ManifestSource{AppID: templateID},
		Collections: []CollectionEntry{{
			CollectionID:  collectionID,
			File:          collectionID + ".ndjson",
			Name:          "Readings",
			RecordSchema:  recordSchema,
			Indexes:       json.RawMessage(`[]`),
			RecordCount:   exportedCount,
			ExportedCount: exportedCount,
		}},
	})
	writeNDJSON(zw, CollectionsDir+collectionID+".ndjson")
	if err := zw.Close(); err != nil {
		t.Fatal(err)
	}
	if err := f.Close(); err != nil {
		t.Fatal(err)
	}
	return path
}

func TestScanRecordFileRejectsZipBombAndOversizedNDJSON(t *testing.T) {
	// Case 1: Declares exportedCount=1 but packs thousands of extra lines.
	extraPath := writeCustomRecordTemplate(t, 1, func(zw *zip.Writer, name string) {
		w, err := zw.Create(name)
		if err != nil {
			t.Fatal(err)
		}
		for i := 0; i < 5000; i++ {
			line := `{"id":"` + uuid.NewString() + `","data":{"v":"x"}}` + "\n"
			if _, err := w.Write([]byte(line)); err != nil {
				t.Fatal(err)
			}
		}
	})
	if _, err := parseTemplate(context.Background(), extraPath); err == nil || !strings.Contains(err.Error(), "record count") {
		t.Fatalf("expected early record count rejection, got: %v", err)
	}

	// Case 2: Declares exportedCount=500 with high-compression lines exceeding maxRecordBytes (16 MiB).
	pad := strings.Repeat("a", 64*1024)
	bombPath := writeCustomRecordTemplate(t, 500, func(zw *zip.Writer, name string) {
		w, err := zw.Create(name)
		if err != nil {
			t.Fatal(err)
		}
		for i := 0; i < 500; i++ {
			line := `{"id":"` + uuid.NewString() + `","data":{"v":"` + pad + `"}}` + "\n"
			if _, err := w.Write([]byte(line)); err != nil {
				t.Fatal(err)
			}
		}
	})
	if _, err := parseTemplate(context.Background(), bombPath); err == nil || !strings.Contains(err.Error(), "exceeds") {
		t.Fatalf("expected decompressed byte limit rejection, got: %v", err)
	}

	// Case 3: Canceled context aborts validation immediately.
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	if _, err := parseTemplate(ctx, writeTestTemplate(t, false, 1)); err == nil {
		t.Fatal("expected canceled context error")
	}
}

func TestPartialExportKeepsAncestorsWithoutSelectingSiblings(t *testing.T) {
	nodes := []node{
		{row: repo.UnsMeta{ID: "dir"}, kind: "directory"},
		{row: repo.UnsMeta{ID: "A"}, kind: "collection", parent: "dir"},
		{row: repo.UnsMeta{ID: "B"}, kind: "collection", parent: "dir"},
	}
	for _, tc := range []struct {
		name string
		opts ExportOptions
		want map[string]bool
	}{
		{"one table", ExportOptions{CollectionIDs: []string{"A"}}, map[string]bool{"dir": true, "A": true}},
		{"whole directory", ExportOptions{NodeIDs: []string{"dir"}}, map[string]bool{"dir": true, "A": true, "B": true}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			selected, err := new(Service).selection(context.Background(), nodes, tc.opts)
			require.NoError(t, err)
			require.Equal(t, tc.want, selected)
		})
	}
}

// 真实写表失败后应回滚整个导入，并允许用相同请求键重试。
func TestImportRollsBackMetadataWithFailedRecordBatch(t *testing.T) {
	for _, replicated := range []bool{false, true} {
		t.Run(fmt.Sprintf("replicated=%v", replicated), func(t *testing.T) { testImportRollbackAndRetry(t, replicated) })
	}
}
func testImportRollbackAndRetry(t *testing.T, replicated bool) {
	t.Setenv("TIER0_RUNTIME_MODE", "native")
	store, _ := testkit.NewTestDB(t)
	ctx := contextx.WithSubject(context.Background(), contextx.Subject{UserID: 1, AuthType: "session", ResourceKeys: map[string]struct{}{"uns": {}, "uns.read": {}, "uns.write": {}, "uns.manage": {}}})
	assets, err := asset.New(ctx, asset.Config{Driver: "local", FileRoot: t.TempDir()})
	require.NoError(t, err)
	uns := unsv2.New(unsmeta.New(), nil)
	t.Cleanup(uns.Close)
	target := uuid.NewString()
	svc := New(uns, assets, func(centerID, collectionID string) (string, error) {
		require.True(t, replicated)
		require.Equal(t, "qa-center", centerID)
		require.True(t, unsmeta.ValidID(collectionID))
		return target, nil
	})
	if replicated {
		require.NoError(t, repo.SaveGlobalStorage(store.UnsDB(), repo.GlobalStoragePolicy{ID: "edge", CenterID: "qa-center", Mode: "both", Revision: 1}))
		require.NoError(t, repo.SaveStorageSyncScope(store.UnsDB(), repo.StorageSyncScope{ID: "edge", Mode: "all", CollectionIDs: []string{}, Revision: 1}))
	}
	f, err := os.Open(writeTestTemplate(t, true, 101))
	require.NoError(t, err)
	defer f.Close()
	stat, err := f.Stat()
	require.NoError(t, err)
	uploaded, err := assets.UploadContent(ctx, asset.UploadContentCommand{FileName: "rows.zip", ContentType: "application/zip", Size: stat.Size(), Reader: f, UserID: 1})
	require.NoError(t, err)
	id := fmt.Sprint(uploaded["id"])
	opts := ImportOptions{IdempotencyKey: "test-import-with-records"}
	db := store.UnsDB()
	require.NoError(t, db.Exec("ALTER TABLE uns_record ADD CONSTRAINT qa_record_failure CHECK ((data->>'value')::int < 101) NOT VALID").Error)
	_, err = svc.Import(ctx, opts, id)
	require.Error(t, err)
	var count int64
	require.NoError(t, db.Model(&repo.UnsMeta{}).Where("data->>'name' IN ?", []string{"Template", "Plant A", "Readings"}).Count(&count).Error)
	require.Zero(t, count)
	require.NoError(t, db.Model(&repo.UnsRecord{}).Count(&count).Error)
	require.Zero(t, count)
	queue := db.Table("uns_collection_storage_outbox")
	require.NoError(t, queue.Count(&count).Error)
	require.Zero(t, count)
	require.NoError(t, db.Exec("ALTER TABLE uns_record DROP CONSTRAINT qa_record_failure").Error)
	result, err := svc.Import(ctx, opts, id)
	require.NoError(t, err)
	require.Equal(t, 101, result.Records)
	require.Equal(t, 1, result.Collections)
	_, err = svc.Import(ctx, opts, id)
	require.NoError(t, err)
	require.NoError(t, db.Model(&repo.UnsRecord{}).Count(&count).Error)
	require.EqualValues(t, 101, count)
	if replicated {
		var queued []repo.OutboxEvent
		require.NoError(t, queue.Order("id").Find(&queued).Error)
		require.Len(t, queued, 102)
		require.Equal(t, repo.CollectionStorageDefinitionAggregate, queued[0].AggregateType)
		var definition repo.CollectionStorageDelivery
		require.NoError(t, json.Unmarshal(queued[0].Payload, &definition))
		require.Equal(t, "definition", definition.Kind)
		require.Equal(t, target, definition.Policy.TargetCollectionID)

		var collection repo.UnsMeta
		require.NoError(t, db.Where("kind='collection' AND data->>'name'='Readings'").Take(&collection).Error)
		var data []repo.UnsRecord
		require.NoError(t, db.Where("collection_id=?", collection.ID).Find(&data).Error)
		values := map[string]json.RawMessage{}
		for _, r := range data {
			values[r.ID] = r.Data
		}
		for _, event := range queued[1:] {
			require.Equal(t, queued[0].AggregateID, event.AggregateID)
			var delivery repo.CollectionStorageDelivery
			require.NoError(t, json.Unmarshal(event.Payload, &delivery))
			require.Equal(t, collection.ID, delivery.Policy.CollectionID)
			require.Equal(t, "qa-center", delivery.Policy.CenterID)
			require.Equal(t, target, delivery.Policy.TargetCollectionID)
			var value struct {
				RecordID string          `json:"recordId"`
				Record   json.RawMessage `json:"record"`
			}
			require.NoError(t, json.Unmarshal(delivery.Value, &value))
			require.JSONEq(t, string(values[value.RecordID]), string(value.Record))
			delete(values, value.RecordID)
		}
		require.Empty(t, values)
		require.NoError(t, db.Model(&repo.StorageCollectionMapping{}).Count(&count).Error)
		require.Zero(t, count)
	}
}
