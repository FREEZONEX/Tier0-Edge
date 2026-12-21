package repo

import (
	"encoding/json"
	"strings"
	"sync"
	"testing"

	"backend/internal/operationcontract"
	"backend/internal/streamexec"
	"github.com/stretchr/testify/require"
)

func TestExecutionPlanCacheKeyTracksWholeVersion(t *testing.T) {
	version := StreamVersion{ID: 100, StreamID: 200, SourceRevision: 1, ActivatedAt: 2, CreatedAt: 3, Document: strings.Repeat("d", 100000), SourceManifest: "sources", ProgramManifest: "manifest"}
	original := executionPlanCacheKey(version)
	var workers sync.WaitGroup
	keys := make(chan [32]byte, 16)
	for range 16 {
		workers.Go(func() { keys <- executionPlanCacheKey(version) })
	}
	workers.Wait()
	close(keys)
	for key := range keys {
		require.Equal(t, original, key)
	}
	for _, mutate := range []func(*StreamVersion){
		func(v *StreamVersion) { v.ID++ }, func(v *StreamVersion) { v.StreamID++ },
		func(v *StreamVersion) { v.SourceRevision++ }, func(v *StreamVersion) { v.ActivatedAt++ },
		func(v *StreamVersion) { v.CreatedAt++ }, func(v *StreamVersion) { v.Document += "x" },
		func(v *StreamVersion) { v.SourceManifest += "x" }, func(v *StreamVersion) { v.ProgramManifest += "x" },
	} {
		changed := version
		mutate(&changed)
		require.NotEqual(t, original, executionPlanCacheKey(changed))
		require.Equal(t, original, executionPlanCacheKey(version))
	}
}

func TestLargeProgramParentValidationTracksContent(t *testing.T) {
	raw := json.RawMessage(`{"name":"` + strings.Repeat("p", 70000) + `","revision":1}`)
	var workers sync.WaitGroup
	for range 12 {
		workers.Go(func() {
			if err := validateProgramParentDocument(raw); err != nil {
				t.Errorf("valid parent rejected: %v", err)
			}
		})
	}
	workers.Wait()
	invalid := json.RawMessage(strings.Replace(string(raw), `"revision":1`, `"revision":"invalid"`, 1))
	require.NotEqual(t, raw, invalid)
	require.Error(t, validateProgramParentDocument(invalid))
	require.NoError(t, validateProgramParentDocument(raw))
	require.Error(t, validateProgramParentDocument(json.RawMessage(`{`)))
}

func TestLargeSourceSnapshotsCacheTracksContentAndClones(t *testing.T) {
	large := strings.Repeat("point", 14000)
	original := []StreamSourceSnapshot{{Alias: "1", SourceID: 1, ConfigRevision: 1, ReadResources: []string{large}, Resources: []string{large}, DeclaredResources: []string{large}}}
	encoded, err := json.Marshal(original)
	require.NoError(t, err)
	version := StreamVersion{ID: 2001, StreamID: 3001, SourceManifest: string(encoded)}
	var workers sync.WaitGroup
	for range 12 {
		workers.Go(func() {
			snapshots, err := version.Sources()
			if err != nil || len(snapshots) != 1 || snapshots[0].Resources[0] != large {
				t.Errorf("unexpected source snapshots: %v", err)
				return
			}
			snapshots[0].ReadResources[0] = "changed"
			snapshots[0].Resources[0] = "changed"
			snapshots[0].DeclaredResources[0] = "changed"
		})
	}
	workers.Wait()
	snapshots, err := version.Sources()
	require.NoError(t, err)
	require.Equal(t, original, snapshots)
	changed := version
	changed.SourceManifest = strings.Replace(version.SourceManifest, `"configRevision":1`, `"configRevision":0`, 1)
	require.NotEqual(t, version.SourceManifest, changed.SourceManifest)
	_, err = changed.Sources()
	require.ErrorIs(t, err, ErrInvalidArgument)
	snapshots, err = version.Sources()
	require.NoError(t, err)
	require.Equal(t, original, snapshots)
}

