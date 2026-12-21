package opcuaruntime

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"math"

	"backend/internal/domain/sourcestream"
	"backend/internal/streamexec"
	"github.com/gopcua/opcua/ua"
)

// mustJSON encodes v the way JSON.stringify does: no HTML escaping, because
// the response payload is written with an Encoder that disabled it, and Go's
// default would turn <, > and & into \u003c escapes Node never produced.
func mustJSON(v any) json.RawMessage {
	var buf bytes.Buffer
	encoder := json.NewEncoder(&buf)
	encoder.SetEscapeHTML(false)
	if err := encoder.Encode(v); err != nil {
		panic(fmt.Sprintf("opcua: %v", err))
	}
	return json.RawMessage(bytes.TrimRight(buf.Bytes(), "\n"))
}

// Standard reference types the Node adapter addressed by browse name; the
// numeric ids are what its resolveNodeId returned for those names.
const (
	refHierarchicalReferences = 33
	refHasSubtype             = 45
	refHasProperty            = 46
	refHasComponent           = 47
)

const browseResultMask = 63

// typeResolver completes a readable resource with its declared Sample schema.
type typeResolver func(ctx context.Context, resource *sourcestream.NativeResource) error

// describe reports what a node is and what can be done with it. resolve
// completes the resource with its declared Sample schema; nil skips the type
// description entirely, including the ArrayDimensions read.
func describe(ctx context.Context, s session, id *ua.NodeID, namespaces []string, resolve typeResolver) (*sourcestream.NativeResource, error) {
	nodes := []*ua.ReadValueID{
		{NodeID: id, AttributeID: ua.AttributeIDDisplayName},
		{NodeID: id, AttributeID: ua.AttributeIDNodeClass},
		{NodeID: id, AttributeID: ua.AttributeIDUserAccessLevel},
		{NodeID: id, AttributeID: ua.AttributeIDDataType},
		{NodeID: id, AttributeID: ua.AttributeIDValueRank},
	}
	if resolve != nil {
		nodes = append(nodes, &ua.ReadValueID{NodeID: id, AttributeID: ua.AttributeIDArrayDimensions})
	}
	values, err := s.Read(ctx, nodes...)
	if err != nil {
		return nil, err
	}
	if len(values) < len(nodes) {
		return nil, fmt.Errorf("opcua: short read response for %s", nodeIDString(id))
	}
	name, nodeClass, access, dataType, valueRank := values[0], values[1], values[2], values[3], values[4]
	var dimensions *ua.DataValue
	if resolve != nil {
		dimensions = values[5]
	}
	for _, value := range []*ua.DataValue{name, nodeClass} {
		if err := statusFailure(value.Status); err != nil {
			return nil, err
		}
	}
	// A null NodeClass value contributes null to the metadata and matches no
	// class, the way the strict comparisons of the Node adapter skipped it.
	class := ua.NodeClass(0)
	nodeClassJSON := any(nil)
	if nodeClass.Value != nil && nodeClass.Value.Value() != nil {
		numeric, ok := numericOf(nodeClass)
		if !ok {
			return nil, fmt.Errorf("opcua: non-numeric NodeClass for %s", nodeIDString(id))
		}
		class = ua.NodeClass(numeric)
		nodeClassJSON = int32(numeric)
	}
	models := []sourcestream.AccessModel{}
	if class == ua.NodeClassVariable && access.Status == ua.StatusOK {
		level, _ := numericOf(access)
		if level&1 != 0 {
			models = append(models, sourcestream.Publish, sourcestream.RequestReply)
		}
		if level&2 != 0 {
			models = append(models, sourcestream.Subscribe)
		}
	} else if class == ua.NodeClassMethod {
		models = append(models, sourcestream.RequestReply, sourcestream.Subscribe)
	}
	engineeringUnit := json.RawMessage("null")
	if class == ua.NodeClassVariable {
		unit, err := engineeringUnitOf(ctx, s, id)
		if err != nil {
			return nil, err
		}
		if unit != nil {
			engineeringUnit = unit
		}
	}
	// The Node adapter read name.value.value.text while building the result,
	// after the unit lookup, so a missing DisplayName value fails only here,
	// the way its null dereference did.
	idText := nodeIDString(id)
	displayName, ok := displayNameOf(name)
	if !ok {
		return nil, fmt.Errorf("opcua: DisplayName of %s carries no value", idText)
	}
	if displayName == "" {
		displayName = idText
	}
	namespaceUri := any(nil)
	if ns := int(id.Namespace()); ns < len(namespaces) && namespaces[ns] != "" {
		namespaceUri = namespaces[ns]
	}
	dataTypeText, err := dataTypeIDText(dataType)
	if err != nil {
		return nil, err
	}
	metadata := map[string]any{
		"nodeId":          idText,
		"namespaceUri":    namespaceUri,
		"nodeClass":       nodeClassJSON,
		"browsable":       class == ua.NodeClassObject,
		"dataType":        dataTypeText,
		"valueRank":       valueRankOf(valueRank),
		"engineeringUnit": engineeringUnit,
	}
	resource := &sourcestream.NativeResource{
		ID:       "opcua:" + idText,
		Name:     displayName,
		Models:   models,
		Metadata: metadata,
	}
	if resolve != nil && hasModel(models, sourcestream.Publish) {
		if dims := arrayDimensionsOf(dimensions); dims != nil {
			metadata["arrayDimensions"] = dims
		}
		if err := resolve(ctx, resource); err != nil {
			return nil, err
		}
	}
	return resource, nil
}

