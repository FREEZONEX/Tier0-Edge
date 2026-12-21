package sourcestream

import (
	"context"
	"encoding/json"
	"slices"
	"strings"
	"time"

	"backend/internal/contextx"
	"backend/internal/repo"
	"backend/internal/streamexec"
)

// Poll one selected trigger point with the normal UA event encoder and Source-owned credentials.
func (s *Service) fetchOPCUATriggerPoint(ctx context.Context, frozen repo.StreamSourceSnapshot, binding ProgramSourceBinding, ref string) (json.RawMessage, error) {
	ctx, cancel := context.WithTimeout(ctx, 5*time.Second)
	defer cancel()
	def, credential, current, err := s.connectionSnapshot(ctx, frozen.SourceID, nil)
	if err != nil {
		return nil, err
	}
	if current.ConfigRevision != frozen.ConfigRevision || current.ConfigRevision != binding.ConfigRevision {
		return nil, repo.ErrConflict
	}
	node, ok := OPCUANodeIDFromRef(ref)
	if !ok || current.Protocol != string(OPCUA) || def.Protocol != OPCUA || def.ConnectionRole() != ClientRole || !allowsOPCUAPoint(def, ref) || binding.Target != nil {
		return nil, streamexec.ErrSourceDenied
	}
	connection, err := programAcquiredSource(def, []string{ref}, binding.Acquisition)
	if err != nil || connection.WatchDiscovery != nil || !connection.WatchPointIdentity || len(connection.WatchNamespaceURIs) != 1 {
		return nil, streamexec.ErrSourceDenied
	}
	var uri string
	for _, expected := range connection.WatchNamespaceURIs {
		uri = expected
	}
	// Connection-only Sources require a real readable Variable discovered in this namespace.
	// A synthesized direct descriptor or an unrelated observation cannot authorize the read.
	canonical := strings.TrimPrefix(node, "ns=0;")
	ctx = context.WithValue(ctx, watchConfigRevisionKey{}, current.ConfigRevision)
	if len(def.OPCUA.NodeIDs) == 0 {
		var observed []NativeResource
		matches := func(r NativeResource) bool {
			observedID, valid := OPCUANodeIDFromRef(r.ID)
			pointID, _ := r.Metadata["nodeId"].(string)
			return valid && strings.TrimPrefix(observedID, "ns=0;") == canonical && strings.TrimPrefix(pointID, "ns=0;") == canonical &&
				r.Metadata["namespaceUri"] == uri && slices.Contains(programV2NativeActions(def, &r), "source.read")
		}
		if len(current.Resources) > 0 && json.Unmarshal([]byte(current.Resources), &observed) != nil {
			return nil, streamexec.ErrSourceDenied
		}
		if !slices.ContainsFunc(observed, matches) {
			// Lightweight browsing does not persist descriptors. Resolve just the
			// chosen point using the same permission as interactive discovery.
			subject, ok := contextx.SubjectFrom(ctx)
			if !ok || !contextx.HasResource(subject, "uns.source.manage") || subject.AuthType == "apiKey" && subject.APIKeyPermission == "read_only" {
				return nil, streamexec.ErrSourceDenied
			}
			if s.runtime == nil {
				return nil, ErrUnavailable
			}
			probe := def.Connection()
			probe.DiscoverResourceRefs = []string{ref}
			points, err := s.runtime.Discover(ctx, current.ID, probe, credential, "")
			if err != nil {
				return nil, err
			}
			if !slices.ContainsFunc(points, matches) {
				return nil, streamexec.ErrSourceDenied
			}
		}
	}
	runtime, ok := s.runtime.(interface {
		PollOnce(context.Context, int64, RuntimeSource, Credential, func(SourceInput) error) error
	})
	if !ok {
		return nil, ErrUnavailable
	}
	connection.OPCUA.NodeIDs = []string{node}
	connection.WatchMethod, connection.WatchNamespacePinned = "poll", true
	var sample json.RawMessage
	err = runtime.PollOnce(ctx, current.ID, connection, credential, func(input SourceInput) error {
		if input.ResourceRef != ref || sample != nil {
			return ErrVendorResponse
		}
		raw, err := json.Marshal(input.Data)
		var point struct {
			NodeID       string `json:"nodeId"`
			NamespaceURI string `json:"namespaceUri"`
		}
		if err != nil || len(raw) > 256*1024 || json.Unmarshal(raw, &point) != nil || strings.TrimPrefix(point.NodeID, "ns=0;") != canonical || point.NamespaceURI != uri {
			return ErrVendorResponse
		}
		sample = raw
		return nil
	})
	if err != nil {
		return nil, err
	}
	if sample == nil {
		return nil, ErrPreviewNoSample
	}
	return sample, nil
}
