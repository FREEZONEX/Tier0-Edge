package repo

import "testing"

// 测试目标：OpenLineage 导出的 Core API 都绑定到独立的管理资源，避免 Permission 对管理员也返回 403。
func TestSeedOpenLineagePermissions(t *testing.T) {
	var found bool
	for _, resource := range seedResources() {
		if resource.ID == 155 {
			found = resource.ResourceKey == "datacatalog.openlineage.manage" && resource.ParentID == 150
		}
	}
	if !found {
		t.Fatal("OpenLineage resource 155 missing under API Key/OpenData")
	}
	want := map[string]bool{
		"GET,PUT /api/core/datacatalog/openlineage":   true,
		"POST /api/core/datacatalog/openlineage/sync": true,
		" OpenData.openLineageManage":                 true,
	}
	for _, action := range seedActions() {
		key := action.Methods + " " + action.ActionValue
		if want[key] {
			if action.ResourceID != 155 {
				t.Fatalf("action %s resource=%d, want 155", key, action.ResourceID)
			}
			delete(want, key)
		}
	}
	if len(want) != 0 {
		t.Fatalf("missing OpenLineage actions: %#v", want)
	}
}
