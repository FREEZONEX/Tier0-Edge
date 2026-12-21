package sourcestream

import (
	"encoding/json"
	"fmt"
	"testing"

	"backend/internal/industrialread"
	"backend/internal/streamexec"

	"github.com/stretchr/testify/require"
)

func TestProgramWatchSourceSupportsSourceOwnedIndustrialProtocols(t *testing.T) {
	for _, protocol := range []Protocol{"dlt645", "ethernet-ip", "mc-slmp", "fins", "iec104", "serial-line", "mt-sics", "modbus-rtu", "heidenhain-lsv2"} {
		t.Run(string(protocol), func(t *testing.T) {
			spec, ok := industrialread.Lookup(string(protocol))
			require.True(t, ok)
			var options struct {
				Points []struct {
					ID string `json:"id"`
				} `json:"points"`
			}
			require.NoError(t, json.Unmarshal(spec.ExampleOptions, &options))
			require.NotEmpty(t, options.Points)
			ref := string(protocol) + ":" + options.Points[0].ID
			source := SourceDefinition{
				Name:            "Source-owned " + string(protocol),
				Protocol:        protocol,
				Endpoint:        fmt.Sprintf("%s://127.0.0.1:%d", spec.Network, spec.DefaultPort),
				RuntimeLocation: "local",
				Role:            ClientRole,
				Industrial:      spec.ExampleOptions,
			}
			require.NoError(t, source.Validate())

			binding := ProgramSourceBinding{Alias: "device", SourceID: "8101", ConfigRevision: 1, Resources: []string{ref}}
			definition := StreamDefinition{
				Name: "Industrial watch", Model: ProgramAccess,
				Script:         ScriptDefinition{Code: "module.exports=api=>{};", TimeoutMs: 1000},
				ProgramSources: []ProgramSourceBinding{binding},
			}
			manifest := streamexec.ProgramManifest{
				Sources: []streamexec.ProgramSource{{ID: "8101", Alias: "device", Resources: []string{ref}}},
				Entries: []streamexec.ProgramEntry{{ID: "read", Kind: "source-event", SourceID: "8101", SourceAlias: "device", ResourceRefs: []string{ref}}},
			}
			plan := ExecutionPlan{
				ExecutionRef: ExecutionRef{SourceID: 8101, SourceRevision: 1},
				Definition:   definition, Manifest: &manifest, Entry: &manifest.Entries[0],
			}
			effective, err := plan.programWatchSource(source)
			require.NoError(t, err)
			require.Equal(t, []string{options.Points[0].ID}, industrialOptionPointIDs(t, effective.Industrial))
			require.Nil(t, effective.WatchIndustrial)

			missing := ExecutionPlan{
				ExecutionRef: ExecutionRef{SourceID: 8101, SourceRevision: 1},
				Definition:   definition, Manifest: &manifest, Entry: &manifest.Entries[0],
			}
			missing.Definition.ProgramSources = []ProgramSourceBinding{binding}
			missing.Definition.ProgramSources[0].Resources = []string{string(protocol) + ":missing"}
			missing.Manifest = &streamexec.ProgramManifest{
				Sources: []streamexec.ProgramSource{{ID: "8101", Alias: "device", Resources: []string{string(protocol) + ":missing"}}},
				Entries: []streamexec.ProgramEntry{{ID: "read", Kind: "source-event", SourceID: "8101", SourceAlias: "device", ResourceRefs: []string{string(protocol) + ":missing"}}},
			}
			missing.Entry = &missing.Manifest.Entries[0]
			_, err = missing.programWatchSource(source)
			require.Error(t, err)
		})
	}
}

func industrialOptionPointIDs(t *testing.T, raw json.RawMessage) []string {
	t.Helper()
	var options struct {
		Points []struct {
			ID string `json:"id"`
		} `json:"points"`
	}
	require.NoError(t, json.Unmarshal(raw, &options))
	ids := make([]string, 0, len(options.Points))
	for _, point := range options.Points {
		ids = append(ids, point.ID)
	}
	return ids
}

func TestIndustrialWatchFiltersUnselectedPoints(t *testing.T) {
	source := SourceDefinition{
		Name: "FINS points", Protocol: FINS, Endpoint: "udp://127.0.0.1:9600",
		RuntimeLocation: "local", Role: ClientRole,
		Industrial: json.RawMessage(`{"sourceNode":10,"destinationNode":20,"points":[{"id":"a","address":"DM:1"},{"id":"b","address":"DM:2"},{"id":"c","address":"DM:3"}]}`),
	}
	req := require.New(t)
	filtered, err := filterIndustrialWatchPoints(source, []string{"fins:a", "fins:c"})
	req.NoError(err)
	req.Equal([]string{"a", "c"}, industrialOptionPointIDs(t, filtered.Industrial))
	req.Contains(string(filtered.Industrial), `"sourceNode":10`)
	req.Equal([]string{"a", "b", "c"}, industrialOptionPointIDs(t, source.Industrial), "filtering must not mutate the Source")
	_, err = filterIndustrialWatchPoints(source, []string{"fins:missing"})
	req.Error(err)
	_, err = filterIndustrialWatchPoints(source, []string{"fins:a", "fins:a"})
	req.Error(err)

	refs := []string{"fins:a", "fins:c"}
	binding := ProgramSourceBinding{Alias: "device", SourceID: "8101", ConfigRevision: 1, Resources: refs}
	definition := StreamDefinition{
		Name: "Industrial watch", Model: ProgramAccess,
		Script:         ScriptDefinition{Code: "module.exports=api=>{};", TimeoutMs: 1000},
		ProgramSources: []ProgramSourceBinding{binding},
	}
	manifest := streamexec.ProgramManifest{
		Sources: []streamexec.ProgramSource{{ID: "8101", Alias: "device", Resources: refs}},
		Entries: []streamexec.ProgramEntry{{ID: "read", Kind: "source-event", SourceID: "8101", SourceAlias: "device", ResourceRefs: refs}},
	}
	plan := ExecutionPlan{
		ExecutionRef: ExecutionRef{SourceID: 8101, SourceRevision: 1},
		Definition:   definition, Manifest: &manifest, Entry: &manifest.Entries[0],
	}
	effective, err := plan.programWatchSource(source)
	req.NoError(err)
	req.Equal([]string{"a", "c"}, industrialOptionPointIDs(t, effective.Industrial))
}
