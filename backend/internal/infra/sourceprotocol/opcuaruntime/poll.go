package opcuaruntime

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"slices"
	"strconv"
	"time"

	"backend/internal/domain/sourcehealth"
	"backend/internal/domain/sourcestream"
	"github.com/gopcua/opcua/id"
	"github.com/gopcua/opcua/ua"
)

func fixedNodeID(declared *ua.NodeID, namespaces []string, body Request) (*ua.NodeID, error) {
	if body.NamespaceURIs == nil {
		return declared, nil
	}
	uri := body.NamespaceURIs[strconv.Itoa(int(declared.Namespace()))]
	index := slices.Index(namespaces, uri)
	if uri == "" || index < 0 || (body.NamespaceIndexPinned && index != int(declared.Namespace())) {
		return nil, failWith(codeResourceScope, errors.New("selected OPC UA namespace is unavailable in the Source scope"))
	}
	return parseNodeID("ns=" + strconv.Itoa(index) + ";" + trimNamespaceIndex(nodeIDString(declared)))
}

func pollFixedPoints(ctx context.Context, s session, definition *sourcestream.SourceDefinition, body Request, w http.ResponseWriter) error {
	return pollPoints(ctx, s, body, nil, "", 0, func(s session) ([]*discoveredPoint, error) {
		namespaces, err := s.NamespaceArray(ctx)
		if err != nil {
			return nil, err
		}
		var resolve typeResolver
		if body.PointSchema {
			resolve = newTypeResolver(s)
		}
		var points []*discoveredPoint
		for _, declared := range definition.OPCUA.NodeIDs {
			node, err := parseNodeID(declared)
			if err != nil {
				return nil, err
			}
			node, err = fixedNodeID(node, namespaces, body)
			if err != nil {
				return nil, err
			}
			resource, err := describe(ctx, s, node, namespaces, resolve)
			if err != nil && !pointMetadataUnavailable(err) {
				return nil, err
			}
			if err != nil {
				// The selected reference is in scope even if its declaration
				// disappeared. Ask for Value to obtain its actual point quality.
				metadata := map[string]any{"nodeId": nodeIDString(node)}
				metadata["sampleSchemaStatusCode"] = errorDetail(err).Code
				if ns := int(node.Namespace()); ns < len(namespaces) {
					metadata["namespaceUri"] = namespaces[ns]
				}
				resource = &sourcestream.NativeResource{Metadata: metadata}
			}
			point := &discoveredPoint{resource: resource, resourceRef: "opcua:" + declared}
			if body.PointIdentity {
				point.identity = pointIdentity(body.SourceID, resource)
				if point.identity == nil {
					return nil, failWith(codeResourceScope, errDiscoveryNamespaceUnavailable)
				}
			}
			if body.PointSchema && !hasModel(resource.Models, sourcestream.Publish) {
				// A restored point can return Good on the same running watch.
				// Resolve its declaration on recovery, once its Value is usable.
				point.resolveMissingSchema = func(ctx context.Context) (*sourcestream.NativeResource, error) {
					return describe(ctx, s, node, namespaces, resolve)
				}
			}
			points = append(points, point)
		}
		if len(points) == 0 {
			return nil, fail(codeProtocolFailed)
		}
		return points, nil
	}, w)
}

// Only an actual per-node operation result qualifies. A service error, even
// with the same numeric code, gives no evidence about this individual point.
func pointMetadataUnavailable(err error) bool {
	var item statusError
	return errors.As(err, &item) && (item.status == ua.StatusBadNodeIDUnknown ||
		item.status == ua.StatusBadNotReadable || item.status == ua.StatusBadUserAccessDenied)
}

// Metadata reads request several attributes per point and must obey the
// same read limit even on servers allowing only one operation per call.
type metadataReadSession struct {
	session
	limit          int
	requestedLimit int
}

func (s *metadataReadSession) Read(ctx context.Context, nodes ...*ua.ReadValueID) ([]*ua.DataValue, error) {
	if s.limit == 0 {
		limit, err := operationLimit(ctx, s.session, id.Server_ServerCapabilities_OperationLimits_MaxNodesPerRead, s.requestedLimit)
		if err != nil {
			return nil, err
		}
		s.limit = limit
		if s.limit == 0 {
			s.limit = discoveryBatchSize
		}
	}
	if len(nodes) <= s.limit {
		return s.session.Read(ctx, nodes...)
	}
	results := make([]*ua.DataValue, 0, len(nodes))
	for batch := range slices.Chunk(nodes, s.limit) {
		values, err := s.session.Read(ctx, batch...)
		if err != nil {
			return nil, err
		}
		if len(values) != len(batch) {
			return nil, fmt.Errorf("incomplete OPC UA metadata Read response: requested %d, received %d entries", len(batch), len(values))
		}
		results = append(results, values...)
	}
	return results, nil
}