// discover browses one level below parent, following the whole result.
func discover(ctx context.Context, s session, parent string, resolve typeResolver) ([]sourcestream.NativeResource, error) {
	namespaces, err := s.NamespaceArray(ctx)
	if err != nil {
		return nil, err
	}
	ref := trimResourcePrefix(parent)
	if ref == "" {
		ref = "i=85"
	}
	root, err := parseNodeID(ref)
	if err != nil {
		return nil, failWith(codeProtocolFailed, err)
	}
	items := []sourcestream.NativeResource{}
	responseBytes := len("{\"data\":[]}\n")
	err = browseChildren(ctx, s, root, func(ref *ua.ReferenceDescription) error {
		if err := ctx.Err(); err != nil {
			return err
		}
		resource, err := describe(ctx, s, referenceNodeID(ref), namespaces, resolve)
		if err != nil {
			return err
		}
		responseBytes += len(mustJSON(resource))
		if len(items) > 0 {
			responseBytes++ // comma between resources
		}
		if responseBytes > streamexec.MaxExchangeBytes {
			return fail(codeFolderPreviewLimit)
		}
		items = append(items, *resource)
		return nil
	})
	if err != nil {
		return nil, err
	}
	return items, nil
}

// browseChildren follows all continuation pages for local hierarchical references.
func browseChildren(ctx context.Context, s session, parent *ua.NodeID, visit func(*ua.ReferenceDescription) error) error {
	return browseChildPages(ctx, s, parent, func(refs []*ua.ReferenceDescription) error {
		for _, ref := range refs {
			if err := visit(ref); err != nil {
				return err
			}
		}
		return nil
	})
}

func browseChildPages(ctx context.Context, s session, parent *ua.NodeID, visit func([]*ua.ReferenceDescription) error) error {
	page, err := s.Browse(ctx, &ua.BrowseDescription{
		NodeID:          parent,
		BrowseDirection: ua.BrowseDirectionForward,
		ReferenceTypeID: ua.NewNumericNodeID(0, refHierarchicalReferences),
		IncludeSubtypes: true,
		ResultMask:      browseResultMask,
	})
	for err == nil {
		err = statusFailure(page.StatusCode)
		if err == nil {
			local := make([]*ua.ReferenceDescription, 0, len(page.References))
			for _, ref := range page.References {
				if !externalReference(ref) && referenceNodeID(ref) != nil {
					local = append(local, ref)
				}
			}
			err = visit(local)
		}
		if len(page.ContinuationPoint) == 0 {
			break
		}
		if err != nil {
			releaseCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), requestTimeout)
			_, _ = s.BrowseNext(releaseCtx, page.ContinuationPoint, true)
			cancel()
			break
		}
		page, err = s.BrowseNext(ctx, page.ContinuationPoint, false)
	}
	return err
}

