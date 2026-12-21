package unsv2

import (
	"context"
	"encoding/json"
	"os"
	"strconv"

	"backend/internal/contextx"
	"backend/internal/domain/audit"
	"backend/internal/domain/sourcestream"
)

func (s *Service) sourceCertificateRotation(ctx context.Context, operation string, id, revision int64, fields map[string]json.RawMessage) (any, error) {
	subject, ok := contextx.SubjectFrom(ctx)
	if !ok || subject.AuthType != "session" || subject.UserID <= 0 || subject.FleetTask != nil || subject.MCPRestricted {
		return nil, problem("FORBIDDEN", "Candidate certificates require a local Edge user session")
	}
	if err := require(ctx, "uns.source.manage", "uns.source.credentials"); err != nil {
		return nil, err
	}
	var credentials sourcestream.Credential
	if err := decodeRuntimeCredential(fields["credentials"], &credentials); err != nil {
		return nil, invalid("credentials", "invalid candidate credential")
	}
	r := s.sourceRuntime
	if operation == "sourceCertificateProbeCandidate" {
		result, err := r.ProbeCertificateCandidate(ctx, id, revision, subject.UserID, credentials)
		fingerprint := []string{}
		if result.Fingerprint != "" {
			fingerprint = append(fingerprint, result.Fingerprint)
		}
		recordCertificateRotation(ctx, id, operation, revision, fingerprint, nil)
		return result, err
	}
	previous, _ := r.CertificateStatus(ctx, id, revision)
	before := clientCertificateFingerprints(previous)
	checked, err := r.BindSourceImpact(ctx, id, revision, "credentials", nil)
	if err != nil {
		recordCertificateRotation(ctx, id, operation, revision, before, nil)
		return nil, err
	}
	result, err := r.ActivateCertificateCandidate(checked, id, revision, subject.UserID, credentials,
		resourceString(fields, "probeToken"), resourceString(fields, "confirmedImpactRevision"))
	after, _ := result["certificateStatus"].(sourcestream.SourceCertificateStatus)
	recordCertificateRotation(ctx, id, operation, revision, before, clientCertificateFingerprints(after))
	return result, err
}

func clientCertificateFingerprints(status sourcestream.SourceCertificateStatus) []string {
	var values []string
	for _, entry := range status.Entries {
		if entry.Usage == "clientIdentity" && entry.Fingerprint != "" {
			values = append(values, entry.Fingerprint)
		}
	}
	return values
}

func recordCertificateRotation(ctx context.Context, id int64, action string, revision int64, before, after []string) {
	if state := audit.StateFromContext(ctx); state != nil {
		state.Record = &audit.RecordInput{
			ResType: audit.ResTypeUNS, ResID: strconv.FormatInt(id, 10), BusinessType: audit.BizUpdate,
			Detail: map[string]any{"action": action, "installationId": os.Getenv("TIER0_INSTALLATION_ID"),
				"expectedRevision": revision, "previousFingerprints": before, "candidateFingerprints": after},
		}
	}
}
