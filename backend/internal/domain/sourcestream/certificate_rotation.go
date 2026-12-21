package sourcestream

import (
	"context"
	"crypto/hmac"
	"crypto/rand"
	"encoding/base64"
	"encoding/json"
	"errors"
	"os"
	"time"

	"backend/internal/repo"
)

const candidateCertificateReference = "candidate-certificate"
const candidateCertificateTTL = 5 * time.Minute

type certificateProbeClaim struct {
	SourceID       int64  `json:"sourceId"`
	Revision       int64  `json:"revision"`
	ConfigRevision int64  `json:"configRevision"`
	ActorID        int64  `json:"actorId"`
	InstallationID string `json:"installationId"`
	Endpoint       string `json:"endpoint"`
	Digest         string `json:"digest"`
	ExpiresAt      int64  `json:"expiresAt"`
}

type CertificateProbeResult struct {
	ProbeToken     string `json:"probeToken"`
	Fingerprint    string `json:"fingerprint"`
	CheckedAt      int64  `json:"checkedAt"`
	Revision       int64  `json:"revision"`
	ConfigRevision int64  `json:"configRevision"`
	ExpiresAt      int64  `json:"expiresAt"`
}

func (s *Service) certificateProbeClaim(actor int64, current repo.Source, def SourceDefinition, credentials Credential) (certificateProbeClaim, error) {
	if actor <= 0 {
		return certificateProbeClaim{}, ErrForbidden
	}
	raw, err := json.Marshal(credentials)
	if err != nil {
		return certificateProbeClaim{}, ErrCredential
	}
	digest, err := s.CredentialIntentDigest(raw)
	if err != nil {
		return certificateProbeClaim{}, err
	}
	return certificateProbeClaim{SourceID: current.ID, Revision: current.Revision, ConfigRevision: current.ConfigRevision,
		ActorID: actor, InstallationID: os.Getenv("TIER0_INSTALLATION_ID"), Endpoint: def.Endpoint, Digest: digest}, nil
}

func (s *Service) ProbeCertificateCandidate(ctx context.Context, id, revision, actor int64, credentials Credential) (CertificateProbeResult, error) {
	current, definition, err := s.certificateSource(ctx, id, revision)
	if err != nil {
		return CertificateProbeResult{}, err
	}
	if definition.Protocol != OPCUA || definition.ConnectionRole() != ClientRole || definition.OPCUA == nil ||
		definition.OPCUA.SecurityMode != "SignAndEncrypt" || len(definition.OPCUA.NodeIDs) == 0 {
		return CertificateProbeResult{}, invalid("opcua", "unsupportedCapability")
	}
	if (credentials.Kind != "basic" && credentials.Kind != "custom") || !onlyTLSValues(credentials) ||
		credentials.Values["clientCertificatePem"] == "" || credentials.Values["clientPrivateKeyPem"] == "" {
		return CertificateProbeResult{}, ErrCredential
	}
	if _, err := s.cipher.Seal(id, credentials); err != nil {
		return CertificateProbeResult{}, err
	}
	claim, err := s.certificateProbeClaim(actor, current, definition, credentials)
	if err != nil {
		return CertificateProbeResult{}, err
	}
	// The candidate must affect the same slots that the guarded activation
	// will select. Deliberately independent trust/identity slots prevail.
	if err := provisionTLSReferences(&definition, definition.CredentialRef, candidateCertificateReference, credentials); err != nil {
		return CertificateProbeResult{}, err
	}
	refs, err := definition.tlsReferences()
	if err != nil || refs == nil || refs.ClientIdentityRef != candidateCertificateReference ||
		credentials.Values["caCertificatePem"] != "" && refs.CARef != candidateCertificateReference {
		return CertificateProbeResult{}, ErrCredential
	}
	definition, credentialsForProbe, err := resolveSourceTLSWith(definition, credentials, func(ref string) (Credential, error) {
		if ref == candidateCertificateReference {
			return credentials, nil
		}
		return s.readTLSCredential(ctx, id, ref)
	})
	if err != nil {
		return CertificateProbeResult{}, err
	}
	trust, err := publicCertificates(definition.OPCUA.ServerCertificate, false)
	if err != nil || len(trust) != 1 {
		return CertificateProbeResult{}, ErrCredential
	}
	identity, err := publicCertificates(credentials.Values["clientCertificatePem"], false)
	if err != nil || len(identity) == 0 || len(identity[0].URIs) != 1 {
		return CertificateProbeResult{}, ErrCredential
	}
	prober, ok := s.runtime.(interface {
		ProbeOPCUACertificate(context.Context, int64, RuntimeSource, Credential) error
	})
	if !ok {
		return CertificateProbeResult{}, ErrUnavailable
	}
	bounded, cancel := context.WithTimeout(ctx, 10*time.Second)
	defer cancel()
	if err := prober.ProbeOPCUACertificate(bounded, id, definition, credentialsForProbe); err != nil {
		// Protocol libraries can include upstream text in errors. Expose only
		// the phase and omit diagnostics from the write-only credential path.
		return CertificateProbeResult{}, safeCertificateProbeError(err)
	}

	now := time.Now()
	expiresAt := now.Add(candidateCertificateTTL)
	for _, certificate := range append(trust, identity...) {
		if certificate.NotAfter.Before(expiresAt) {
			expiresAt = certificate.NotAfter
		}
	}
	if !now.Before(expiresAt) {
		return CertificateProbeResult{}, ErrCredential
	}
	claim.ExpiresAt = expiresAt.UnixMilli()
	plain, err := json.Marshal(claim)
	if err != nil {
		return CertificateProbeResult{}, ErrCredential
	}
	aead := s.cipher.aead
	nonce := make([]byte, aead.NonceSize())
	if _, err := rand.Read(nonce); err != nil {
		return CertificateProbeResult{}, ErrUnavailable
	}
	token := base64.RawURLEncoding.EncodeToString(aead.Seal(nonce, nonce, plain, []byte("source-certificate-probe/1")))
	return CertificateProbeResult{ProbeToken: token, Fingerprint: certificateEntry(identity[0], "clientIdentity", now).Fingerprint,
		CheckedAt: now.UnixMilli(), ExpiresAt: claim.ExpiresAt, Revision: revision, ConfigRevision: current.ConfigRevision}, nil
}

