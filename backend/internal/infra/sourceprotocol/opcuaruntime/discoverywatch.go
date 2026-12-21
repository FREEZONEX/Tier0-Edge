package opcuaruntime

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"net/http"
	"slices"
	"strconv"
	"strings"
	"time"

	"backend/internal/domain/sourcestream"
	"github.com/gopcua/opcua/id"
	"github.com/gopcua/opcua/ua"
)

// Older rules select a storage type that can cover several UA scalar types.
var legacyDiscoveryTypes = map[string][]ua.TypeID{
	"boolean": {ua.TypeIDBoolean},
	"string":  {ua.TypeIDString},
	"integer": {ua.TypeIDSByte, ua.TypeIDByte, ua.TypeIDInt16, ua.TypeIDUint16, ua.TypeIDInt32, ua.TypeIDUint32, ua.TypeIDInt64},
	"number":  {ua.TypeIDSByte, ua.TypeIDByte, ua.TypeIDInt16, ua.TypeIDUint16, ua.TypeIDInt32, ua.TypeIDUint32, ua.TypeIDInt64, ua.TypeIDFloat, ua.TypeIDDouble},
}

func discoveryScalarTypes(valueType string) []ua.TypeID {
	if id := sourcestream.OPCUADiscoveryBuiltinID(valueType); id != 0 {
		return []ua.TypeID{ua.TypeID(id)}
	}
	return legacyDiscoveryTypes[valueType]
}

// pointIdentityResult is the stable record identity of a point. Namespace
// indexes change when a server restarts, so the key uses the URI.
type pointIdentityResult struct {
	key      string
	recordID string
}

// pointIdentity keys a point by namespace URI and the node id without its
// namespace index, and derives the record id from the source and that key.
func pointIdentity(sourceID int64, resource *sourcestream.NativeResource) *pointIdentityResult {
	if resource == nil {
		return nil
	}
	namespaceUri, _ := resource.Metadata["namespaceUri"].(string)
	nodeID, _ := resource.Metadata["nodeId"].(string)
	if namespaceUri == "" {
		return nil
	}
	// Namespace indexes may change when a server restarts.
	key := string(mustJSON([]string{namespaceUri, trimNamespaceIndex(nodeID)}))
	digest := sha256.Sum256([]byte(string(mustJSON([]any{sourceID, key}))))
	return &pointIdentityResult{key: key, recordID: hex.EncodeToString(digest[:])}
}

// trimNamespaceIndex removes a leading ns=<index>; the way the Node adapter's
// /^ns=\d+;/ replacement did.
func trimNamespaceIndex(nodeID string) string {
	if _, after, ok := cutNamespacePrefix(nodeID); ok {
		return after
	}
	return nodeID
}

// discoveryWatch periodically rescans a rule's points and samples them. As
// with watch, a failure before the response head is returned for the caller;
// afterwards the stream ends with one error line and nil. A canceled request
// ends the stream without an error line.
func discoveryWatch(ctx context.Context, s session, body Request, w http.ResponseWriter) error {
	rule := body.Discovery
	options := body.Definition.OPCUA
	typed := body.PointSchema == true
	useDeclared := typed && rule != nil && rule.ValueType == "declared"
	var valueTypes []ua.TypeID
	if rule != nil {
		valueTypes = discoveryScalarTypes(rule.ValueType)
	}
	if rule == nil || options == nil ||
		(!useDeclared && len(valueTypes) == 0) ||
		len(options.NodeIDs) != 1 || options.NodeIDs[0] != rule.Root ||
		rule.NamespaceURI == "" ||
		rule.IntervalMs < 1000 || rule.IntervalMs > 86400000 {
		return failWith(codeProtocolFailed, errInvalidDiscoveryRule)
	}
	// prefix, autoInclude and approved reach this code as their decoded
	// types: a string, a boolean, and null or an array. Automatic admission
	// is explicit, so an approval list only applies without autoInclude.
	var approved map[string]bool
	if !rule.AutoInclude {
		approved = make(map[string]bool, len(rule.Approved))
		for _, key := range rule.Approved {
			approved[key] = true
		}
	}
	switch body.Method {
	case "subscribe":
		return subscribeDiscovery(ctx, s, body, approved, valueTypes, w)
	case "", "poll":
		// Saved discovery rules without an explicit method use periodic reads.
	default:
		return failWith(codeProtocolFailed, errInvalidDiscoveryRule)
	}
	return pollPoints(ctx, s, body, valueTypes, "opcua:"+rule.Root, time.Duration(rule.IntervalMs)*time.Millisecond, func(s session) ([]*discoveredPoint, error) {
		return scanDiscoveryPoints(ctx, s, body.SourceID, rule, typed, valueTypes, approved)
	}, w)
}

