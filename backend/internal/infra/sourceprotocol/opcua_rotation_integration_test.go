package sourceprotocol

import (
	"context"
	"crypto/rand"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log"
	"maps"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strconv"
	"testing"
	"time"

	"backend/internal/contextx"
	"backend/internal/domain/audit"
	"backend/internal/domain/sourcehealth"
	"backend/internal/domain/sourcestream"
	"backend/internal/domain/unsmeta"
	"backend/internal/domain/unsv2"
	"backend/internal/repo"
	"backend/internal/testkit"

	"github.com/stretchr/testify/require"
)

func TestRealOPCUACertificateRotation(t *testing.T) {
	testkit.NewTestDB(t)
	t.Setenv("TIER0_RUNTIME_MODE", "native")
	t.Setenv("TIER0_INSTALLATION_ID", "certificate-rotation-fixture")
	ctx, cancel := context.WithTimeout(context.Background(), 75*time.Second)
	t.Cleanup(cancel)
	ctx = contextx.WithSubject(ctx, contextx.Subject{
		UserID: 24, AuthType: "session", ResourceKeys: map[string]struct{}{"uns.source": {}, "uns.read": {}, "uns.source.manage": {}, "uns.source.credentials": {}},
	})
	dir, endpoint, device, logFile := startRotationDevice(t, ctx)
	const ref = "opcua:ns=1;s=RotationTemperature"
	protocol := New()
	driver := NewOPCUA(filepath.Join(dir, "runtime.sock"))
	protocol.Register(sourcestream.OPCUA, driver)
	t.Cleanup(protocol.Close)
	key := make([]byte, 32)
	_, err := rand.Read(key)
	require.NoError(t, err)
	service := sourcestream.New(protocol, nil, base64.StdEncoding.EncodeToString(key))
	t.Cleanup(service.Close)
	api := unsv2.New(unsmeta.New(), nil)
	api.SetSourceRuntime(service)

	readFile := func(file string) string {
		t.Helper()
		raw, err := os.ReadFile(filepath.Join(dir, file))
		require.NoError(t, err)
		return string(raw)
	}
	credential := func(identity string) sourcestream.Credential {
		return sourcestream.Credential{Kind: "custom", Values: map[string]string{
			"clientCertificatePem": readFile(identity + ".pem"), "clientPrivateKeyPem": readFile(identity + ".key"),
		}}
	}
	old, next := credential("old"), credential("next")
	definition := sourcestream.SourceDefinition{
		Name: "Independent OPC UA certificate fixture", Protocol: sourcestream.OPCUA, Endpoint: endpoint, RuntimeLocation: "local",
		OPCUA: &sourcestream.OPCUAOptions{SecurityMode: "SignAndEncrypt", SecurityPolicy: "Basic256Sha256",
			ServerCertificate: readFile("device.pem"), NodeIDs: []string{"ns=1;s=RotationTemperature"}, SamplingIntervalMs: 100},
	}
	created, err := service.CreateSource(ctx, definition, 0)
	require.NoError(t, err)
	sourceID := created["id"].(int64)
	status, err := service.CertificateStatus(ctx, sourceID, created["revision"].(int64))
	require.NoError(t, err)
	require.Equal(t, "unconfigured", status.Entries[1].Status)
	_, err = service.SaveCredential(ctx, sourceID, status.Revision, old, "")
	require.NoError(t, err)
	registry := repo.NewSourceStreamRepo(ctx)
	read := func(revision int64, expected float64) {
		t.Helper()
		output, err := service.EdgeResourceRead(ctx, sourceID, revision, ref, sourcestream.EdgeResourceReadParams{}, 7500)
		require.NoError(t, err)
		raw, err := json.Marshal(output)
		require.NoError(t, err)
		var sample struct {
			Items []struct {
				Value float64 `json:"value"`
			} `json:"items"`
		}
		require.NoError(t, json.Unmarshal(raw, &sample))
		require.Len(t, sample.Items, 1)
		require.Equal(t, expected, sample.Items[0].Value)
	}
	monitor := func(revision int64, expected float64) {
		t.Helper()
		bounded, cancel := context.WithTimeout(ctx, 6*time.Second)
		defer cancel()
		var sample sourcestream.SourceInput
		received := errors.New("fixture sample received")
		err := service.WatchInputs(bounded, sourceID, revision, []string{ref}, 0, func(input sourcestream.SourceInput) error {
			sample = input
			return received
		})
		require.ErrorIs(t, err, received)
		require.Equal(t, ref, sample.ResourceRef)
		require.Positive(t, sample.ReceivedAt)
		require.Equal(t, expected, sample.Data.(map[string]any)["value"])
		require.Equal(t, true, sample.Data.(map[string]any)["good"])
	}
	row, err := registry.Source(ctx, sourceID)
	require.NoError(t, err)
	read(row.ConfigRevision, 17)
	monitor(row.ConfigRevision, 17)
	check, err := service.CheckSource(ctx, sourceID, sourcehealth.Data, 7500)
	require.NoError(t, err)
	require.Equal(t, "healthy", check.Health)
	status, err = service.CertificateStatus(ctx, sourceID, row.Revision)
	require.NoError(t, err)
	require.Equal(t, "SignAndEncrypt", status.SecurityMode)
	require.Equal(t, "Basic256Sha256", status.Policy)
	require.Equal(t, "valid", status.Entries[1].Status)
	require.Equal(t, "verified", status.LastCheck.Outcome)
	oldFingerprint := status.Entries[1].Fingerprint
	t.Logf("S01 secure read=17 policy=%s client-sha256=%s server-sha256=%s", status.Policy, oldFingerprint, status.Entries[0].Fingerprint)

	mismatch := next
	mismatch.Values = maps.Clone(next.Values)
	mismatch.Values["clientPrivateKeyPem"] = old.Values["clientPrivateKeyPem"]
	wrongTrust := next
	wrongTrust.Values = maps.Clone(next.Values)
	wrongTrust.Values["caCertificatePem"] = old.Values["clientCertificatePem"]
	const secretMarker = "pmi-s04-unique-fixture-password"
	rejectedUser := next
	rejectedUser.Kind, rejectedUser.Username, rejectedUser.Secret = "basic", "fixture-denied-user", secretMarker
	for _, rejected := range []struct {
		name string
		cred sourcestream.Credential
		want error
	}{
		{"expired", credential("expired"), sourcestream.ErrCredential}, {"not-yet-valid", credential("future"), sourcestream.ErrCredential},
		{"application-uri-missing", credential("no-uri"), sourcestream.ErrCredential}, {"private-key-mismatch", mismatch, sourcestream.ErrCredential},
		{"untrusted-server", wrongTrust, sourcestream.ErrDeviceConnect}, {"user-rejected", rejectedUser, sourcestream.ErrDeviceSession},
	} {
		probe, err := service.ProbeCertificateCandidate(ctx, sourceID, row.Revision, 24, rejected.cred)
		require.ErrorIs(t, err, rejected.want, rejected.name)
		require.NotContains(t, err.Error(), secretMarker)
		require.Empty(t, probe.ProbeToken)
		unchanged, err := registry.Source(ctx, sourceID)
		require.NoError(t, err)
		require.Equal(t, row.Revision, unchanged.Revision, rejected.name)
		require.Equal(t, row.ConfigRevision, unchanged.ConfigRevision, rejected.name)
		require.Equal(t, row.Document, unchanged.Document, rejected.name)
		t.Logf("S02 rejected=%s outcome=%s revision=%d", rejected.name, rejected.want, unchanged.Revision)
	}
	read(row.ConfigRevision, 17)
	unchanged, err := service.CertificateStatus(ctx, sourceID, row.Revision)
	require.NoError(t, err)
	require.Equal(t, oldFingerprint, unchanged.Entries[1].Fingerprint, "failed candidates must preserve the active identity")

	verified, err := service.ProbeCertificateCandidate(ctx, sourceID, row.Revision, 24, next)
	require.NoError(t, err)
	_, err = service.ActivateCertificateCandidate(ctx, sourceID, row.Revision, 25, next, verified.ProbeToken, "")
	require.ErrorIs(t, err, sourcestream.ErrCredential)
	_, err = service.ActivateCertificateCandidate(ctx, sourceID, row.Revision, 24, old, verified.ProbeToken, "")
	require.ErrorIs(t, err, sourcestream.ErrCredential)
	_, err = service.ActivateCertificateCandidate(ctx, sourceID, row.Revision+1, 24, next, verified.ProbeToken, "")
	require.ErrorIs(t, err, repo.ErrConflict)
	activate := func(from int64, candidate sourcestream.Credential, probe sourcestream.CertificateProbeResult) sourcestream.SourceCertificateStatus {
		t.Helper()
		auditedCtx := (&audit.Service{}).WithState(ctx)
		previous, err := service.CertificateStatus(ctx, sourceID, from)
		require.NoError(t, err)
		body, err := json.Marshal(map[string]any{
			"id": strconv.FormatInt(sourceID, 10), "expectedRevision": from, "credentials": candidate,
			"probeToken": probe.ProbeToken, "idempotencyKey": fmt.Sprintf("rotation-fixture-%d", from),
		})
		require.NoError(t, err)
		status, err := api.Execute(auditedCtx, "sourceCertificateActivate", body)
		require.NoError(t, err)
		raw, err := json.Marshal(status)
		require.NoError(t, err)
		require.NotContains(t, string(raw), "PRIVATE KEY")
		require.NotContains(t, string(raw), probe.ProbeToken)
		record := audit.StateFromContext(auditedCtx).Record
		require.NotNil(t, record)
		require.Equal(t, strconv.FormatInt(sourceID, 10), record.ResID)
		require.Equal(t, "certificate-rotation-fixture", record.Detail["installationId"])
		require.Equal(t, []string{previous.Entries[1].Fingerprint}, record.Detail["previousFingerprints"])
		require.Equal(t, []string{probe.Fingerprint}, record.Detail["candidateFingerprints"])
		entry, err := json.Marshal(record)
		require.NoError(t, err)
		require.NotContains(t, string(entry), "PRIVATE KEY")
		require.NotContains(t, string(entry), probe.ProbeToken)
		var output struct {
			Status sourcestream.SourceCertificateStatus `json:"certificateStatus"`
		}
		require.NoError(t, json.Unmarshal(raw, &output))
		return output.Status
	}
	current := activate(row.Revision, next, verified)
	require.Equal(t, "expiring", current.Entries[1].Status)
	require.NotEqual(t, oldFingerprint, current.Entries[1].Fingerprint)
	require.Equal(t, verified.Fingerprint, current.Entries[1].Fingerprint)
	device("write", "", 32)
	read(current.ConfigRevision, 32)

	// The site can change trust after a successful activation. Recover using
	// a fresh probe, fresh revision and still-trusted old fixture identity.
	device("reject", "next", 0)
	driver.ReleaseSource(sourceID)
	_, err = service.EdgeResourceRead(ctx, sourceID, current.ConfigRevision, ref, sourcestream.EdgeResourceReadParams{}, 7500)
	require.Error(t, err)
	recovery, err := service.ProbeCertificateCandidate(ctx, sourceID, current.Revision, 24, old)
	require.NoError(t, err)
	current = activate(current.Revision, old, recovery)
	require.Equal(t, oldFingerprint, current.Entries[1].Fingerprint)
	device("write", "", 45)
	read(current.ConfigRevision, 45)

	device("trust", "next", 0)
	fresh, err := service.ProbeCertificateCandidate(ctx, sourceID, current.Revision, 24, next)
	require.NoError(t, err)
	current = activate(current.Revision, next, fresh)
	device("reject", "old", 0)
	driver.ReleaseSource(sourceID)
	retired, err := service.ProbeCertificateCandidate(ctx, sourceID, current.Revision, 24, old)
	require.ErrorIs(t, err, sourcestream.ErrDeviceConnect)
	require.Empty(t, retired.ProbeToken)
	device("write", "", 61)
	read(current.ConfigRevision, 61)
	monitor(current.ConfigRevision, 61)
	t.Logf("S03 rotation read=32 after site-rejection recovery read=45 retired identity rejected refreshed read=61 client-sha256=%s revision=%d", current.Entries[1].Fingerprint, current.Revision)
	statusRequest, err := json.Marshal(map[string]any{"id": strconv.FormatInt(sourceID, 10), "expectedRevision": current.Revision})
	require.NoError(t, err)
	ordinaryViewer := contextx.WithSubject(ctx, contextx.Subject{UserID: 25, AuthType: "session", ResourceKeys: map[string]struct{}{"uns.source": {}, "uns.read": {}}})
	_, err = api.Execute(ordinaryViewer, "sourceCertificateStatus", statusRequest)
	var denied *unsv2.Fault
	require.ErrorAs(t, err, &denied)
	require.Equal(t, "FORBIDDEN", denied.Code)
	for _, fixture := range []struct{ identity, status string }{{"expired", "expired"}, {"future", "notYetValid"}} {
		separate := definition
		separate.Name = "Certificate status " + fixture.identity
		options := *definition.OPCUA
		options.ServerCertificate = readFile(fixture.identity + ".pem")
		separate.OPCUA = &options
		source, err := service.CreateSource(ctx, separate, 0)
		require.NoError(t, err)
		view, err := service.CertificateStatus(ctx, source["id"].(int64), source["revision"].(int64))
		require.NoError(t, err)
		require.Equal(t, fixture.status, view.Entries[0].Status)
		require.Equal(t, "unconfigured", view.Entries[1].Status)
	}
	unsupported, err := service.CreateSource(ctx, sourcestream.SourceDefinition{
		Name: "Certificate status unsupported fixture", Protocol: sourcestream.HTTP, Endpoint: "http://127.0.0.1",
		RuntimeLocation: "local", HTTP: &sourcestream.HTTPConnection{Authentication: "none"},
	}, 0)
	require.NoError(t, err)
	unsupportedStatus, err := service.CertificateStatus(ctx, unsupported["id"].(int64), unsupported["revision"].(int64))
	require.NoError(t, err)
	require.Equal(t, "unsupported", unsupportedStatus.Entries[0].Status)
	logs, err := os.ReadFile(logFile)
	require.NoError(t, err)
	require.NotContains(t, string(logs), secretMarker)
	require.NotContains(t, string(logs), "BEGIN PRIVATE KEY")
	require.NotContains(t, string(logs), verified.ProbeToken)
	t.Log("S04 status confirmed valid, expiring, expired, not yet valid, unconfigured and unsupported; viewer denied; response, audit detail and protocol log exclude secrets")
}

