package repo

import (
	"testing"

	"backend/internal/sourceresource"
	"github.com/stretchr/testify/require"
)

func TestDecodeProgramResourcesIndustrialSourcePoints(t *testing.T) {
	source := Source{
		ID: 9501, Protocol: "modbus-rtu", ConfigRevision: 1, DesiredState: "enabled", Resources: "[]",
		Document: `{"protocol":"modbus-rtu","endpoint":"tcp://127.0.0.1:4001","industrial":{"unitId":1,"points":[
			{"id":"co-0","address":"coil:0","count":2,"writable":true},
			{"id":"hr-0","address":"holding:0","count":2,"writable":false}
		]}}`,
	}
	var resources []sourceresource.NativeResource
	require.NoError(t, source.DecodeProgramResources(&resources))
	require.Len(t, resources, 2)
	require.Equal(t, "modbus-rtu:co-0", resources[0].ID)
	require.Equal(t, []sourceresource.AccessModel{sourceresource.Publish, sourceresource.Subscribe}, resources[0].Models)
	require.EqualValues(t, 2, resources[0].Metadata["count"])
	require.Equal(t, true, resources[0].Metadata["writable"])
	require.Equal(t, "modbus-rtu:hr-0", resources[1].ID)
	require.Equal(t, []sourceresource.AccessModel{sourceresource.Publish}, resources[1].Models)

	contract, err := programSourceContract(source, []string{"modbus-rtu:co-0", "modbus-rtu:hr-0"})
	require.NoError(t, err)
	require.NoError(t, contract.validate(source))
}

func TestDecodeProgramResourcesFieldbusProtocols(t *testing.T) {
	cases := []struct {
		name     string
		protocol string
		doc      string
		wantID   string
		writable bool
	}{
		{
			name:     "s7",
			protocol: "s7",
			doc:      `{"protocol":"s7","s7":{"rack":0,"slot":1,"points":[{"id":"sp","area":"db","dbNumber":1,"start":0,"size":4,"dataType":"float32","writable":true}]}}`,
			wantID:   "s7:sp",
			writable: true,
		},
		{
			name:     "knxnet-ip",
			protocol: "knxnet-ip",
			doc:      `{"protocol":"knxnet-ip","knx":{"points":[{"id":"lamp","groupAddress":"1/2/3","dpt":"1.001","writable":true}]}}`,
			wantID:   "knx:lamp",
			writable: true,
		},
		{
			name:     "bacnet-ip",
			protocol: "bacnet-ip",
			doc:      `{"protocol":"bacnet-ip","bacnet":{"deviceInstance":1001,"points":[{"id":"sensor","objectType":0,"instance":1,"property":85,"writable":false}]}}`,
			wantID:   "bacnet:sensor",
			writable: false,
		},
		{
			name:     "opcda",
			protocol: "opcda",
			doc:      `{"protocol":"opcda","opcda":{"clsid":"D9A0B0C1-5E21-49C7-9C0E-2D7B6A1F0001","itemIds":["Bucket Brigade.Int4"],"writableItemIds":["Bucket Brigade.Int4"]}}`,
			wantID:   "opcda:Bucket Brigade.Int4",
			writable: true,
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			src := Source{Protocol: tc.protocol, Document: tc.doc, Resources: "[]"}
			var resources []sourceresource.NativeResource
			require.NoError(t, src.DecodeProgramResources(&resources))
			require.Len(t, resources, 1)
			require.Equal(t, tc.wantID, resources[0].ID)
			if tc.writable {
				require.Contains(t, resources[0].Models, sourceresource.Subscribe)
			} else {
				require.NotContains(t, resources[0].Models, sourceresource.Subscribe)
			}
		})
	}
}

func TestOPCDADecodeProgramResourcesSynthesizesDeclaredPointsWithoutDiscovery(t *testing.T) {
	// Source.resources is still empty and an older discovered descriptor may
	// be present with extra UI metadata; the published contract stays stable.
	source := Source{
		ID: 77, Protocol: "opcda", ConfigRevision: 1, DesiredState: "enabled", Resources: "[]",
		Document: `{"name":"OPC DA","protocol":"opcda","opcda":{"clsid":"D9A0B0C1-5E21-49C7-9C0E-2D7B6A1F0001","itemIds":["Bucket Brigade.Int4","Bucket Brigade.Boolean"],"writableItemIds":["Bucket Brigade.Int4","Bucket Brigade.Boolean"]}}`,
	}
	var resources []sourceresource.NativeResource
	require.NoError(t, source.DecodeProgramResources(&resources))
	require.Len(t, resources, 2)
	require.Equal(t, "opcda:Bucket Brigade.Int4", resources[0].ID)
	require.Equal(t, []sourceresource.AccessModel{sourceresource.Publish, sourceresource.RequestReply, sourceresource.Subscribe}, resources[0].Models)
	require.Equal(t, "opcda:Bucket Brigade.Boolean", resources[1].ID)

	contract, err := programSourceContract(source, []string{"opcda:Bucket Brigade.Int4"})
	require.NoError(t, err)
	require.NoError(t, contract.validate(source))
	source.Resources = `[{"id":"opcda:Bucket Brigade.Int4","name":"Bucket Brigade.Int4","models":["publish","request-reply","subscribe"],"metadata":{"itemId":"Bucket Brigade.Int4","writable":true,"readOnly":false,"origin":"configured","dataType":"Integer"}}]`
	require.NoError(t, contract.validate(source), "discovery UI metadata must not invalidate a published Stream")
}