func pollPoints(ctx context.Context, s session, body Request, valueTypes []ua.TypeID, resourceRef string, interval time.Duration, load func(session) ([]*discoveredPoint, error), w http.ResponseWriter) error {
	size, err := operationLimit(ctx, s, id.Server_ServerCapabilities_OperationLimits_MaxNodesPerRead, body.Definition.OPCUA.ReadBatchSize)
	if err != nil {
		if ctx.Err() != nil {
			return nil
		}
		return failWith(codeProtocolFailed, err)
	}
	if size == 0 {
		size = discoveryBatchSize
	}
	samplingInterval := time.Duration(body.Definition.OPCUA.SamplingIntervalMs) * time.Millisecond
	if samplingInterval <= 0 {
		// Unreachable after validateClient; kept as a floor so a direct call
		// cannot busy-loop.
		samplingInterval = time.Millisecond
	}

	var (
		points      []*discoveredPoint
		nextScan    time.Time
		nextSample  time.Time
		headWritten bool
	)
	for ctx.Err() == nil {
		if !headWritten || (interval > 0 && !time.Now().Before(nextScan)) {
			scanned, err := load(&metadataReadSession{session: s, limit: size})
			if err != nil {
				if ctx.Err() != nil {
					return nil
				}
				return finishDiscoveryError(w, headWritten, err)
			}
			points = scanned
			body.watch.publishDiscovery(ctx, points)
			nextScan = time.Now().Add(interval)
			if !headWritten && ctx.Err() == nil {
				if body.PollOnce {
					w.Header().Set("X-Tier0-Poll-Once", "1")
				}
				writeWatchReady(w)
				headWritten = true
			}
		}
		if nextSample.IsZero() || !time.Now().Before(nextSample) {
			if err := sampleDiscoveryPoints(ctx, s, points, body, valueTypes, resourceRef, size, w); err != nil {
				if ctx.Err() != nil {
					return nil
				}
				return finishDiscoveryError(w, headWritten, err)
			}
			if body.PollOnce {
				_, err := w.Write([]byte("{\"roundComplete\":true}\n"))
				return err
			}
			nextSample = time.Now().Add(samplingInterval)
		}
		// Wait for whichever deadline comes first, never less than 1ms, and
		// leave immediately when the request ends.
		deadline := nextSample
		if interval > 0 {
			deadline = minTime(nextScan, nextSample)
		}
		delay := time.Until(deadline)
		if delay < time.Millisecond {
			delay = time.Millisecond
		}
		timer := time.NewTimer(delay)
		select {
		case <-ctx.Done():
			timer.Stop()
			return nil
		case <-timer.C:
		}
	}
	return nil
}

// errInvalidDiscoveryRule mirrors the plain rule validation error.
var errInvalidDiscoveryRule = errors.New("Invalid OPC UA discovery rule")

// discoveredPoint is one matched rule point with its record identity.
type discoveredPoint struct {
	resource             *sourcestream.NativeResource
	resourceRef          string // original reference for fixed points whose namespace index may move
	resolveMissingSchema func(context.Context) (*sourcestream.NativeResource, error)
	nextSchemaCheck      time.Time
	identity             *pointIdentityResult
	folder               *discoveryFolder
}

type discoveryFolderItem struct {
	ID           string `json:"id"`
	Name         string `json:"name"`
	NamespaceURI string `json:"namespaceUri"`
}

// Share ancestry between siblings so even a deep hierarchy takes linear scan memory.
type discoveryFolder struct {
	nodeID *ua.NodeID
	item   discoveryFolderItem
	parent *discoveryFolder
}