func startRotationDevice(t *testing.T, ctx context.Context) (string, string, func(action, identity string, value float64), string) {
	t.Helper()
	_, filename, _, _ := runtime.Caller(0)
	root := filepath.Clean(filepath.Join(filepath.Dir(filename), "../../../../runtime/source-opcua"))
	require.FileExists(t, filepath.Join(root, "node_modules/node-opcua/package.json"), "install the pinned runtime dependencies before this integration test")
	node, err := exec.LookPath("node")
	require.NoError(t, err)
	dir := t.TempDir()
	logFile := filepath.Join(dir, "device.log")
	logSink, err := os.OpenFile(logFile, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0600)
	require.NoError(t, err)
	t.Cleanup(func() { _ = logSink.Close() })
	// The in-process Go runtime shares device.log with the Node fixture, so the
	// secret-leak assertions at the end of the test cover both processes.
	// Cleanup order matters: the Node fixture stops first, then the Go runtime
	// closes, and only afterwards is the process log output restored.
	previous := log.Writer()
	log.SetOutput(io.MultiWriter(previous, logSink))
	t.Cleanup(func() { log.SetOutput(previous) })
	startUnifiedRuntimeAt(t, dir)
	fixture := exec.CommandContext(ctx, node, filepath.Join(root, "test/fixtures/certificate-rotation.mjs"), dir)
	fixture.Stdout, fixture.Stderr = logSink, logSink
	control, err := fixture.StdinPipe()
	require.NoError(t, err)
	fixture.Cancel = control.Close
	fixture.WaitDelay = 5 * time.Second
	require.NoError(t, fixture.Start())
	t.Cleanup(func() {
		_ = control.Close()
		_ = fixture.Wait()
	})
	var ready struct {
		Endpoint string `json:"endpoint"`
	}
	require.Eventually(t, func() bool {
		body, err := os.ReadFile(filepath.Join(dir, "ready.json"))
		return err == nil && json.Unmarshal(body, &ready) == nil && ready.Endpoint != ""
	}, 15*time.Second, 50*time.Millisecond, "private OPC UA fixture did not become ready")
	sequence := 0
	send := func(action, identity string, value float64) {
		t.Helper()
		sequence++
		require.NoError(t, json.NewEncoder(control).Encode(map[string]any{
			"action": action, "identity": identity, "value": value, "sequence": sequence,
		}))
		ack := filepath.Join(dir, fmt.Sprintf("ack-%d", sequence))
		require.Eventually(t, func() bool {
			body, err := os.ReadFile(ack)
			return err == nil && string(body) == "ok"
		}, 10*time.Second, 25*time.Millisecond, "fixture command %s", action)
	}
	return dir, ready.Endpoint, send, logFile
}