// Each Read is a separate service exchange. A service error covers every
// unresolved point in this request; it supplies no individual quality codes.
func sampleDiscoveryPoints(ctx context.Context, s session, points []*discoveredPoint, body Request, valueTypes []ua.TypeID, resourceRef string, size int, w http.ResponseWriter) error {
	cycleStart := time.Now()
	completedGood := 0
	batchNumber, end := 0, 0
	for batch := range slices.Chunk(points, size) {
		if ctx.Err() != nil {
			return nil
		}
		batchNumber++
		end += len(batch)
		requests := make([]*ua.ReadValueID, len(batch))
		for j, point := range batch {
			node, err := parseNodeID(metadataText(point.resource.Metadata, "nodeId"))
			if err != nil {
				return failWith(codeProtocolFailed, err)
			}
			requests[j] = &ua.ReadValueID{NodeID: node, AttributeID: ua.AttributeIDValue}
		}
		start := time.Now()
		values, readErr := s.Read(ctx, requests...)
		if ctx.Err() != nil {
			return nil
		}
		d := sourcehealth.OPCUAReadBatch{Method: "poll", Total: len(points), BatchNumber: batchNumber,
			Requested: len(batch), Unknown: len(batch), Unattempted: len(points) - end, CompletedGood: completedGood,
			DurationMs: time.Since(start).Milliseconds()}
		if readErr == nil {
			observed := true
			d.ResponseHeaderObserved = &observed
			for j, value := range values[:min(len(values), len(batch))] {
				if ctx.Err() != nil {
					return nil
				}
				if value == nil {
					continue
				}
				d.Returned++
				d.Unknown--
				switch uint32(value.Status) >> 30 {
				case 0:
					d.Good++
				case 1:
					d.Uncertain++
				default:
					d.Bad++
				}
				point := batch[j]
				if point.resolveMissingSchema != nil && hasGoodSeverity(value.Status) && !start.Before(point.nextSchemaCheck) {
					restored, err := point.resolveMissingSchema(ctx)
					if err == nil && hasSampleSchema(restored.Metadata) {
						point.resource = restored
						point.resolveMissingSchema = nil
					} else {
						// A readable Value may coexist with denied metadata. Limit extra
						// requests while retaining the wire value and its real quality.
						point.nextSchemaCheck = time.Now().Add(time.Minute)
						delete(point.resource.Metadata, "sampleSchemaStatusCode")
						if detail := errorDetail(err); detail != nil {
							point.resource.Metadata["sampleSchemaStatusCode"] = detail.Code
						}
					}
				}
				ref := resourceRef
				if point.resourceRef != "" {
					ref = point.resourceRef
				}
				sampleTime := watchSampleTime(value)
				if body.Method == "poll" {
					sampleTime = cycleStart.UnixMilli()
				}
				line, emit, err := encodeDiscoveryEvent(point, value, body.PointSchema, valueTypes, ref, sampleTime)
				if err != nil {
					if readErr == nil {
						readErr = err
					}
					continue
				}
				if emit {
					if _, err := w.Write(append(line, '\n')); err != nil {
						return err
					}
				}
			}
			if readErr == nil && (len(values) != len(batch) || d.Unknown != 0) {
				readErr = fmt.Errorf("incomplete OPC UA Read response: requested %d, received %d entries (%d point results)", len(batch), len(values), d.Returned)
			}
		}
		if readErr != nil {
			if detail := errorDetail(readErr); detail != nil {
				d.StatusCode = detail.Code
			}
		}
		d.ObservedAt = time.Now().UnixMilli()
		d.CycleDurationMs = time.Since(cycleStart).Milliseconds()
		if body.IncludeReadBatches {
			line := mustJSON(struct {
				ReadBatch sourcehealth.OPCUAReadBatch `json:"readBatch"`
			}{d})
			if _, err := w.Write(append(line, '\n')); err != nil {
				return err
			}
		}
		if flusher, ok := w.(http.Flusher); ok {
			flusher.Flush()
		}
		if readErr != nil {
			return failWith(codeProtocolFailed, readErr)
		}
		completedGood += d.Good
	}
	return nil
}
