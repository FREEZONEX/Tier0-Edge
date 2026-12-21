package cluster

// Pure scope/state tests: no DB mocks. Real Cloud authorization remains in the
// existing signed HTTPS bootstrap; these tests ensure local metadata cannot
// select another origin or overwrite an existing installation binding.
import (
	"context"
	"encoding/base64"
	"encoding/json"
	"os"
	"path/filepath"
	"testing"

	"backend/internal/config"
	"backend/internal/fleetprotocol"
	"github.com/stretchr/testify/require"
)

func onboardRequest(t *testing.T) OnboardConnectionRequest {
	t.Helper()
	metadata := map[string]string{"centerType": "cloud", "clientID": "workspace&client", "username": "workspace&client&edgeNode", "password": "test-only-credential", "nodeID": "node", "httpBaseURL": "https://cloud.example", "networkBootstrapURL": "https://cloud.example", "mqttURL": "mqtts://mqtt.example:8883"}
	raw, err := json.Marshal(metadata)
	require.NoError(t, err)
	return OnboardConnectionRequest{OnboardScope: OnboardScope{"https://cloud.example", "workspace", "node"}, AccessToken: "credential#" + base64.RawURLEncoding.EncodeToString(raw)}
}

func TestOnboardScopeChecks(t *testing.T) {
	request := onboardRequest(t)
	require.NoError(t, validateOnboardCredential(request, "https://cloud.example"))
	for _, change := range []func(*OnboardConnectionRequest){
		func(r *OnboardConnectionRequest) { r.CloudOrigin = "https://other.example" },
		func(r *OnboardConnectionRequest) { r.WorkspaceID = "other" },
		func(r *OnboardConnectionRequest) { r.NodeID = "other" },
		func(r *OnboardConnectionRequest) { r.WorkspaceID = "workspace&other" },
		func(r *OnboardConnectionRequest) { r.AccessToken = "invalid" },
	} {
		candidate := request
		change(&candidate)
		require.Error(t, validateOnboardCredential(candidate, "https://cloud.example"))
	}
	for _, origin := range []string{"", "http://cloud.example", "https://cloud.example/", "https://cloud.example/path", "https://user@cloud.example", "https://localhost", "https://127.0.0.1"} {
		require.Error(t, ValidateOnboardOrigin(origin))
	}
}

func TestOnboardBindingFence(t *testing.T) {
	directory := t.TempDir()
	s := &Service{cfg: config.ClusterConf{IdentityDir: directory}}
	scope := onboardRequest(t).OnboardScope
	require.NoError(t, s.checkOnboardBinding(scope))
	job := fleetConnectionSwitch{OnboardScope: &scope, CenterURL: scope.CloudOrigin, NodeID: scope.NodeID, State: "network"}
	require.NoError(t, writeFleetState(directory, "connection-switch.json", job))
	require.NoError(t, s.checkOnboardBinding(scope))
	for _, wrong := range []OnboardScope{{scope.CloudOrigin, "other", scope.NodeID}, {scope.CloudOrigin, scope.WorkspaceID, "other"}, {"https://other.example", scope.WorkspaceID, scope.NodeID}} {
		require.ErrorIs(t, s.checkOnboardBinding(wrong), ErrOnboardBinding)
	}
	before, err := os.ReadFile(filepath.Join(directory, "connection-switch.json"))
	require.NoError(t, err)
	_, err = s.requestConnectionSwitchScoped(context.Background(), onboardRequest(t).AccessToken, &OnboardScope{scope.CloudOrigin, scope.WorkspaceID, "other"})
	require.ErrorIs(t, err, ErrOnboardBinding)
	after, err := os.ReadFile(filepath.Join(directory, "connection-switch.json"))
	require.NoError(t, err)
	require.Equal(t, before, after)
	job.State = "cancelled"
	require.NoError(t, writeFleetState(directory, "connection-switch.json", job))
	require.NoError(t, writeFleetState(directory, "connection.json", fleetCenterRegistration{CenterURL: scope.CloudOrigin, NodeID: "already-bound"}))
	require.ErrorIs(t, s.checkOnboardBinding(scope), ErrOnboardBinding)
	require.NoError(t, os.WriteFile(filepath.Join(directory, "connection.json"), []byte("invalid"), 0600))
	require.Error(t, s.checkOnboardBinding(scope))
}