func (f *discoveryFolder) path() []discoveryFolderItem {
	var items []discoveryFolderItem
	for ; f != nil; f = f.parent {
		items = append(items, f.item)
	}
	slices.Reverse(items)
	return items
}

// Rules and interactive browse previews have independent limits.
const maxDiscoveryRuleNodes = sourcestream.MaxDiscoveryRuleNodes

// scanDiscoveryPoints re-reads the namespace array, validates the root
// object and collects the readable points the rule admits.
func scanDiscoveryPoints(ctx context.Context, s session, sourceID int64, rule *sourcestream.OPCUADiscoveryRule, typed bool, valueTypes []ua.TypeID, approved map[string]bool) ([]*discoveredPoint, error) {
	namespaces, err := s.NamespaceArray(ctx)
	if err != nil {
		return nil, failWith(codeProtocolFailed, err)
	}
	folder, err := discoveryRoot(ctx, s, rule, namespaces)
	if err != nil {
		return nil, err
	}
	candidates, err := discoveryCandidates(ctx, s, folder, namespaces, rule)
	if err != nil {
		return nil, err
	}
	// One resolver per scan, so the next scan observes address space changes.
	var resolve typeResolver
	if typed {
		resolve = newTypeResolver(s)
	}
	var points []*discoveredPoint
	for _, candidate := range candidates {
		item, err := describe(ctx, s, candidate.nodeID, namespaces, resolve)
		if err != nil {
			return nil, err
		}
		if !hasModel(item.Models, sourcestream.Publish) || !strings.HasPrefix(item.Name, rule.Prefix) {
			continue
		}
		if typed {
			if !matchesDeclaredPoint(item.Metadata, rule.ValueType) {
				continue
			}
		} else if !matchesScalarPoint(item.Metadata, valueTypes) {
			continue
		}
		identity := pointIdentity(sourceID, item)
		if identity != nil && (approved == nil || approved[identity.key]) {
			points = append(points, &discoveredPoint{resource: item, identity: identity, folder: candidate.folder})
		}
	}
	return points, nil
}

func discoveryRoot(ctx context.Context, s session, rule *sourcestream.OPCUADiscoveryRule, namespaces []string) (*discoveryFolder, error) {
	root, err := parseNodeID(rule.Root)
	if err != nil {
		return nil, failWith(codeProtocolFailed, err)
	}
	ns := slices.Index(namespaces, rule.NamespaceURI)
	if ns < 0 {
		return nil, failWith(codeProtocolFailed, errDiscoveryNamespaceUnavailable)
	}
	id := "ns=" + strconv.Itoa(ns) + ";" + trimNamespaceIndex(nodeIDString(root))
	scoped, err := parseNodeID(id)
	if err != nil {
		return nil, failWith(codeProtocolFailed, err)
	}
	attributes, err := s.Read(ctx,
		&ua.ReadValueID{NodeID: scoped, AttributeID: ua.AttributeIDNodeClass},
		&ua.ReadValueID{NodeID: scoped, AttributeID: ua.AttributeIDDisplayName},
	)
	if err != nil {
		return nil, err
	}
	if len(attributes) != 2 || attributes[0].Status != ua.StatusOK {
		return nil, failWith(codeProtocolFailed, errDiscoveryRootInvalid)
	}
	class, ok := numericOf(attributes[0])
	if !ok || class != int64(ua.NodeClassObject) {
		return nil, failWith(codeProtocolFailed, errDiscoveryRootInvalid)
	}
	name, _ := displayNameOf(attributes[1])
	if name == "" {
		name = id
	}
	return &discoveryFolder{nodeID: scoped, item: discoveryFolderItem{ID: id, Name: name, NamespaceURI: rule.NamespaceURI}}, nil
}

type discoveryCandidate struct {
	nodeID *ua.NodeID
	folder *discoveryFolder
}

