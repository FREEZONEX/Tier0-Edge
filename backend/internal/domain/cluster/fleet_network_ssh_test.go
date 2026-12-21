package cluster

import (
	"testing"

	"backend/internal/fleetprotocol"
	"github.com/stretchr/testify/require"
)

func TestSkipSSHReconcile(t *testing.T) {
	require.True(t, skipSSHReconcile(FleetNetworkRequest{Inspect: true, SSH: &fleetprotocol.SSHAdvertisement{}}))
	require.True(t, skipSSHReconcile(FleetNetworkRequest{}))
	require.False(t, skipSSHReconcile(FleetNetworkRequest{SSH: &fleetprotocol.SSHAdvertisement{}}), "registered nodes must reconcile even with TLS ingress")
}