// trimResourcePrefix removes the opcua: scheme of stored references, the way
// the Node adapter's /^opcua:/ replacement did.
func trimResourcePrefix(ref string) string {
	if len(ref) >= 6 && ref[:6] == "opcua:" {
		return ref[6:]
	}
	return ref
}

// externalReference reports a reference pointing at another server or spelled
// with a namespace URI; both are unreachable through this session. A missing
// target cannot be described either.
func externalReference(reference *ua.ReferenceDescription) bool {
	if reference == nil || reference.NodeID == nil {
		return true
	}
	return reference.NodeID.ServerIndex != 0 || reference.NodeID.NamespaceURI != ""
}

func referenceNodeID(reference *ua.ReferenceDescription) *ua.NodeID {
	if reference == nil || reference.NodeID == nil {
		return nil
	}
	return reference.NodeID.NodeID
}

func hasModel(models []sourcestream.AccessModel, want sourcestream.AccessModel) bool {
	for _, model := range models {
		if model == want {
			return true
		}
	}
	return false
}

// numericOf coerces a variant value the way JavaScript's numeric coercion did
// before bitwise access: fractional values truncate, a missing value behaves
// like null (0), and anything non-numeric is rejected.
func numericOf(value *ua.DataValue) (int64, bool) {
	if value == nil || value.Value == nil {
		return 0, true
	}
	switch number := value.Value.Value().(type) {
	case int8:
		return int64(number), true
	case uint8:
		return int64(number), true
	case int16:
		return int64(number), true
	case uint16:
		return int64(number), true
	case int32:
		return int64(number), true
	case uint32:
		return int64(number), true
	case int64:
		return number, true
	case uint64:
		return int64(number), true
	case float32:
		return int64(number), true
	case float64:
		if math.IsNaN(float64(number)) || math.IsInf(float64(number), 0) {
			return 0, false
		}
		return int64(number), true
	}
	return 0, false
}

// displayNameOf unwraps a DisplayName value. A missing value reports false,
// because the Node adapter crashed on name.value.value.text then; any other
// shape has no .text and fell back to the node id there.
func displayNameOf(value *ua.DataValue) (string, bool) {
	if value == nil || value.Value == nil {
		return "", false
	}
	switch text := value.Value.Value().(type) {
	case nil:
		return "", false
	case *ua.LocalizedText:
		if text == nil {
			return "", true
		}
		return text.Text, true
	}
	return "", true
}

// dataTypeIDText spells a DataType attribute value the way node-opcua's
// toString did. A Good status with no value crashes there and errors here.
func dataTypeIDText(value *ua.DataValue) (any, error) {
	if value.Status != ua.StatusOK {
		return nil, nil
	}
	id, ok := variantValue(value).(*ua.NodeID)
	if !ok || id == nil {
		return nil, fmt.Errorf("opcua: DataType attribute carries no NodeID value")
	}
	return nodeIDString(id), nil
}

// valueRankOf reports the ValueRank number, or null for a failed read or a
// null value, which stringify passed through untouched.
func valueRankOf(value *ua.DataValue) any {
	if value.Status != ua.StatusOK || value.Value == nil || value.Value.Value() == nil {
		return nil
	}
	rank, ok := numericOf(value)
	if !ok || rank < math.MinInt32 || rank > math.MaxInt32 {
		return nil
	}
	return int32(rank)
}

