package sourcestream

import (
	"context"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/base64"
	"encoding/json"
	"encoding/pem"
	"math/big"
	"net/url"
	"testing"
	"time"

	"backend/internal/repo"
	"backend/internal/testkit"

	"github.com/stretchr/testify/require"
)

type certificateProbeFixture struct {
	ProtocolRuntime
	probes int
	err    error
}

func (f *certificateProbeFixture) ProbeOPCUACertificate(_ context.Context, _ int64, _ RuntimeSource, _ Credential) error {
	f.probes++
	return f.err
}

func TestOPCUACertificateRotationGuardsSourceActorAndMaterial(t *testing.T) {
	testkit.NewTestDB(t)
	ctx := context.Background()
	driver := &certificateProbeFixture{}
	service := New(driver, nil, base64.StdEncoding.EncodeToString(make([]byte, 32)))
	defer service.Close()
	oldCert, oldKey := testApplicationCertificate(t, 1, "old", time.Now().Add(60*24*time.Hour))
	nextCert, nextKey := testApplicationCertificate(t, 2, "next", time.Now().Add(10*24*time.Hour))
	expiredCert, expiredKey := testApplicationCertificate(t, 3, "expired", time.Now().Add(-time.Hour))
	makeCandidate := func(cert, key string) Credential {
		return Credential{Kind: "custom", Values: map[string]string{"clientCertificatePem": cert, "clientPrivateKeyPem": key}}
	}
	created, err := service.CreateSource(ctx, SourceDefinition{Name: "Rotating secure OPC UA", Protocol: OPCUA,
		Endpoint: "opc.tcp://fixture.invalid:4840", RuntimeLocation: "local",
		OPCUA: &OPCUAOptions{SecurityMode: "SignAndEncrypt", SecurityPolicy: "Basic256Sha256",
			SamplingIntervalMs: 100, NodeIDs: []string{"ns=1;s=Temperature"}, ServerCertificate: oldCert}}, 0)
	require.NoError(t, err)
	id := created["id"].(int64)
	initial, err := service.CertificateStatus(ctx, id, created["revision"].(int64))
	require.NoError(t, err)
	require.Equal(t, "unconfigured", initial.Entries[1].Status)
	require.Equal(t, "unverified", initial.LastCheck.Outcome)

	_, err = service.SaveCredential(ctx, id, initial.Revision, makeCandidate(oldCert, oldKey), "")
	require.NoError(t, err)
	r := repo.NewSourceStreamRepo(ctx)
	row, err := r.Source(ctx, id)
	require.NoError(t, err)
	rev := row.Revision
	oldView, err := service.CertificateStatus(ctx, id, rev)
	require.NoError(t, err)

	_, err = service.ProbeCertificateCandidate(ctx, id, rev, 24, makeCandidate(expiredCert, expiredKey))
	require.ErrorIs(t, err, ErrCredential)
	require.Zero(t, driver.probes)
	driver.err = WithNativeError(ErrDeviceSession, &NativeErrorDetail{Message: "do-not-return-example-secret"})
	_, err = service.ProbeCertificateCandidate(ctx, id, rev, 24, makeCandidate(nextCert, nextKey))
	require.ErrorIs(t, err, ErrDeviceSession)
	require.NotContains(t, err.Error(), "do-not-return-example-secret")
	driver.err = nil

	next := makeCandidate(nextCert, nextKey)
	probe, err := service.ProbeCertificateCandidate(ctx, id, rev, 24, next)
	require.NoError(t, err)
	require.Greater(t, probe.ExpiresAt, probe.CheckedAt)
	require.Len(t, probe.Fingerprint, 64)
	untouched, err := r.Source(ctx, id)
	require.NoError(t, err)
	require.Equal(t, row.Document, untouched.Document)
	require.Equal(t, row.Revision, untouched.Revision)
	require.Equal(t, row.ConfigRevision, untouched.ConfigRevision)

	_, err = service.ActivateCertificateCandidate(ctx, id, rev, 25, next, probe.ProbeToken, "")
	require.ErrorIs(t, err, ErrCredential)
	_, err = service.ActivateCertificateCandidate(ctx, id, rev, 24, makeCandidate(oldCert, oldKey), probe.ProbeToken, "")
	require.ErrorIs(t, err, ErrCredential)
	_, err = service.ActivateCertificateCandidate(ctx, id, rev+1, 24, next, probe.ProbeToken, "")
	require.ErrorIs(t, err, repo.ErrConflict)
	activated, err := service.ActivateCertificateCandidate(ctx, id, rev, 24, next, probe.ProbeToken, "")
	require.NoError(t, err)
	view := activated["certificateStatus"].(SourceCertificateStatus)
	require.Equal(t, "expiring", view.Entries[1].Status)
	require.Equal(t, probe.Fingerprint, view.Entries[1].Fingerprint)
	require.NotEqual(t, oldView.Entries[1].Fingerprint, view.Entries[1].Fingerprint)
	require.Equal(t, "unverified", view.LastCheck.Outcome)
	response, err := json.Marshal(activated)
	require.NoError(t, err)
	require.NotContains(t, string(response), "PRIVATE KEY")
	require.NotContains(t, string(response), probe.ProbeToken)
	_, err = service.ActivateCertificateCandidate(ctx, id, rev, 24, next, probe.ProbeToken, "")
	require.ErrorIs(t, err, repo.ErrConflict)
}

func testApplicationCertificate(t *testing.T, serial int64, name string, expiry time.Time) (string, string) {
	t.Helper()
	priv, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	require.NoError(t, err)
	uri, err := url.Parse("urn:tier0:test:" + name)
	require.NoError(t, err)
	template := &x509.Certificate{SerialNumber: big.NewInt(serial), Subject: pkix.Name{CommonName: name},
		NotBefore: time.Now().Add(-48 * time.Hour), NotAfter: expiry, URIs: []*url.URL{uri}}
	der, err := x509.CreateCertificate(rand.Reader, template, template, priv.Public(), priv)
	require.NoError(t, err)
	key, err := x509.MarshalPKCS8PrivateKey(priv)
	require.NoError(t, err)
	return string(pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: der})),
		string(pem.EncodeToMemory(&pem.Block{Type: "PRIVATE KEY", Bytes: key}))
}
