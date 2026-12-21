package repo

import (
	"context"
	"encoding/json"
	"fmt"
	"strings"
	"testing"

	"backend/internal/contextx"
	"github.com/stretchr/testify/require"
)

func TestExecutionSourcesCacheKeysIncludeFrozenInputs(t *testing.T) {
	version := StreamVersion{ID: 1, StreamID: 2, Document: `{}`, SourceManifest: `[]`, ProgramManifest: strings.Repeat("x", 64<<10)}
	source := Source{ID: 3, ConfigRevision: 4, Protocol: "opcua", DesiredState: "enabled", Document: `{}`, Resources: `[]`}
	key, size, ok := executionSourcesCacheKey(version, []Source{source})
	require.True(t, ok)
	executionSourcesCacheAdd(key, size)
	require.True(t, executionSourcesCacheContains(key))
	for name, change := range map[string]func(*StreamVersion, *Source){
		"version":         func(v *StreamVersion, _ *Source) { v.ProgramManifest += " " },
		"document":        func(v *StreamVersion, _ *Source) { v.Document += " " },
		"source manifest": func(v *StreamVersion, _ *Source) { v.SourceManifest += " " },
		"source id":       func(_ *StreamVersion, s *Source) { s.ID++ },
		"revision":        func(_ *StreamVersion, s *Source) { s.ConfigRevision++ },
		"deleted":         func(_ *StreamVersion, s *Source) { s.DeletedAt++ },
		"protocol":        func(_ *StreamVersion, s *Source) { s.Protocol = "mqtt" },
		"state":           func(_ *StreamVersion, s *Source) { s.DesiredState = "disabled" },
		"configuration":   func(_ *StreamVersion, s *Source) { s.Document += " " },
		"resources":       func(_ *StreamVersion, s *Source) { s.Resources += " " },
	} {
		t.Run(name, func(t *testing.T) {
			v, s := version, source
			change(&v, &s)
			changed, _, eligible := executionSourcesCacheKey(v, []Source{s})
			require.True(t, eligible)
			require.NotEqual(t, key, changed)
			require.False(t, executionSourcesCacheContains(changed))
		})
	}
	_, _, ok = executionSourcesCacheKey(version, make([]Source, maxExecutionSourcesFastCacheSources+1))
	require.False(t, ok)
	version.ProgramManifest = strings.Repeat("x", maxExecutionSourcesFastCacheBytes+1)
	_, _, ok = executionSourcesCacheKey(version, []Source{source})
	require.False(t, ok)
}

func TestExecutionSourcesFastCacheRevalidatesChangedSource(t *testing.T) {
	refs := make([]string, 1000)
	catalog := make([]map[string]any, len(refs))
	for i := range refs {
		refs[i] = fmt.Sprintf("opcua:ns=2;s=point%05d", i)
		catalog[i] = map[string]any{"id": refs[i], "models": []string{"publish"}}
	}
	snapshot, err := json.Marshal([]StreamSourceSnapshot{{Alias: "points", SourceID: 11, ConfigRevision: 1, Resources: refs}})
	require.NoError(t, err)
	catalogJSON, err := json.Marshal(catalog)
	require.NoError(t, err)
	source := Source{ID: 11, ConfigRevision: 1, Protocol: "opcua", DesiredState: "enabled", Document: `{"protocol":"opcua"}`, Resources: string(catalogJSON)}
	version := StreamVersion{ID: 21, StreamID: 31, SourceManifest: string(snapshot), Document: `{}`,
		ProgramManifest: `{"sources":[],"topics":[],"entries":[{"id":"run","kind":"request"}]}`}
	ctx := contextx.WithSubject(context.Background(), contextx.Subject{UserID: 1, AuthType: "session"})
	require.NoError(t, freezeProgramExecutionPlan(ctx, &version, []Source{source}))
	key, _, eligible := executionSourcesCacheKey(version, []Source{source})
	require.True(t, eligible)
	require.NoError(t, version.ValidateProgramExecutionSources([]Source{source}))
	require.True(t, executionSourcesCacheContains(key))
	require.NoError(t, version.ValidateProgramExecutionSources([]Source{source}))
	for name, change := range map[string]func(*Source){
		"disabled":            func(s *Source) { s.DesiredState = "disabled" },
		"revision":            func(s *Source) { s.ConfigRevision++ },
		"deleted":             func(s *Source) { s.DeletedAt = 1 },
		"document":            func(s *Source) { s.Document = `{"protocol":"opcua","endpoint":"changed"}` },
		"protocol":            func(s *Source) { s.Protocol = "mqtt" },
		"resource capability": func(s *Source) { s.Resources = strings.Replace(s.Resources, `"publish"`, `"subscribe"`, 1) },
	} {
		t.Run(name, func(t *testing.T) {
			changed := source
			change(&changed)
			require.ErrorIs(t, version.ValidateProgramExecutionSources([]Source{changed}), ErrConflict)
		})
	}
	require.ErrorIs(t, version.ValidateProgramExecutionSources(nil), ErrConflict)
	changedVersion := version
	changedVersion.Document = `{"changed":true}`
	require.ErrorIs(t, changedVersion.ValidateProgramExecutionSources([]Source{source}), ErrInvalidArgument)
}