func TestOnboardBoundRequiresVerifiedExactIdentity(t *testing.T) {
	scope := onboardRequest(t).OnboardScope
	identity := OnboardIdentity{InstallationID: "installation", KeyID: "key", PublicKey: "public"}
	job := fleetConnectionSwitch{OnboardScope: &scope, CenterURL: scope.CloudOrigin, NodeID: scope.NodeID, State: "ready"}
	current := func() map[string]any {
		return map[string]any{"installationId": "installation", "keyId": "key", "registrationStatus": "registered", "businessStatus": "available", "connection": map[string]any{"centerUrl": scope.CloudOrigin, "nodeId": scope.NodeID, "keyId": "key"}}
	}
	good := projectOnboardStatus(identity, job, current())
	require.True(t, good.Bound)
	require.Equal(t, "bound", good.Phase)
	require.Equal(t, "key", *good.KeyID)
	for _, field := range []string{"installationId", "keyId", "registrationStatus", "businessStatus", "connection"} {
		state := current()
		delete(state, field)
		require.False(t, projectOnboardStatus(identity, job, state).Bound, field)
	}
	for _, field := range []string{"centerUrl", "nodeId", "keyId"} {
		state := current()
		state["connection"].(map[string]any)[field] = "other"
		require.Equal(t, "ONBOARD_BINDING_CONFLICT", projectOnboardStatus(identity, job, state).Failure.Code)
	}
	for _, phase := range []string{"network", "registration", "verification", "cancelled"} {
		candidate := job
		candidate.State = phase
		require.False(t, projectOnboardStatus(identity, candidate, current()).Bound, phase)
	}
	job.ErrorCode = "CENTER_SWITCH_REGISTRATION_FAILED"
	require.False(t, projectOnboardStatus(identity, job, current()).Bound)
	unbound := projectOnboardStatus(identity, fleetConnectionSwitch{}, map[string]any{})
	require.False(t, unbound.Bound)
	require.Equal(t, "unbound", unbound.Phase)
	require.Nil(t, unbound.WorkspaceID)
	require.Equal(t, "failed", projectOnboardStatus(identity, fleetConnectionSwitch{}, current()).Phase)
}

func TestOnboardIdentityNeverExportsPrivateKey(t *testing.T) {
	directory := t.TempDir()
	require.NoError(t, os.Chmod(directory, 0700))
	s := &Service{cfg: config.ClusterConf{IdentityDir: directory, CollaborationEnabled: true}}
	identity, err := s.OnboardIdentity(context.Background())
	require.NoError(t, err)
	raw, err := json.Marshal(identity)
	require.NoError(t, err)
	require.NotContains(t, string(raw), "privateKey")
	key, err := base64.RawURLEncoding.DecodeString(identity.PublicKey)
	require.NoError(t, err)
	require.Len(t, key, 32)
	again, err := s.OnboardIdentity(context.Background())
	require.NoError(t, err)
	require.Equal(t, identity, again)
}

func TestOnboardStatusReadFailureRetainsPendingJob(t *testing.T) {
	_, service := newTestCluster(t)
	directory := t.TempDir()
	require.NoError(t, os.Chmod(directory, 0700))
	service.cfg = config.ClusterConf{IdentityDir: directory, CollaborationEnabled: true}
	agent := &fakeFleetAgent{status: &fleetprotocol.AgentStatus{}}
	service.localAgent = agent
	scope := onboardRequest(t).OnboardScope
	job := fleetConnectionSwitch{OnboardScope: &scope, CenterURL: scope.CloudOrigin, NodeID: scope.NodeID, State: "registration", Token: "test-only-retained-credential"}
	require.NoError(t, writeFleetState(directory, "connection-switch.json", job))
	before, err := os.ReadFile(filepath.Join(directory, "connection-switch.json"))
	require.NoError(t, err)
	status, err := service.OnboardStatus(context.Background())
	require.NoError(t, err)
	require.Equal(t, "connecting", status.Phase)
	require.False(t, status.Bound)
	// A failed auxiliary state read must not discard or restart the durable job.
	require.NoError(t, os.WriteFile(filepath.Join(directory, "remote-access.json"), []byte("invalid"), 0600))
	_, err = service.OnboardStatus(context.Background())
	require.Error(t, err)
	require.NoError(t, os.Remove(filepath.Join(directory, "remote-access.json")))
	recovered, err := service.OnboardStatus(context.Background())
	require.NoError(t, err)
	require.Equal(t, status, recovered)
	after, err := os.ReadFile(filepath.Join(directory, "connection-switch.json"))
	require.NoError(t, err)
	require.Equal(t, before, after)
	require.Empty(t, agent.lastToken, "status must never configure the Agent")
}
