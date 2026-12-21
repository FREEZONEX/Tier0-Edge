package sourcestream

import (
	"context"
	"crypto/sha256"
	"crypto/x509"
	"encoding/hex"
	"encoding/json"
	"encoding/pem"
	"time"

	"backend/internal/repo"
)

const sourceCertificateNotice = 30 * 24 * time.Hour

type CertificateEntry struct {
	Usage       string `json:"usage"`
	Fingerprint string `json:"fingerprint,omitempty"`
	Issuer      string `json:"issuer,omitempty"`
	NotBefore   int64  `json:"notBefore,omitempty"`
	NotAfter    int64  `json:"notAfter,omitempty"`
	Status      string `json:"status"`
}

type CertificateCheck struct {
	CheckedAt      int64  `json:"checkedAt"`
	ConfigRevision int64  `json:"configRevision"`
	Outcome        string `json:"outcome"`
	Reason         string `json:"reason,omitempty"`
}

type SourceCertificateStatus struct {
	SourceID             int64              `json:"sourceId,string"`
	Revision             int64              `json:"revision"`
	ConfigRevision       int64              `json:"configRevision"`
	Protocol             Protocol           `json:"protocol"`
	SecurityMode         string             `json:"securityMode,omitempty"`
	Policy               string             `json:"policy,omitempty"`
	Entries              []CertificateEntry `json:"entries"`
	LastCheck            CertificateCheck   `json:"lastCheck"`
	ClientCertificatePEM string             `json:"clientCertificatePem,omitempty"`
}

func (s *Service) PublicOPCUAClientCertificate(ctx context.Context, id, revision int64) string {
	def, credential, source, err := s.connectionSnapshot(ctx, id, nil)
	if err != nil || source.Revision != revision || def.Protocol != OPCUA || def.ConnectionRole() != ClientRole ||
		def.OPCUA == nil || def.OPCUA.SecurityMode == "None" {
		return ""
	}
	if value := credential.Values["clientCertificatePem"]; value != "" {
		block, _ := pem.Decode([]byte(value))
		if block != nil && block.Type == "CERTIFICATE" {
			if cert, err := x509.ParseCertificate(block.Bytes); err == nil {
				return string(pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: cert.Raw}))
			}
		}
		return ""
	}
	runtime, ok := s.runtime.(interface {
		OPCUAClientCertificate(context.Context, int64, string) (string, error)
	})
	if !ok {
		return ""
	}
	certificate, err := runtime.OPCUAClientCertificate(ctx, id, def.OPCUA.ServerCertificate)
	if err != nil {
		return ""
	}
	return certificate
}

func certificateEntry(cert *x509.Certificate, usage string, now time.Time) CertificateEntry {
	fingerprint := sha256.Sum256(cert.Raw)
	result := CertificateEntry{Usage: usage, Fingerprint: hex.EncodeToString(fingerprint[:]), Issuer: cert.Issuer.String(),
		NotBefore: cert.NotBefore.UnixMilli(), NotAfter: cert.NotAfter.UnixMilli(), Status: "valid"}
	switch {
	case now.Before(cert.NotBefore):
		result.Status = "notYetValid"
	case !now.Before(cert.NotAfter):
		result.Status = "expired"
	case cert.NotAfter.Sub(now) <= sourceCertificateNotice:
		result.Status = "expiring"
	}
	return result
}

func (s *Service) certificateSource(ctx context.Context, id, revision int64) (repo.Source, SourceDefinition, error) {
	current, err := repo.NewSourceStreamRepo(ctx).Source(ctx, id)
	var definition SourceDefinition
	if err != nil {
		return current, definition, err
	}
	if current.Revision != revision {
		return current, definition, repo.ErrConflict
	}
	if err := json.Unmarshal([]byte(current.Document), &definition); err != nil {
		return current, definition, ErrCredential
	}
	return current, definition, nil
}

func (s *Service) CertificateStatus(ctx context.Context, id, revision int64) (SourceCertificateStatus, error) {
	current, def, err := s.certificateSource(ctx, id, revision)
	if err != nil {
		return SourceCertificateStatus{}, err
	}
	view := SourceCertificateStatus{SourceID: id, Revision: current.Revision, ConfigRevision: current.ConfigRevision,
		Protocol: def.Protocol, LastCheck: CertificateCheck{ConfigRevision: current.ConfigRevision, Outcome: "unverified"}}
	if def.Protocol != OPCUA || def.OPCUA == nil || def.ConnectionRole() != ClientRole {
		view.Entries = []CertificateEntry{{Usage: "serverTrust", Status: "unsupported"}, {Usage: "clientIdentity", Status: "unsupported"}}
		return view, nil
	}
	view.SecurityMode, view.Policy = def.OPCUA.SecurityMode, def.OPCUA.SecurityPolicy
	trustPEM := def.OPCUA.ServerCertificate
	var clientPEM string
	nativeReferences, err := def.tlsReferences()
	if err != nil {
		return SourceCertificateStatus{}, err
	}
	if nativeReferences != nil && nativeReferences.CARef != "" {
		trust, err := s.readTLSCredential(ctx, id, nativeReferences.CARef)
		if err != nil {
			return SourceCertificateStatus{}, err
		}
		trustPEM = trust.Values["caCertificatePem"]
	}
	identityRef := def.CredentialRef
	if nativeReferences != nil && nativeReferences.ClientIdentityRef != "" {
		identityRef = nativeReferences.ClientIdentityRef
	}
	if identityRef != "" {
		identity, err := s.readTLSCredential(ctx, id, identityRef)
		if err != nil {
			return SourceCertificateStatus{}, err
		}
		clientPEM = identity.Values["clientCertificatePem"]
	}
	now := time.Now()
	ready := view.SecurityMode == "SignAndEncrypt"
	for _, entry := range []struct{ usage, pem string }{{"serverTrust", trustPEM}, {"clientIdentity", clientPEM}} {
		certificates, err := publicCertificates(entry.pem, false)
		if err != nil {
			return SourceCertificateStatus{}, ErrCredential
		}
		if len(certificates) == 0 {
			view.Entries = append(view.Entries, CertificateEntry{Usage: entry.usage, Status: "unconfigured"})
			ready = false
			continue
		}
		for _, cert := range certificates {
			summary := certificateEntry(cert, entry.usage, now)
			view.Entries = append(view.Entries, summary)
			ready = ready && (summary.Status == "valid" || summary.Status == "expiring")
		}
	}
	// A data check reads a declared OPC UA point. Connection-only health is
	// never enough, and config changes clear the saved Source checks.
	if current.DataCheck != nil && ready {
		view.LastCheck.CheckedAt = current.DataCheck.CheckedAt
		view.LastCheck.Reason = current.DataCheck.ErrorCode
		view.LastCheck.Outcome = "failed"
		if current.DataCheck.Health == "healthy" {
			view.LastCheck.Outcome = "verified"
		}
	}
	return view, nil
}
