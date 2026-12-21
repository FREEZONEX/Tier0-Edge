package nativeui

import (
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
)

func TestManagerLanguageChangesPresentationOnly(t *testing.T) {
	root := t.TempDir()
	for _, dir := range []string{"state", "logs"} {
		if err := os.Mkdir(filepath.Join(root, dir), 0700); err != nil {
			t.Fatal(err)
		}
	}
	files := map[string]string{
		"state/environment.json": `{"NATIVE_HTTP_PORT":"19081","JWT_SECRET":"private-value"}`,
		"state/ports.json":       `{"offset":1000}`,
		"logs/backend.log":       "original 中文 diagnostic\nsecret=private-value\npostgres://user:password@localhost/db",
	}
	for name, content := range files {
		if err := os.WriteFile(filepath.Join(root, name), []byte(content), 0600); err != nil {
			t.Fatal(err)
		}
	}
	p := Progress{Phase: "ready", Message: "原始运行信息", Services: []ServiceProgress{
		{ID: "backend", Label: "Backend / Web", State: "ready", Message: "原始服务信息"},
		{ID: "apps", Label: "Node.js App 运行环境", State: "ready"},
	}}
	before := p
	before.Services = append([]ServiceProgress(nil), p.Services...)
	en := Manager(root, root, "Tier0 Edge", "apps", p)
	zh := Manager(root, root, "Tier0 Edge", "apps", p, "zh-CN")
	if en.Language != "en" || en.StateText != "Ready" || en.Selected.Label != "App Runtime" {
		t.Fatalf("new manager must default to English: %+v", en.Selected)
	}
	if zh.Language != "zh-CN" || zh.StateText != "已就绪" || zh.Selected.Label != "App 运行环境" {
		t.Fatalf("Chinese manager did not change presentation: %+v", zh.Selected)
	}
	if en.Summary() != "2 / 2 services running" || zh.Summary() != "2 / 2 服务运行中" {
		t.Fatalf("unexpected summary: %q / %q", en.Summary(), zh.Summary())
	}
	if !reflect.DeepEqual(p, before) || en.Message != p.Message || zh.Message != p.Message {
		t.Fatal("presentation changed source progress")
	}
	if en.Notice != "" || zh.Notice != "" {
		t.Fatal("routine status should not repeat beside an already-ready indicator")
	}
	if en.Log != zh.Log || !strings.Contains(en.Log, "original 中文 diagnostic") || strings.Contains(en.Log, "private-value") || strings.Contains(en.Log, "user:password") {
		t.Fatal("language switch changed raw diagnostics or leaked log credentials")
	}
	if en.URL != "http://127.0.0.1:19081" || Manager(root, root, "Tier0 Edge", "postgres", Progress{Services: []ServiceProgress{{ID: "postgres"}}}).Endpoint != "127.0.0.1:16432" {
		t.Fatal("manager address does not follow installation settings")
	}
}

func TestManagerUnknownLanguageAndDiagnostics(t *testing.T) {
	root := t.TempDir()
	p := NewProgress()
	p.Message = "准备数据库"
	m := Manager(root, root, "Tier0 Edge", "backend", p, "fr-FR")
	if m.Language != "en" || m.Notice != "Starting services…" || m.Log != "No logs yet." {
		t.Fatal("unsupported preferences must produce English UI without rewriting diagnostics")
	}
	// Each view gets its own dictionary; changing a snapshot must not change the
	// next window's default labels or another language.
	text := Strings("en")
	text["start_all"] = "modified by caller"
	if Text("en", "start_all") != "Start all" || Text("zh-CN", "start_all") != "启动全部" {
		t.Fatal("snapshot text mutated the shared catalog")
	}
	p.Error = "port 18080 is occupied"
	m = Manager(root, root, "Tier0 Edge", "backend", p, "zh-CN")
	if m.Error != p.Error || m.Notice != "错误："+p.Error {
		t.Fatal("localized notice must retain the original error for diagnosis")
	}
}
