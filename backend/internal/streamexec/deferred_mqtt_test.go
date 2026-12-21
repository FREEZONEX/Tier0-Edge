package streamexec

import (
	"encoding/json"
	"testing"

	"github.com/stretchr/testify/require"
)

func TestValidateDeferredMQTTPublishes(t *testing.T) {
	input := ProgramSource{ID: "11", Resources: []string{"opcua:temperature"}}
	output := ProgramSource{ID: "12", Resources: []string{"mqtt:factory/data"}}
	manifest := ProgramManifest{Sources: []ProgramSource{input, output}}
	request := ProgramRequest{
		SourceAliases:       map[string]ProgramSource{"input": input, "mqttout": output},
		DeferredMQTTSources: map[string]ProgramSource{"mqttout": output},
		ExpectedManifest:    &manifest,
	}
	call := ProgramCall{ID: 1, Kind: "source.publish", SourceID: "12", ResourceRef: "mqtt:factory/data", Input: json.RawMessage(`{"value":1}`)}
	result := ProgramResult{DeferredPublishes: []ProgramCall{call}}
	require.NoError(t, ValidateDeferredMQTTPublishes(request, result))
	require.NoError(t, ValidateDeferredMQTTPublishes(request, ProgramResult{}))
	require.NoError(t, ValidateDeferredMQTTPublishes(request, ProgramResult{DeferredDropped: 1}))

	for name, change := range map[string]func(*ProgramCall){
		"wrong source": func(c *ProgramCall) { c.SourceID = "11" },
		"wrong kind":   func(c *ProgramCall) { c.Kind = "source.write" },
		"other topic":  func(c *ProgramCall) { c.ResourceRef = "mqtt:factory/other" },
		"wildcard":     func(c *ProgramCall) { c.ResourceRef = "mqtt:factory/#" },
		"bad payload":  func(c *ProgramCall) { c.Input = json.RawMessage(`{`) },
		"options":      func(c *ProgramCall) { c.Options = json.RawMessage(`{}`) },
	} {
		t.Run(name, func(t *testing.T) {
			altered := call
			change(&altered)
			require.ErrorIs(t, ValidateDeferredMQTTPublishes(request, ProgramResult{DeferredPublishes: []ProgramCall{altered}}), ErrOutput)
		})
	}
	require.ErrorIs(t, ValidateDeferredMQTTPublishes(request, ProgramResult{DeferredPublishes: []ProgramCall{call, call}}), ErrOutput)
	require.ErrorIs(t, ValidateDeferredMQTTPublishes(request, ProgramResult{DeferredDropped: 2}), ErrOutput)
	untrusted := request
	untrusted.DeferredMQTTSources = nil
	require.ErrorIs(t, ValidateDeferredMQTTPublishes(untrusted, result), ErrOutput)
	forged := request
	forged.DeferredMQTTSources = map[string]ProgramSource{"mqttout": {ID: "12", Resources: []string{"mqtt:factory/other"}}}
	require.ErrorIs(t, ValidateDeferredMQTTPublishes(forged, ProgramResult{}), ErrOutput)
	collision := request
	collision.SourceAliases = map[string]ProgramSource{"input": output, "mqttout": output}
	require.ErrorIs(t, ValidateDeferredMQTTPublishes(collision, result), ErrOutput)
}
