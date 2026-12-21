package sourcestream

import (
	"encoding/json"
	"testing"

	"github.com/stretchr/testify/require"
)

func TestSensorStreamOwnsPoints(t *testing.T) {
	for _, tc := range []struct {
		proto                  Protocol
		endpoint, address, bad string
	}{
		{IOLink, "https://master:443", "1:0:uint16", "1:31:int16"},
		{KeyenceIV2, "tcp://iv2:8500", "result", "T2"},
	} {
		t.Run(string(tc.proto), func(t *testing.T) {
			d := SourceDefinition{Name: "sensor", Protocol: tc.proto, Endpoint: tc.endpoint, RuntimeLocation: "local", Industrial: json.RawMessage(`{}`)}
			require.NoError(t, d.Validate())
			require.True(t, d.Supports(Publish))
			require.False(t, d.Supports(Subscribe))
			legacy := d
			legacy.Industrial = json.RawMessage(`{"points":[]}`)
			require.Error(t, legacy.Validate())
			ref := string(tc.proto) + ":p"
			bind := func(addr, extra string) (SourceDefinition, error) {
				return programAcquiredSource(d, []string{ref}, map[string]json.RawMessage{"points": json.RawMessage(`[{"id":"p","address":"` + addr + `","count":1` + extra + `}]`)})
			}
			effective, err := bind(tc.address, "")
			require.NoError(t, err)
			require.Nil(t, d.WatchIndustrial)
			resources := programAcquiredNativeResources(d, effective)
			require.Len(t, resources, 1)
			require.Equal(t, ref, resources[0].ID)
			require.Empty(t, programV2NativeActions(d, &resources[0]))
			_, err = bind(tc.bad, "")
			require.Error(t, err)
			for _, extra := range []string{`,"writable":true`, `,"dataType":"INT"`} {
				_, err = bind(tc.address, extra)
				require.Error(t, err)
			}
		})
	}
}
