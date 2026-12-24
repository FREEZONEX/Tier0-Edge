package appinstall

import (
	"encoding/json"
	"fmt"
	"path/filepath"
	"strings"
	"testing"

	"backend/internal/domain/common"
	"github.com/stretchr/testify/require"
)

func TestBundleKioskOptIn(t *testing.T) {
	files := map[string]string{
		"meta.json":         `{"name":"Monitor","customField":true}`,
		"package.json":      `{"scripts":{"start":"node server.mjs"}}`,
		"public/kiosk.json": `{"unrelated":true}`,
	}
	legacy, err := InspectBundle(writeBundleZip(t, files))
	require.NoError(t, err)
	require.Nil(t, legacy.Kiosk)
	raw, err := json.Marshal(legacy)
	require.NoError(t, err)
	require.NotContains(t, string(raw), `"kiosk":`)

	files["kiosk.json"] = `{"schemaVersion":1,"views":[
		{"key":"overview","name":"  产线总览 ","description":" 实时监控 ","entryPath":"/display","readPaths":["/live.stream","/live.next"]},
		{"key":"summary","entryPath":"/summary","readPaths":["/live.next"]}
	]}`
	filename := writeBundleZip(t, files)
	preview, err := InspectBundle(filename)
	require.NoError(t, err)
	require.Equal(t, &BundleKiosk{SchemaVersion: 1, Views: []KioskView{
		{Key: "overview", Name: "产线总览", Description: "实时监控", EntryPath: "/display", ReadPaths: []string{"/live.stream", "/live.next"}},
		{Key: "summary", EntryPath: "/summary", ReadPaths: []string{"/live.next"}},
	}}, preview.Kiosk)
	require.Nil(t, preview.Metadata)
	require.Empty(t, preview.Roles)
	require.Equal(t, legacy.Configuration, preview.Configuration)
	require.Equal(t, legacy.Runtime, preview.Runtime)
	extracted, err := ExtractBundle(t.Context(), filename, filepath.Join(t.TempDir(), "staging"))
	require.NoError(t, err)
	require.Equal(t, preview.Kiosk, extracted.Kiosk)
}

func TestBundleKioskInvalidArchive(t *testing.T) {
	for _, tc := range []struct {
		name, file, content string
	}{
		{"invalid declaration", "kiosk.json", `{"schemaVersion":1,"views":[]}`},
		{"wrong case", "Kiosk.json", `{}`},
		{"directory", "kiosk.json/", ""},
		{"implicit directory", "kiosk.json/placeholder", ""},
		{"case variant directory", "KIOSK.JSON/placeholder", ""},
		{"too large", "kiosk.json", strings.Repeat(" ", int(maxMetadataBytes)+1)},
	} {
		t.Run(tc.name, func(t *testing.T) {
			filename := writeBundleZip(t, map[string]string{
				"app/meta.json":    `{"name":"Monitor"}`,
				"app/package.json": `{"scripts":{"start":"node server.mjs"}}`,
				"app/" + tc.file:   tc.content,
			})
			for _, strictRoles := range []bool{false, true} {
				_, err := inspectBundle(filename, strictRoles)
				require.ErrorContains(t, err, "kiosk.json")
			}
			staging := filepath.Join(t.TempDir(), "staging")
			_, err := ExtractBundle(t.Context(), filename, staging)
			require.ErrorContains(t, err, "kiosk.json")
			require.NoDirExists(t, staging)
		})
	}
}

func TestBundleKioskRejectsAmbiguousOrUnsupportedFields(t *testing.T) {
	const view = `{"key":"line","entryPath":"/","readPaths":["/events"]}`
	const valid = `{"schemaVersion":1,"views":[` + view + `]}`
	for name, raw := range map[string]string{
		"null":            "null",
		"null view":       strings.Replace(valid, view, "null", 1),
		"null read":       strings.Replace(valid, `"/events"`, "null", 1),
		"trailing value":  valid + "{}",
		"wrong version":   strings.Replace(valid, ":1", ":2", 1),
		"decimal version": strings.Replace(valid, ":1", ":1.0", 1),
		"string version":  strings.Replace(valid, ":1", `:"1"`, 1),
		"missing version": strings.Replace(valid, `"schemaVersion":1,`, "", 1),
		"duplicate views": strings.Replace(valid, `"views":`, `"views":[],"views":`, 1),
		"duplicate field": strings.Replace(valid, `"key":`, `"key":"other","key":`, 1),
		"field case":      strings.Replace(valid, "readPaths", "ReadPaths", 1),
		"role":            strings.Replace(valid, `"views"`, `"roles":["admin"],"views"`, 1),
		"write":           strings.Replace(valid, `"key":`, `"method":"POST","key":`, 1),
		"invalid key":     strings.Replace(valid, "line", "not a key", 1),
		"reserved key":    strings.Replace(valid, "line", "tier0.system.stream.demo", 1),
		"long key":        strings.Replace(valid, "line", strings.Repeat("a", 129), 1),
		"duplicate view":  strings.Replace(valid, view, view+","+view, 1),
		"entry as data":   strings.Replace(valid, "/events", "/", 1),
		"duplicate read":  strings.Replace(valid, `"/events"`, `"/events","/events"`, 1),
		"empty reads":     strings.Replace(valid, `"/events"`, "", 1),
		"invalid entry":   strings.Replace(valid, `"/"`, `"//example.com"`, 1),
		"invalid read":    strings.Replace(valid, "/events", "/events?write=1", 1),
		"gateway entry":   strings.Replace(valid, `"/"`, `"/__tier0/native-entry/hello"`, 1),
		"gateway read":    strings.Replace(valid, "/events", "/__tier0/runtime.js", 1),
	} {
		t.Run(name, func(t *testing.T) {
			k, err := parseBundleKiosk([]byte(raw))
			require.ErrorContains(t, err, "kiosk.json")
			require.Nil(t, k)
		})
	}
}

