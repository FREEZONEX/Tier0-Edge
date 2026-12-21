// 验证空JSON容器不破坏引用查询，真实引用与不可见引用的权限边界仍保留。
package unsv2_test

import (
	"context"
	"encoding/json"
	"runtime"
	"testing"

	"backend/internal/contextx"
	"backend/internal/domain/unsv2"
	"backend/internal/repo"
	"backend/internal/testkit"
	testrequire "github.com/stretchr/testify/require"
)

func TestReferencesNullableContainers(t *testing.T) {
	// macOS supports native Edge. App catalog assertions run on Enterprise Docker targets.
	enterprise := runtime.GOOS != "darwin"
	if enterprise {
	} else {
		nativeEdgeTestProduct(t)
	}
	for _, kind := range []string{"source", "topic", "app"} {
		t.Run(kind, func(t *testing.T) {
			store, _ := testkit.NewTestDB(t)
			insert := func(kind, id string, data map[string]any) {
				t.Helper()
				raw, err := json.Marshal(data)
				testrequire.NoError(t, err)
				testrequire.NoError(t, store.UnsDB().Create(&repo.UnsMeta{Kind: kind, ID: id, Revision: 1, Data: raw}).Error)
			}
			insert("collection", "referenced", map[string]any{"schemaVersion": 1, "name": "Target", "recordSchema": map[string]any{"type": "object"}})
			insert("collection", "other", map[string]any{"schemaVersion": 1, "name": "Other", "recordSchema": map[string]any{"type": "object"}})
			insert("topic", "topic-ref", map[string]any{"name": "Topic reference", "collectionId": "referenced"})
			insert("source", "source-ref", map[string]any{"name": "Source reference", "credentials": map[string]any{"token": "TEST_ONLY_SECRET"}, "config": map[string]any{"streams": map[string]any{
				"binding": map[string]any{"target": map[string]any{"collectionId": "referenced"}},
			}}})
			insert("app", "app-ref", map[string]any{"name": "App reference", "collections": []any{map[string]any{"collectionId": "referenced"}}})
			insert("app", "owner-only", map[string]any{"name": "Owner without grants"})
			testrequire.NoError(t, store.UnsDB().Exec("UPDATE uns_meta SET native_owner_app=? WHERE kind='collection' AND id=?", "owner-only", "referenced").Error)
			nullable := map[string]map[string]any{
				"source": {"name": "Unused source", "config": map[string]any{"streams": nil}},
				"topic":  {"name": "Unused topic", "collectionId": "other", "fields": nil},
				"app":    {"name": "Unused App", "collections": nil},
			}
			insert(kind, "nullable", nullable[kind])
			actor := func(keys ...string) context.Context {
				resources := map[string]struct{}{}
				for _, key := range keys {
					resources[key] = struct{}{}
				}
				return contextx.WithSubject(context.Background(), contextx.Subject{UserID: 1, ResourceKeys: resources})
			}
			query := unsv2.Query{QueryID: "apps", Targets: []unsv2.Target{{Kind: "collection", ID: "referenced"}}, Pagination: unsv2.Pagination{Page: 1, Size: 50}}
			references := func(keys ...string) map[string]any {
				t.Helper()
				resp, err := new(unsv2.Service).Query(actor(keys...), "references", unsv2.Queries{Queries: []unsv2.Query{query}})
				testrequire.NoError(t, err)
				return resp.(map[string]any)["results"].([]map[string]any)[0]["targets"].([]map[string]any)[0]
			}
			target := references("uns.read", "uns.source", "uns.app.read")
			if enterprise {
				testrequire.Equal(t, map[string]any{"id": "owner-only", "name": "Owner without grants", "archived": false}, target["ownerApp"])
				testrequire.EqualValues(t, 3, target["references"].(map[string]any)["total"])
				testrequire.Equal(t, false, target["hasHiddenReferences"])
			} else {
				testrequire.NotContains(t, target, "ownerApp")
				testrequire.EqualValues(t, 2, target["references"].(map[string]any)["total"])
				testrequire.Equal(t, true, target["hasHiddenReferences"])
			}
			encoded, err := json.Marshal(target)
			testrequire.NoError(t, err)
			testrequire.NotContains(t, string(encoded), "TEST_ONLY_SECRET")
			target = references("uns.read")
			testrequire.NotContains(t, target, "ownerApp")
			testrequire.EqualValues(t, 1, target["references"].(map[string]any)["total"])
			testrequire.Equal(t, true, target["hasHiddenReferences"], "hidden references must not become deletable")
			encoded, err = json.Marshal(target)
			testrequire.NoError(t, err)
			testrequire.NotContains(t, string(encoded), "source-ref")
			testrequire.NotContains(t, string(encoded), "app-ref")
			if !enterprise {
				return
			}
			// 归档的 App 仅管理员可见，所有权始终不产生授权或引用。
			testrequire.NoError(t, store.UnsDB().Exec("UPDATE uns_meta SET deleted_at=1 WHERE kind='app' AND id='owner-only'").Error)
			testrequire.NotContains(t, references("uns.read", "uns.app.read"), "ownerApp")
			target = references("uns.read", "uns.app.read", "uns.app.manage")
			testrequire.Equal(t, true, target["ownerApp"].(map[string]any)["archived"])
			query.Page = 2
			testrequire.NotContains(t, references("uns.read", "uns.app.read", "uns.app.manage"), "ownerApp")
		})
	}
}