// Traverse breadth first so a multiply referenced node keeps its first shortest path.
func discoveryCandidates(ctx context.Context, s session, root *discoveryFolder, namespaces []string, rule *sourcestream.OPCUADiscoveryRule) ([]discoveryCandidate, error) {
	queue := []*discoveryFolder{root}
	seenFolders := map[string]bool{root.item.ID: true}
	seenPoints := map[string]bool{}
	var candidates []discoveryCandidate
	for index := 0; index < len(queue); index++ {
		parent := queue[index]
		err := browseChildren(ctx, s, parent.nodeID, func(ref *ua.ReferenceDescription) error {
			child := referenceNodeID(ref)
			childID := nodeIDString(child)
			childName := childID
			if ref.DisplayName != nil && ref.DisplayName.Text != "" {
				childName = ref.DisplayName.Text
			}
			switch ref.NodeClass {
			case ua.NodeClassObject:
				if !rule.Recursive || seenFolders[childID] {
					return nil
				}
				if len(seenFolders) >= maxDiscoveryRuleNodes {
					return fail(codeDiscoveryRuleLimit)
				}
				ns := int(child.Namespace())
				if ns >= len(namespaces) || namespaces[ns] == "" {
					return failWith(codeProtocolFailed, errDiscoveryNamespaceUnavailable)
				}
				seenFolders[childID] = true
				queue = append(queue, &discoveryFolder{nodeID: child, parent: parent,
					item: discoveryFolderItem{ID: childID, Name: childName, NamespaceURI: namespaces[ns]}})
			case ua.NodeClassVariable:
				if seenPoints[childID] || !strings.HasPrefix(childName, rule.Prefix) {
					return nil
				}
				if len(seenPoints) >= maxDiscoveryRuleNodes {
					return fail(codeDiscoveryRuleLimit)
				}
				seenPoints[childID] = true
				candidates = append(candidates, discoveryCandidate{nodeID: child, folder: parent})
			}
			return nil
		})
		if err != nil {
			return nil, err
		}
	}
	return candidates, nil
}

// errDiscoveryNamespaceUnavailable and errDiscoveryRootInvalid mirror the
// plain scan errors of the Node adapter.
var (
	errDiscoveryNamespaceUnavailable = errors.New("OPC UA discovery namespace unavailable")
	errDiscoveryRootInvalid          = errors.New("Invalid OPC UA discovery root")
)

// matchesDeclaredPoint applies the typed rule filter: a resolved schema is
// required, declared rules accept any of them, and the scalar value types
// narrow the rest.
func matchesDeclaredPoint(metadata map[string]any, valueType string) bool {
	if !hasSampleSchema(metadata) {
		return false
	}
	if valueType == "declared" {
		return true
	}
	if kind, _ := metadata["sampleKind"].(string); kind != "scalar" {
		return false
	}
	if sourcestream.OPCUADiscoveryBuiltinID(valueType) != 0 {
		dataType, _ := metadata["dataType"].(string)
		return strings.TrimPrefix(dataType, "ns=0;") == valueType
	}
	schemaType := sampleSchemaValueType(metadata)
	return schemaType == valueType || (schemaType == "integer" && valueType == "number")
}

// sampleSchemaValueType reads the type of the value member of a resolved
// sample schema.
func sampleSchemaValueType(metadata map[string]any) string {
	schema, ok := metadata["sampleSchema"]
	if !ok {
		return ""
	}
	switch value := schema.(type) {
	case json.RawMessage:
		var parsed struct {
			Properties struct {
				Value struct {
					Type string `json:"type"`
				} `json:"value"`
			} `json:"properties"`
		}
		if json.Unmarshal(value, &parsed) != nil {
			return ""
		}
		return parsed.Properties.Value.Type
	case map[string]any:
		properties, _ := value["properties"].(map[string]any)
		valueField, _ := properties["value"].(map[string]any)
		text, _ := valueField["type"].(string)
		return text
	}
	return ""
}

// matchesScalarPoint applies the untyped rule filter: scalar values of the
// declared built-in types only, exactly valueRank -1.
func matchesScalarPoint(metadata map[string]any, valueTypes []ua.TypeID) bool {
	rank, ok := metadata["valueRank"].(int32)
	if !ok || rank != -1 {
		return false
	}
	dataType, ok := metadata["dataType"].(string)
	if !ok {
		return false
	}
	for _, valueType := range valueTypes {
		if strings.TrimPrefix(dataType, "ns=0;") == "i="+strconv.Itoa(int(valueType)) {
			return true
		}
	}
	return false
}