func TestCloneProgramExecutionPlanIsIndependent(t *testing.T) {
	plan := ProgramExecutionPlan{Authority: ProgramAuthorityRef{Scopes: []string{"uns.read"}}, Sources: []ProgramSourceContract{{SourceAlias: "sensor", Resources: []ProgramResourceContract{{Ref: "opcua:point", Digest: "digest"}}}}}
	copied := cloneProgramExecutionPlan(plan)
	require.Equal(t, plan, copied)
	copied.Authority.Scopes[0] = "changed"
	copied.Sources[0].SourceAlias = "changed"
	copied.Sources[0].Resources[0].Ref = "changed"
	require.Equal(t, "uns.read", plan.Authority.Scopes[0])
	require.Equal(t, "sensor", plan.Sources[0].SourceAlias)
	require.Equal(t, "opcua:point", plan.Sources[0].Resources[0].Ref)
}

func TestCloneProgramBindingsIsIndependent(t *testing.T) {
	bindings := []ProgramUNSBinding{{Reference: streamexec.ProgramTopic{CollectionID: "original"}, CloudTarget: &ProgramCloudTarget{CollectionID: "original", NodeID: "node"}}}
	copied := cloneProgramBindings(bindings)
	require.Equal(t, bindings, copied)
	copied[0].Reference.CollectionID = "changed"
	copied[0].CloudTarget.NodeID = "changed"
	require.Equal(t, "original", bindings[0].Reference.CollectionID)
	require.Equal(t, "node", bindings[0].CloudTarget.NodeID)
}

func TestCloneProgramManifestIsIndependent(t *testing.T) {
	manifest := streamexec.ProgramManifest{
		Sources: []streamexec.ProgramSource{{ID: "1", Resources: []string{"opcua:a"}}},
		Topics:  []streamexec.ProgramTopic{{CollectionID: "original", Access: "write"}},
		Entries: []streamexec.ProgramEntry{{ID: "entry", ResourceRefs: []string{"opcua:a"}, TopicIDs: []string{"topic"},
			Request: &operationcontract.Resource{InputSchema: json.RawMessage(`{"type":"object"}`), OutputSchema: json.RawMessage(`{"type":"string"}`)},
			Control: &operationcontract.Resource{InputSchema: json.RawMessage(`{"type":"boolean"}`), OutputSchema: json.RawMessage(`{"type":"number"}`)}}},
	}
	copy := cloneProgramManifest(manifest)
	require.Equal(t, manifest, copy)
	copy.Sources[0].Resources[0] = "opcua:changed"
	copy.Topics[0].CollectionID = "changed"
	copy.Entries[0].ResourceRefs[0] = "changed"
	copy.Entries[0].TopicIDs[0] = "changed"
	copy.Entries[0].Request.InputSchema[2] = 'X'
	copy.Entries[0].Request.OutputSchema[2] = 'X'
	copy.Entries[0].Control.InputSchema[2] = 'X'
	copy.Entries[0].Control.OutputSchema[2] = 'X'
	require.Equal(t, "opcua:a", manifest.Sources[0].Resources[0])
	require.Equal(t, "original", manifest.Topics[0].CollectionID)
	require.Equal(t, "opcua:a", manifest.Entries[0].ResourceRefs[0])
	require.Equal(t, "topic", manifest.Entries[0].TopicIDs[0])
	require.JSONEq(t, `{"type":"object"}`, string(manifest.Entries[0].Request.InputSchema))
	require.JSONEq(t, `{"type":"string"}`, string(manifest.Entries[0].Request.OutputSchema))
	require.JSONEq(t, `{"type":"boolean"}`, string(manifest.Entries[0].Control.InputSchema))
	require.JSONEq(t, `{"type":"number"}`, string(manifest.Entries[0].Control.OutputSchema))
}
