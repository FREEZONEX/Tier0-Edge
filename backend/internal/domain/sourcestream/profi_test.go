package sourcestream

import (
	"encoding/json"
	"testing"

	"github.com/stretchr/testify/require"
)

func TestPROFIReadOnlyAcquisition(t *testing.T) {
	for _, tc := range []struct {
		protocol               Protocol
		config, point, invalid string
	}{
		{PROFINET, `{"deviceMac":"02:00:00:00:00:01","controllerMac":"02:00:00:00:00:02","frameIdentifier":32768,"inputBytes":40}`, "0:2:int16", "0:40:uint16"},
		{PROFIBUS, `{"masterAddress":2,"slaveAddress":3,"baudRate":187500,"inputBytes":2}`, "0:uint16", "1:uint16"},
	} {
		t.Run(string(tc.protocol), func(t *testing.T) {
			p := string(tc.protocol)
			d := SourceDefinition{Name: "tap", Protocol: tc.protocol, Endpoint: p + "://local/tap0", RuntimeLocation: "local", Industrial: json.RawMessage(tc.config)}
			require.NoError(t, d.Validate())
			require.True(t, d.Supports(Publish))
			require.False(t, d.Supports(Subscribe))
			legacy := d
			legacy.Industrial = json.RawMessage(tc.config[:len(tc.config)-1] + `,"points":[]}`)
			require.Error(t, legacy.Validate())
			ref := p + ":a"
			bind := func(addr, extra string) (SourceDefinition, error) {
				return programAcquiredSource(d, []string{ref}, map[string]json.RawMessage{"points": json.RawMessage(`[{"id":"a","address":"` + addr + `","count":1` + extra + `}]`)})
			}
			effective, err := bind(tc.point, "")
			require.NoError(t, err)
			require.Nil(t, d.WatchIndustrial)
			resources := programAcquiredNativeResources(d, effective)
			require.Len(t, resources, 1)
			require.Equal(t, ref, resources[0].ID)
			require.Empty(t, programV2NativeActions(d, &resources[0]))
			_, err = bind(tc.invalid, "")
			require.Error(t, err)
			_, err = bind(tc.point, `,"writable":true`)
			require.Error(t, err)
		})
	}
}