func isScalarInt64Point(resource *sourcestream.NativeResource) bool {
	dataType, _ := resource.Metadata["dataType"].(string)
	return strings.TrimPrefix(dataType, "ns=0;") == "i=8" && resource.Metadata["valueRank"] == int32(-1)
}

// discoveryBatchSize is the read batch size of the Node adapter.
const discoveryBatchSize = 32

// errSampleTooLarge mirrors the Node adapter's sample size failure.
var errSampleTooLarge = errors.New("OPC UA sample too large")

// encodeDiscoveryEvent renders one sampled point. ok is false for the values
// the Node adapter skipped; err is set where its expression would have
// thrown (a Good value without a variant crashes the type test there).
func encodeDiscoveryEvent(point *discoveredPoint, value *ua.DataValue, typed bool, valueTypes []ua.TypeID, resourceRef string, sampleTime int64) (json.RawMessage, bool, error) {
	if point.resolveMissingSchema != nil || !hasGoodSeverity(value.Status) || (value.Value != nil && hasNonFiniteReading(value.Value.Value(), 0)) {
		return encodeQualityEvent(point, value, typed, resourceRef, sampleTime), true, nil
	}
	if !typed && len(valueTypes) != 0 {
		if value.Value == nil {
			return nil, false, failWith(codeProtocolFailed, errNullDiscoveryValue)
		}
		if !isScalarOfType(value.Value, valueTypes) {
			return nil, false, nil
		}
	}
	if (typed || point.identity != nil) && isScalarInt64Point(point.resource) {
		return encodeQualityEvent(point, value, typed, resourceRef, sampleTime), true, nil
	}
	var extra json.RawMessage
	converted, _ := jsonValue(value.Value).(json.RawMessage)
	metadata := point.resource.Metadata
	if typed {
		sample, ok := declaredSample(point.resource, value.Value)
		if !ok {
			if point.resourceRef != "" {
				// An explicitly selected point keeps the wire value if the
				// server sends a variant incompatible with its declared type.
				return encodeQualityEvent(point, value, typed, resourceRef, sampleTime), true, nil
			}
			return nil, false, nil
		}
		converted = bareSampleValue(metadata, sample.Value)
		extra = sample.Extra
	}
	return discoveryEventLine(point, value, resourceRef, converted, extra, value.Status, "", sampleTime), true, nil
}

// Subscriptions select points by their declaration at scan time. Each change,
// including a failed or incompatible reading, refers to that same point.
func encodeSubscribedDiscoveryEvent(point *discoveredPoint, value *ua.DataValue, typed bool, resourceRef string) json.RawMessage {
	return encodeQualityEvent(point, value, typed, resourceRef, watchSampleTime(value))
}

func encodeQualityEvent(point *discoveredPoint, value *ua.DataValue, typed bool, resourceRef string, sampleTime int64) json.RawMessage {
	status := value.Status
	message := statusDescription(status)
	var converted, extra json.RawMessage
	if (typed || point.identity != nil) && isScalarInt64Point(point.resource) && value.Value != nil {
		if n, ok := value.Value.Value().(int64); ok {
			if _, safe := safeInteger(n); safe {
				converted = strconv.AppendInt(nil, n, 10)
			} else {
				converted = json.RawMessage("null")
				if goodDataValueStatus(status) {
					status = ua.StatusBadOutOfRange | (status & statusCodeInfoMask)
					message = "Int64 exceeds the safe integer range"
				}
			}
		}
	}
	if goodDataValueStatus(status) && value.Value != nil && hasNonFiniteReading(value.Value.Value(), 0) {
		status = ua.StatusBadOutOfRange | (status & statusCodeInfoMask)
		message = "Non-finite numeric value"
		converted = json.RawMessage("null")
	}
	if typed {
		if !goodDataValueStatus(status) {
			if hasSampleSchema(point.resource.Metadata) {
				extra = sampleExtra(point.resource, []byte("{}"))
			}
		} else if point.resolveMissingSchema != nil {
			extra = mustJSON(map[string]any{"sampleSchemaStatus": "unavailable", "sampleSchemaStatusCode": point.resource.Metadata["sampleSchemaStatusCode"]})
		} else if schemaStatus := metadataText(point.resource.Metadata, "sampleSchemaStatus"); schemaStatus != "" {
			extra = mustJSON(map[string]string{"sampleSchemaStatus": schemaStatus})
		} else if sample, ok := declaredSample(point.resource, value.Value); ok {
			converted = bareSampleValue(point.resource.Metadata, sample.Value)
			extra = sample.Extra
		} else {
			extra = json.RawMessage(`{"sampleSchemaStatus":"incompatibleValue"}`)
		}
	}
	if converted == nil {
		converted = jsonValue(value.Value).(json.RawMessage)
	}
	return discoveryEventLine(point, value, resourceRef, converted, extra, status, message, sampleTime)
}