// arrayDimensionsOf mirrors Array.from(dimensions.value.value): a null or
// failed read contributes nothing, a scalar yields an empty array.
func arrayDimensionsOf(value *ua.DataValue) []uint32 {
	if value == nil || value.Value == nil || value.Status != ua.StatusOK {
		return nil
	}
	switch dims := value.Value.Value().(type) {
	case []uint32:
		return dims
	case uint32:
		return []uint32{}
	}
	return nil
}

// engineeringUnitOf browses a variable's HasProperty properties for its
// engineering unit: the standard EngineeringUnits declaration wins over a
// vendor Unit label.
func engineeringUnitOf(ctx context.Context, s session, id *ua.NodeID) (json.RawMessage, error) {
	properties, err := s.Browse(ctx, &ua.BrowseDescription{
		NodeID:          id,
		BrowseDirection: ua.BrowseDirectionForward,
		ReferenceTypeID: ua.NewNumericNodeID(0, refHasProperty),
		IncludeSubtypes: true,
		ResultMask:      browseResultMask,
	})
	if err != nil {
		return nil, err
	}
	if err := statusFailure(properties.StatusCode); err != nil {
		return nil, err
	}
	if len(properties.ContinuationPoint) > 0 {
		if _, err := s.BrowseNext(ctx, properties.ContinuationPoint, true); err != nil {
			return nil, err
		}
		return nil, fail(codeDiscoveryLimit)
	}
	var standard, vendor *ua.ReferenceDescription
	for _, reference := range properties.References {
		if externalReference(reference) {
			continue
		}
		switch browseNameOf(reference) {
		case "EngineeringUnits":
			if standard == nil {
				standard = reference
			}
		case "Unit":
			if vendor == nil {
				vendor = reference
			}
		}
	}
	unit := standard
	if unit == nil {
		unit = vendor
	}
	if unit == nil {
		return nil, nil
	}
	info, err := s.Read(ctx, &ua.ReadValueID{NodeID: referenceNodeID(unit), AttributeID: ua.AttributeIDValue})
	if err != nil {
		return nil, err
	}
	if len(info) == 0 || info[0].Status != ua.StatusOK || !jsTruthy(variantValue(info[0])) {
		return nil, nil
	}
	if standard != nil {
		return standardUnitJSON(info[0]), nil
	}
	return vendorUnitJSON(info[0], nodeIDString(referenceNodeID(unit))), nil
}

func browseNameOf(reference *ua.ReferenceDescription) string {
	if reference == nil || reference.BrowseName == nil {
		return ""
	}
	return reference.BrowseName.Name
}

func variantValue(value *ua.DataValue) any {
	if value == nil || value.Value == nil {
		return nil
	}
	return value.Value.Value()
}

// jsTruthy mirrors JavaScript's truthiness for a decoded variant value: the
// integer families coerce to numbers, a decoded 64-bit integer is a JS array
// object and therefore always truthy, and a decoded Buffer, Date or structure
// is an object and truthy as well.
func jsTruthy(v any) bool {
	switch value := v.(type) {
	case nil:
		return false
	case bool:
		return value
	case string:
		return value != ""
	case float32:
		return !math.IsNaN(float64(value)) && value != 0
	case float64:
		return !math.IsNaN(value) && value != 0
	case int8:
		return value != 0
	case byte:
		return value != 0
	case int16:
		return value != 0
	case uint16:
		return value != 0
	case int32:
		return value != 0
	case uint32:
		return value != 0
	case ua.StatusCode:
		return value != 0
	}
	return true
}