func TestBundleKioskViewText(t *testing.T) {
	name := strings.Repeat("线", common.NameMaxLen)
	desc := strings.Repeat("表", common.DescMaxLen)
	const input = `{"schemaVersion":1,"views":[
		{"key":"line","entryPath":"/","readPaths":["/events"],"name":" %s ","description":" %s "},
		{"key":"Line","entryPath":"/other","readPaths":["/events"]}
	]}`
	k, err := parseBundleKiosk([]byte(fmt.Sprintf(input, name, desc)))
	require.NoError(t, err)
	require.Equal(t, name, k.Views[0].Name)
	require.Equal(t, desc, k.Views[0].Description)
	raw, err := json.Marshal(k.Views[1])
	require.NoError(t, err)
	require.JSONEq(t, `{"key":"Line","entryPath":"/other","readPaths":["/events"]}`, string(raw))

	for label, field := range map[string]string{
		"empty name":         `"name":""`,
		"blank description":  `"description":" \t "`,
		"null name":          `"name":null`,
		"null description":   `"description":null`,
		"numeric name":       `"name":12`,
		"array description":  `"description":[]`,
		"long name":          `"name":"` + name + `线"`,
		"long description":   `"description":"` + desc + `表"`,
		"invalid UTF-8":      `"name":"` + "\xff" + `"`,
		"NUL in description": `"description":"a\u0000b"`,
	} {
		t.Run(label, func(t *testing.T) {
			invalid := `{"schemaVersion":1,"views":[{"key":"line","entryPath":"/","readPaths":["/events"],` + field + `}]}`
			_, err := parseBundleKiosk([]byte(invalid))
			require.ErrorContains(t, err, "kiosk.json")
		})
	}
}

func TestBundleKioskLimits(t *testing.T) {
	for _, p := range []string{"", "relative", "https://example.com", "//host", "/a//b", "/a/", "/.", "/a/../b",
		"/__tier0", "/__tier0/runtime.js", "/__tier0/native-entry/hello",
		"/a%2Fb", "/api/*", "/a?b", "/a#b", `/a\b`, "/a b", "/a\n", "/" + strings.Repeat("a", 512)} {
		require.False(t, validKioskPath(p), "unexpected path %q", p)
	}
	require.True(t, validKioskPath("/"+strings.Repeat("a", 511)))
	require.True(t, validKioskPath("/__tier0-app"))
	require.True(t, validKioskPath("/app/__tier0/runtime.js"))
	k := BundleKiosk{SchemaVersion: 1}
	for i := range 32 {
		v := KioskView{Key: fmt.Sprintf("view%d", i), EntryPath: fmt.Sprintf("/line/%d", i)}
		for j := range 32 {
			v.ReadPaths = append(v.ReadPaths, fmt.Sprintf("/data/%d", j))
		}
		k.Views = append(k.Views, v)
	}
	k.Views[0].Key = strings.Repeat("a", 128)
	parse := func() error {
		raw, err := json.Marshal(k)
		require.NoError(t, err)
		_, err = parseBundleKiosk(raw)
		return err
	}
	require.NoError(t, parse())
	k.Views[0].ReadPaths = append(k.Views[0].ReadPaths, "/extra")
	require.ErrorContains(t, parse(), "readPaths")
	k.Views[0].ReadPaths = k.Views[0].ReadPaths[:32]
	k.Views = append(k.Views, KioskView{Key: "extra", EntryPath: "/", ReadPaths: []string{"/events"}})
	require.ErrorContains(t, parse(), "32 views")
}
