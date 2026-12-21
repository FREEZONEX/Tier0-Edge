package opcuaruntime

import (
	"context"
	"crypto/sha256"
	"errors"
	"fmt"
	"slices"
	"strconv"
	"strings"

	"backend/internal/domain/sourcestream"
	"github.com/gopcua/opcua/ua"
)

// Read declared metadata independently of value subscriptions: a deleted fixed
// point can prevent the subscription from starting, and a quiet tag emits no values.
func structureSnapshot(ctx context.Context, s session, body *Request) ([]sourcestream.StructureTag, error) {
	ns, err := s.NamespaceArray(ctx)
	if err != nil {
		return nil, err
	}
	nodes := body.Definition.OPCUA.NodeIDs
	var candidates []discoveryCandidate
	rule := body.Discovery
	if rule != nil {
		if len(nodes) != 1 || nodes[0] != rule.Root {
			return nil, fail(codeResourceScope)
		}
		folder, err := discoveryRoot(ctx, s, rule, ns)
		if err != nil {
			return nil, err
		}
		// The old name/type may have matched even if the new one no longer does.
		scope := *rule
		scope.Prefix = ""
		candidates, err = discoveryCandidates(ctx, s, folder, ns, &scope)
		if err != nil {
			return nil, err
		}
	} else {
		for _, raw := range nodes {
			node, err := parseNodeID(raw)
			if err != nil {
				return nil, err
			}
			uri := body.NamespaceURIs[strconv.Itoa(int(node.Namespace()))]
			node, err = structureNode(raw, uri, ns, body.NamespaceIndexPinned)
			if err != nil {
				return nil, err
			}
			candidates = append(candidates, discoveryCandidate{nodeID: node})
		}
	}
	resolve := newTypeResolver(s)
	tags := make([]sourcestream.StructureTag, 0, len(candidates))
	approved := map[string]bool{}
	if rule != nil {
		for _, key := range rule.Approved {
			approved[key] = true
		}
	}
	encodedBytes := 0
	for _, c := range candidates {
		resource, err := describe(ctx, s, c.nodeID, ns, resolve)
		if err != nil {
			var status ua.StatusCode
			if rule == nil && errors.As(err, &status) && status == ua.StatusBadNodeIDUnknown {
				// A referenced type or property can disappear while the tag still exists.
				check, checkErr := s.Read(ctx, &ua.ReadValueID{NodeID: c.nodeID, AttributeID: ua.AttributeIDNodeClass})
				if checkErr == nil && len(check) == 1 && check[0] != nil && check[0].Status == ua.StatusBadNodeIDUnknown {
					continue
				}
			}
			return nil, err
		}
		identity := pointIdentity(body.SourceID, resource)
		if identity == nil || resource.Metadata["valueRank"] == nil {
			return nil, fail(codeProtocolFailed)
		}
		raw, _ := resource.Metadata["dataType"].(string)
		typ, err := parseNodeID(raw)
		if raw == "" || err != nil || int(typ.Namespace()) >= len(ns) {
			return nil, fail(codeProtocolFailed)
		}
		label := trimNamespaceIndex(raw)
		if typ.Namespace() == 0 && typ.IntID() > 0 && typ.IntID() <= 25 {
			label = strings.TrimPrefix(ua.TypeID(typ.IntID()).String(), "TypeID")
		} else {
			label = ns[typ.Namespace()] + "#" + label
		}
		if rank := resource.Metadata["valueRank"]; rank != int32(-1) {
			label += fmt.Sprintf("[rank=%v]", rank)
		}
		digest := sha256.Sum256(mustJSON([]any{label, resource.Metadata["arrayDimensions"], resource.Metadata["sampleSchema"]}))
		tag := sourcestream.StructureTag{Key: identity.key, Name: resource.Name, Type: label, Signature: fmt.Sprintf("%x", digest), Matches: true}
		if rule != nil {
			matches := matchesScalarPoint(resource.Metadata, discoveryScalarTypes(rule.ValueType))
			if body.PointSchema {
				matches = matchesDeclaredPoint(resource.Metadata, rule.ValueType)
			}
			tag.Matches = hasModel(resource.Models, sourcestream.Publish) && strings.HasPrefix(tag.Name, rule.Prefix) && matches && (rule.AutoInclude || approved[tag.Key])
			for _, f := range c.folder.path() {
				tag.Path = append(tag.Path, [2]string{f.NamespaceURI, trimNamespaceIndex(f.ID)})
			}
		}
		encodedBytes += len(mustJSON(tag)) + 1
		if encodedBytes > sourcestream.MaxStructureSnapshotBytes {
			return nil, fail(codeDiscoveryRuleLimit)
		}
		tags = append(tags, tag)
	}
	return tags, nil
}

func structureNode(raw, uri string, namespaces []string, pinned bool) (*ua.NodeID, error) {
	index := slices.Index(namespaces, uri)
	if uri == "" || index < 0 {
		return nil, failWith(codeProtocolFailed, errDiscoveryNamespaceUnavailable)
	}
	id, err := parseNodeID(raw)
	if err != nil {
		return nil, err
	}
	if pinned && int(id.Namespace()) != index {
		return nil, fail(codeResourceScope)
	}
	return parseNodeID("ns=" + strconv.Itoa(index) + ";" + trimNamespaceIndex(raw))
}