// standardUnitJSON renders a declared EUInformation the way the Node adapter
// did: unitId and namespaceUri come from the structure and disappear entirely
// when the property held something else, symbol and description degrade to
// null.
func standardUnitJSON(value *ua.DataValue) json.RawMessage {
	var unitID, namespaceURI json.RawMessage
	symbol := json.RawMessage("null")
	description := json.RawMessage("null")
	if extension, ok := variantValue(value).(*ua.ExtensionObject); ok && extension != nil {
		if unit, ok := extension.Value.(*ua.EUInformation); ok && unit != nil {
			unitID = mustJSON(unit.UnitID)
			namespaceURI = mustJSON(unit.NamespaceURI)
			symbol = localizedTextField(unit.DisplayName)
			description = localizedTextField(unit.Description)
		}
	}
	var out bytes.Buffer
	out.WriteByte('{')
	if unitID != nil {
		out.WriteString(`"unitId":`)
		out.Write(unitID)
	}
	if namespaceURI != nil {
		if unitID != nil {
			out.WriteByte(',')
		}
		out.WriteString(`"namespaceUri":`)
		out.Write(namespaceURI)
	}
	if unitID != nil || namespaceURI != nil {
		out.WriteByte(',')
	}
	out.WriteString(`"symbol":`)
	out.Write(symbol)
	out.WriteString(`,"description":`)
	out.Write(description)
	out.WriteByte('}')
	return json.RawMessage(out.Bytes())
}

// localizedTextField spells displayName.text || null of a LocalizedText.
func localizedTextField(text *ua.LocalizedText) json.RawMessage {
	if text == nil || text.Text == "" {
		return json.RawMessage("null")
	}
	return json.RawMessage(appendJSONString(nil, text.Text))
}

// vendorUnitJSON renders an accepted vendor Unit label, or nil for a label
// the Node adapter rejected. The label is an explicit symbol, never a
// standard unit identity, so unitId and namespaceUri stay null and the source
// property is recorded.
func vendorUnitJSON(value *ua.DataValue, sourceNodeID string) json.RawMessage {
	var text any
	if value.Value != nil {
		switch {
		case value.Value.Type() == ua.TypeIDString:
			text, _ = value.Value.Value().(string)
		case value.Value.Type() == ua.TypeIDLocalizedText:
			if localized, ok := value.Value.Value().(*ua.LocalizedText); ok && localized != nil {
				text = localized.Text
			}
		}
	}
	label, ok := text.(string)
	if !ok || utf16Length(label) > 256 || jsTrim(label) == "" || hasControlChar(label) {
		return nil
	}
	var out bytes.Buffer
	out.WriteString(`{"unitId":null,"namespaceUri":null,"symbol":`)
	out.Write(appendJSONString(nil, jsTrim(label)))
	out.WriteString(`,"description":null,"sourceProperty":"Unit","sourceNodeId":`)
	out.Write(appendJSONString(nil, sourceNodeID))
	out.WriteByte('}')
	return json.RawMessage(out.Bytes())
}

// utf16Length counts UTF-16 code units, the length JavaScript's .length
// reported for the label.
func utf16Length(text string) int {
	units := 0
	for _, r := range text {
		if r > 0xffff {
			units += 2
		} else {
			units++
		}
	}
	return units
}

// hasControlChar reports C0 controls and DEL, the characters the Node
// adapter's control-character test rejected in a vendor label.
func hasControlChar(text string) bool {
	for i := 0; i < len(text); i++ {
		if text[i] <= 0x1f || text[i] == 0x7f {
			return true
		}
	}
	return false
}

// jsTrim trims like ECMAScript String.prototype.trim, whose whitespace set is
// wider than Go's strings.TrimSpace.
func jsTrim(text string) string {
	runes := []rune(text)
	start := 0
	for start < len(runes) && isJSWhitespace(runes[start]) {
		start++
	}
	end := len(runes)
	for end > start && isJSWhitespace(runes[end-1]) {
		end--
	}
	return string(runes[start:end])
}

func isJSWhitespace(r rune) bool {
	switch r {
	case '\t', '\n', '\v', '\f', '\r', ' ', 0xa0, 0x1680, 0x2028, 0x2029, 0x202f, 0x205f, 0x3000, 0xfeff:
		return true
	}
	return r >= 0x2000 && r <= 0x200a
}