func discoveryEventLine(point *discoveredPoint, value *ua.DataValue, resourceRef string, converted, extra json.RawMessage, status ua.StatusCode, statusMessage string, sampleTime int64) json.RawMessage {
	metadata := point.resource.Metadata
	data := make([]byte, 0, 256)
	data = append(data, '{')
	if point.identity != nil {
		data = append(data, `"recordId":`...)
		data = appendJSONString(data, point.identity.recordID)
		data = append(data, ',')
	}
	data = append(data, `"nodeId":`...)
	data = appendJSONString(data, metadataText(metadata, "nodeId"))
	data = append(data, `,"namespaceUri":`...)
	data = appendWireJSON(data, watchMetadataJSON(metadata, "namespaceUri"))
	data = append(data, `,"sampleTime":`...)
	data = strconv.AppendInt(data, sampleTime, 10)
	data = append(data, `,"value":`...)
	data = append(data, converted...)
	data = append(data, `,"good":`...)
	data = strconv.AppendBool(data, goodDataValueStatus(status))
	data = append(data, `,"statusCode":`...)
	data = appendJSONString(data, statusName(status))
	if status != value.Status {
		data = append(data, `,"sourceStatusCode":`...)
		data = appendJSONString(data, statusName(value.Status))
	}
	if statusMessage != "" {
		data = append(data, `,"statusMessage":`...)
		data = appendJSONString(data, statusMessage)
	}
	data = append(data, `,"sourceTimestamp":`...)
	data = appendWireJSON(data, wireTime(value.SourceTimestamp, value.Has(ua.DataValueSourceTimestamp)))
	data = append(data, `,"serverTimestamp":`...)
	data = appendWireJSON(data, wireTime(value.ServerTimestamp, value.Has(ua.DataValueServerTimestamp)))
	data = append(data, `,"engineeringUnit":`...)
	data = appendWireJSON(data, watchMetadataJSON(metadata, "engineeringUnit"))
	if extra != nil {
		data = append(data, ',')
		data = append(data, sampleExtraFields(extra)...)
	}
	data = append(data, `,"folderPath":`...)
	data = append(data, mustJSON(point.folder.path())...)
	data = append(data, '}')
	event := watchEvent{ResourceRef: resourceRef, Data: json.RawMessage(data), ReceivedAt: time.Now().UnixMilli()}
	return mustJSON(event)
}

// errNullDiscoveryValue names the Good read without a value the Node type
// test cannot survive.
var errNullDiscoveryValue = errors.New("discovery value without a variant")

// isScalarOfType mirrors value.value.arrayType === Scalar &&
// types.includes(value.value.dataType).
func isScalarOfType(value *ua.Variant, valueTypes []ua.TypeID) bool {
	if value.Has(ua.VariantArrayValues) || value.Has(ua.VariantArrayDimensions) {
		return false
	}
	for _, valueType := range valueTypes {
		if value.Type() == valueType {
			return true
		}
	}
	return false
}

func minTime(a, b time.Time) time.Time {
	if a.Before(b) {
		return a
	}
	return b
}

// finishDiscoveryError ends a started stream with the error line the Node
// server wrote from its catch branch, or returns the failure untouched while
// the response head still belongs to the caller.
func finishDiscoveryError(w http.ResponseWriter, headWritten bool, err error) error {
	if !headWritten {
		return err
	}
	return finishWatchError(w, err)
}