func (s *Service) ActivateCertificateCandidate(ctx context.Context, id, revision, actor int64, credentials Credential, token, confirmed string) (map[string]any, error) {
	current, definition, err := s.certificateSource(ctx, id, revision)
	if err != nil {
		return nil, err
	}
	expected, err := s.certificateProbeClaim(actor, current, definition, credentials)
	if err != nil {
		return nil, err
	}
	raw, err := base64.RawURLEncoding.DecodeString(token)
	aead := s.cipher.aead
	if err != nil || len(raw) < aead.NonceSize()+aead.Overhead() || len(raw) > 4096 {
		return nil, ErrCredential
	}
	n := aead.NonceSize()
	plain, err := aead.Open(nil, raw[:n], raw[n:], []byte("source-certificate-probe/1"))
	var claim certificateProbeClaim
	if err != nil || json.Unmarshal(plain, &claim) != nil || time.Now().UnixMilli() >= claim.ExpiresAt ||
		!hmac.Equal([]byte(claim.Digest), []byte(expected.Digest)) {
		return nil, ErrCredential
	}
	claim.Digest, claim.ExpiresAt = expected.Digest, 0
	if claim != expected {
		return nil, ErrCredential
	}
	if _, err := s.SaveCredential(ctx, id, revision, credentials, confirmed); err != nil {
		return nil, err
	}
	status, err := s.CertificateStatus(ctx, id, revision+1)
	if err != nil {
		return nil, err
	}
	return map[string]any{"certificateStatus": status, "sourceId": id, "revision": status.Revision, "configRevision": status.ConfigRevision}, nil
}

func safeCertificateProbeError(err error) error {
	switch {
	case errors.Is(err, ErrDeviceConnect):
		return ErrDeviceConnect
	case errors.Is(err, ErrDeviceSession):
		return ErrDeviceSession
	case errors.Is(err, ErrPreviewNodeRead):
		return ErrPreviewNodeRead
	case errors.Is(err, ErrCredential):
		return ErrCredential
	default:
		return ErrUnavailable
	}
}
