package cluster

import (
	"os"
	"path/filepath"
	"testing"

	"backend/internal/config"
	"backend/internal/domain/unsv2"
	"github.com/stretchr/testify/require"
)

func TestEngineerRuntimeHonorsEdgeAccess(t *testing.T) {
	dir := t.TempDir()
	s := &Service{cfg: config.ClusterConf{IdentityDir: dir}}
	setPolicy := func(policy string) {
		t.Helper()
		require.NoError(t, os.WriteFile(filepath.Join(dir, "remote-access.json"), []byte(policy), 0600))
	}
	packet := unsv2.FleetRuntimePacket{EngineerScope: &unsv2.FleetEngineerScope{Action: "execute"}, Operation: "streamProgramInvoke"}
	setPolicy(`{"revision":1,"allowMetadataWrite":false,"allowControl":true}`)
	require.ErrorIs(t, s.CheckFleetRuntimeAccess(packet), ErrFleetMetadataNotAllowed)
	packet.Operation = "streamProgramDeploy"
	require.ErrorIs(t, s.CheckFleetRuntimeAccess(packet), ErrFleetMetadataNotAllowed)
	packet.Operation = "streamDocumentGet"
	require.NoError(t, s.CheckFleetRuntimeAccess(packet))
	packet.Operation = "streamProgramInvoke"
	setPolicy(`{"revision":2,"allowMetadataWrite":true,"allowControl":false}`)
	require.ErrorIs(t, s.CheckFleetRuntimeAccess(packet), ErrFleetControlNotAllowed)
	http := unsv2.FleetRuntimePacket{Operation: unsv2.FleetSourceHTTPRequest}
	require.ErrorIs(t, s.CheckFleetRuntimeAccess(http), ErrFleetControlNotAllowed)
	setPolicy(`{"revision":3,"allowMetadataWrite":true,"allowControl":true}`)
	require.NoError(t, s.CheckFleetRuntimeAccess(packet))
	require.NoError(t, s.CheckFleetRuntimeAccess(http))
}
