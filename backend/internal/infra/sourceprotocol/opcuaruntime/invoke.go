package opcuaruntime

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"math"
	"math/big"
	"strconv"
	"time"

	"backend/internal/domain/sourcestream"
	"github.com/gopcua/opcua/ua"
)

// referenceTypeResultMask is makeResultMask("ReferenceType") of the supertype
// browse; the node id itself is returned whatever the mask asks for.
const referenceTypeResultMask = 1

// maxCallArguments is the input argument count the Node adapter allowed.
const maxCallArguments = 64

// statusDescriptions maps every StatusCode base value of the node-opcua table
// to the description its StatusCode carries. The description is the status
// message Backend stores beside the status name. An unknown base code reports
// Bad's description, the way node-opcua's code lookup fell back, and the info
// bits never change it.
var statusDescriptions = map[ua.StatusCode]string{
	0x00000000: "The operation succeeded.",
	0x40000000: "The operation was uncertain.",
	0x80000000: "The operation failed.",
	0x80010000: "An unexpected error occurred.",
	0x80020000: "An internal error occurred as a result of a programming or configuration error.",
	0x80030000: "Not enough memory to complete the operation.",
	0x80040000: "An operating system resource is not available.",
	0x80050000: "A low level communication error occurred.",
	0x80060000: "Encoding halted because of invalid data in the objects being serialized.",
	0x80070000: "Decoding halted because of invalid data in the stream.",
	0x80080000: "The message encoding/decoding limits imposed by the stack have been exceeded.",
	0x80B80000: "The request message size exceeds limits set by the server.",
	0x80B90000: "The response message size exceeds limits set by the client or server.",
	0x80090000: "An unrecognized response was received from the server.",
	0x800A0000: "The operation timed out.",
	0x800B0000: "The server does not support the requested service.",
	0x800C0000: "The operation was cancelled because the application is shutting down.",
	0x800D0000: "The operation could not complete because the client is not connected to the server.",
	0x800E0000: "The server has stopped and cannot process any requests.",
	0x800F0000: "No processing could be done because there was nothing to do.",
	0x80100000: "The request could not be processed because it specified too many operations.",
	0x80DB0000: "The request could not be processed because there are too many monitored items in the subscription.",
	0x80110000: "The extension object cannot be (de)serialized because the data type id is not recognized.",
	0x80120000: "The certificate provided as a parameter is not valid.",
	0x80130000: "An error occurred verifying security.",
	0x81140000: "The certificate does not meet the requirements of the security policy.",
	0x80140000: "The certificate has expired or is not yet valid.",
	0x80150000: "An issuer certificate has expired or is not yet valid.",
	0x80160000: "The HostName used to connect to a server does not match a HostName in the certificate.",
	0x80170000: "The URI specified in the ApplicationDescription does not match the URI in the certificate.",
	0x80180000: "The certificate may not be used for the requested operation.",
	0x80190000: "The issuer certificate may not be used for the requested operation.",
	0x801A0000: "The certificate is not trusted.",
	0x801B0000: "It was not possible to determine if the certificate has been revoked.",
	0x801C0000: "It was not possible to determine if the issuer certificate has been revoked.",
	0x801D0000: "The certificate has been revoked.",
	0x801E0000: "The issuer certificate has been revoked.",
	0x810D0000: "The certificate chain is incomplete.",
	0x801F0000: "User does not have permission to perform the requested operation.",
	0x80200000: "The user identity token is not valid.",
	0x80210000: "The user identity token is valid but the server has rejected it.",
	0x80220000: "The specified secure channel is no longer valid.",
	0x80230000: "The timestamp is outside the range allowed by the server.",
	0x80240000: "The nonce does appear to be not a random value or it is not the correct length.",
	0x80250000: "The session id is not valid.",
	0x80260000: "The session was closed by the client.",
	0x80270000: "The session cannot be used because ActivateSession has not been called.",
	0x80280000: "The subscription id is not valid.",
	0x802A0000: "The header for the request is missing or invalid.",
	0x802B0000: "The timestamps to return parameter is invalid.",
	0x802C0000: "The request was cancelled by the client.",
	0x80E50000: "Too many arguments were provided.",
	0x810E0000: "The server requires a license to operate in general or to perform a service or operation, but existing license is expired.",
	0x810F0000: "The server has limits on number of allowed operations / objects, based on installed licenses, and these limits where exceeded.",
	0x81100000: "The server does not have a license which is required to operate in general or to perform a service or operation.",
	0x80EE0000: "The Server does not have the resources to process the request at this time.",
	0x00EF0000: "The log-on for the user succeeded but the user is required to change the password.",
	0x002D0000: "The subscription was transferred to another session.",
	0x002E0000: "The processing will complete asynchronously.",
	0x002F0000: "Sampling has slowed down due to resource limitations.",
	0x00300000: "The value written was accepted but was clamped.",
	0x80310000: "Communication with the data source is defined, but not established, and there is no last known value available.",
	0x80320000: "Waiting for the server to obtain values from the underlying data source.",
	0x80330000: "The syntax the node id is not valid or refers to a node that is not valid for the operation.",
	0x80340000: "The node id refers to a node that does not exist in the server address space.",
	0x80350000: "The attribute is not supported for the specified Node.",
	0x80360000: "The syntax of the index range parameter is invalid.",
	0x80370000: "No data exists within the range of indexes specified.",
	0x80EA0000: "The written data does not match the IndexRange specified.",
	0x80380000: "The data encoding is invalid.",
	0x80390000: "The server does not support the requested data encoding for the node.",
	0x803A0000: "The access level does not allow reading or subscribing to the Node.",
	0x803B0000: "The access level does not allow writing to the Node.",
	0x803C0000: "The value was out of range.",
	0x40F20000: "The value is over the allowed range.",
	0x40F30000: "The value is under the allowed range.",
	0x803D0000: "The requested operation is not supported.",
	0x803E0000: "A requested item was not found or a search operation ended without success.",
	0x803F0000: "The object cannot be used because it has been deleted.",
	0x80400000: "Requested operation is not implemented.",
	0x80410000: "The monitoring mode is invalid.",
	0x80420000: "The monitoring item id does not refer to a valid monitored item.",
	0x80430000: "The monitored item filter parameter is not valid.",
	0x80440000: "The server does not support the requested monitored item filter.",
	0x80450000: "A monitoring filter cannot be used in combination with the attribute specified.",
	0x80460000: "A mandatory structured parameter was missing or null.",
	0x80470000: "The event filter is not valid.",
	0x80480000: "The content filter is not valid.",
	0x80C10000: "An unrecognized operator was provided in a filter.",
	0x80C20000: "A valid operator was provided, but the server does not provide support for this filter operator.",
	0x80C30000: "The number of operands provided for the filter operator was less then expected for the operand provided.",
	0x80490000: "The operand used in a content filter is not valid.",
	0x80C40000: "The referenced element is not a valid element in the content filter.",
	0x80C50000: "The referenced literal is not a valid value.",
	0x804A0000: "The continuation point provide is longer valid.",
	0x804B0000: "The operation could not be processed because all continuation points have been allocated.",
	0x804C0000: "The reference type id does not refer to a valid reference type node.",
	0x804D0000: "The browse direction is not valid.",
	0x804E0000: "The node is not part of the view.",
	0x81120000: "The number was not accepted because of a numeric overflow.",
	0x80ED0000: "The locale in the requested write operation is not supported.",
	0x80F00000: "The variable has no default value and no initial value.",
	0x804F0000: "The ServerUri is not a valid URI.",
	0x80500000: "No ServerName was specified.",
	0x80510000: "No DiscoveryUrl was specified.",
	0x80520000: "The semaphore file specified by the client is not valid.",
	0x80530000: "The security token request type is not valid.",
	0x80540000: "The security mode does not meet the requirements set by the server.",
	0x80550000: "The security policy does not meet the requirements set by the server.",
	0x80560000: "The server has reached its maximum number of sessions.",
	0x80570000: "The user token signature is missing or invalid.",
	0x80580000: "The signature generated with the client certificate is missing or invalid.",
	0x80590000: "The client did not provide at least one software certificate that is valid and meets the profile requirements for the server.",
	0x80C60000: "The server does not support changing the user identity assigned to the session.",
	0x805A0000: "The request was cancelled by the client with the Cancel service.",
	0x805B0000: "The parent node id does not to refer to a valid node.",
	0x805C0000: "The reference could not be created because it violates constraints imposed by the data model.",
	0x805D0000: "The requested node id was reject because it was either invalid or server does not allow node ids to be specified by the client.",
	0x805E0000: "The requested node id is already used by another node.",
	0x805F0000: "The node class is not valid.",
	0x80600000: "The browse name is invalid.",
	0x80610000: "The browse name is not unique among nodes that share the same relationship with the parent.",
	0x80620000: "The node attributes are not valid for the node class.",
	0x80630000: "The type definition node id does not reference an appropriate type node.",
	0x80640000: "The source node id does not reference a valid node.",
	0x80650000: "The target node id does not reference a valid node.",
	0x80660000: "The reference type between the nodes is already defined.",
	0x80670000: "The server does not allow this type of self reference on this node.",
	0x80680000: "The reference type is not valid for a reference to a remote server.",
	0x80690000: "The server will not allow the node to be deleted.",
	0x40BC0000: "The server was not able to delete all target references.",
	0x806A0000: "The server index is not valid.",
	0x806B0000: "The view id does not refer to a valid view node.",
	0x80C90000: "The view timestamp is not available or not supported.",
	0x80CA0000: "The view parameters are not consistent with each other.",
	0x80CB0000: "The view version is not available or not supported.",
	0x40C00000: "The list of references may not be complete because the underlying system is not available.",
	0x00BA0000: "The server should have followed a reference to a node in a remote server but did not. The result set may be incomplete.",
	0x80C80000: "The provided Nodeid was not a type definition nodeid.",
	0x406C0000: "One of the references to follow in the relative path references to a node in the address space in another server.",
	0x806D0000: "The requested operation has too many matches to return.",
	0x806E0000: "The requested operation requires too many resources in the server.",
	0x806F0000: "The requested operation has no match to return.",
	0x80700000: "The max age parameter is invalid.",
	0x80E60000: "The operation is not permitted over the current secure channel.",
	0x80710000: "The history details parameter is not valid.",
	0x80720000: "The server does not support the requested operation.",
	0x80BD0000: "The defined timestamp to return was invalid.",
	0x80730000: "The server does not support writing the combination of value, status and timestamps provided.",
	0x80740000: "The value supplied for the attribute is not of the same type as the attribute's value.",
	0x80750000: "The method id does not refer to a method for the specified object.",
	0x80760000: "The client did not specify all of the input arguments for the method.",
	0x81110000: "The executable attribute does not allow the execution of the method.",
	0x80770000: "The server has reached its maximum number of subscriptions.",
	0x80780000: "The server has reached the maximum number of queued publish requests.",
	0x80790000: "There is no subscription available for this session.",
	0x807A0000: "The sequence number is unknown to the server.",
	0x00DF0000: "The Server does not support retransmission queue and acknowledgement of sequence numbers is not available.",
	0x807B0000: "The requested notification message is no longer available.",
	0x807C0000: "The client of the current session does not support one or more Profiles that are necessary for the subscription.",
	0x80BF0000: "The sub-state machine is not currently active.",
	0x81150000: "An equivalent rule already exists.",
	0x807D0000: "The server cannot process the request because it is too busy.",
	0x807E0000: "The type of the message specified in the header invalid.",
	0x807F0000: "The SecureChannelId and/or TokenId are not currently in use.",
	0x80800000: "The size of the message chunk specified in the header is too large.",
	0x80810000: "There are not enough resources to process the request.",
	0x80820000: "An internal error occurred.",
	0x80830000: "The server does not recognize the QueryString specified.",
	0x80840000: "The request could not be sent because of a network interruption.",
	0x80850000: "Timeout occurred while processing the request.",
	0x80860000: "The secure channel has been closed.",
	0x80870000: "The token has expired or is not recognized.",
	0x80880000: "The sequence number is not valid.",
	0x80BE0000: "The applications do not have compatible protocol versions.",
	0x80890000: "There is a problem with the configuration that affects the usefulness of the value.",
	0x808A0000: "The variable should receive its value from another variable, but has never been configured to do so.",
	0x808B0000: "There has been a failure in the device/data source that generates the value that has affected the value.",
	0x808C0000: "There has been a failure in the sensor from which the value is derived by the device/data source.",
	0x808D0000: "The source of the data is not operational.",
	0x808E0000: "The deadband filter is not valid.",
	0x408F0000: "Communication to the data source has failed. The variable value is the last value that had a good quality.",
	0x40900000: "Whatever was updating this value has stopped doing so.",
	0x40910000: "The value is an operational value that was manually overwritten.",
	0x40920000: "The value is an initial value for a variable that normally receives its value from another variable.",
	0x40930000: "The value is at one of the sensor limits.",
	0x40940000: "The value is outside of the range of values defined for this parameter.",
	0x40950000: "The data value is derived from multiple sources and has less than the required number of Good sources.",
	0x00960000: "The value has been overridden.",
	0x00EB0000: "The value is derived from multiple sources and has the required number of Good sources, but less than the full number of Good sources.",
	0x80970000: "This Condition refresh failed, a Condition refresh operation is already in progress.",
	0x80980000: "This condition has already been disabled.",
	0x80CC0000: "This condition has already been enabled.",
	0x80990000: "Property not available, this condition is disabled.",
	0x809A0000: "The specified event id is not recognized.",
	0x80BB0000: "The event cannot be acknowledged.",
	0x80CD0000: "The dialog condition is not active.",
	0x80CE0000: "The response is not valid for the dialog.",
	0x80CF0000: "The condition branch has already been acknowledged.",
	0x80D00000: "The condition branch has already been confirmed.",
	0x80D10000: "The condition has already been shelved.",
	0x80D20000: "The condition is not currently shelved.",
	0x80D30000: "The shelving time not within an acceptable range.",
	0x809B0000: "No data exists for the requested time range or event filter.",
	0x80D70000: "No data found to provide upper or lower bound value.",
	0x80D80000: "The server cannot retrieve a bound for the variable.",
	0x809D0000: "Data is missing due to collection started/stopped/lost.",
	0x809E0000: "Expected data is unavailable for the requested time range due to an un-mounted volume, an off-line archive or tape, or similar reason for temporary unavailability.",
	0x809F0000: "The data or event was not successfully inserted because a matching entry exists.",
	0x80A00000: "The data or event was not successfully updated because no matching entry exists.",
	0x80A10000: "The Client requested history using a TimestampsToReturn the Server does not support.",
	0x00A20000: "The data or event was successfully inserted into the historical database.",
	0x00A30000: "The data or event field was successfully replaced in the historical database.",
	0x40A40000: "The aggregate value is derived from multiple values and has less than the required number of Good values.",
	0x00A50000: "No data exists for the requested time range or event filter.",
	0x00A60000: "More data is available in the time range beyond the number of values requested.",
	0x80D40000: "The requested number of Aggregates does not match the requested number of NodeIds.",
	0x80D50000: "The requested Aggregate is not support by the server.",
	0x80D60000: "The aggregate value could not be derived due to invalid data inputs.",
	0x80DA0000: "The aggregate configuration is not valid for specified node.",
	0x00D90000: "The request specifies fields which are not valid for the EventType or cannot be saved by the historian.",
	0x80E40000: "The request was rejected by the server because it did not meet the criteria set by the server.",
	0x81130000: "The request has not been processed by the server yet.",
	0x80E80000: "The operation is not allowed because a transaction is in progress.",
	0x80F10000: "The operation failed and all changes which were part of the transaction are rolled back.",
	0x811F0000: "The device identity needs a ticket before it can be accepted.",
	0x81200000: "The device identity needs a ticket before it can be accepted.",
	0x80E90000: "The requested operation is not allowed, because the Node is locked by a different application.",
	0x80EC0000: "The requested operation is not allowed, because the Node is not locked by the application.",
	0x00DC0000: "The value does not come from the real source and has been edited by the server.",
	0x00DD0000: "There was an error in execution of these post-actions.",
	0x40DE0000: "The related EngineeringUnit has been changed but the Variable Value is still provided based on the previous unit.",
	0x00E00000: "A dependent value has been changed but the change has not been applied to the device.",
	0x80E10000: "The related EngineeringUnit has been changed but this change has not been applied to the device. The Variable Value is still dependent on the previous unit but its status is currently Bad.",
	0x40E20000: "A dependent value has been changed but the change has not been applied to the device. The quality of the dominant variable is uncertain.",
	0x80E30000: "A dependent value has been changed but the change has not been applied to the device. The quality of the dominant variable is Bad.",
	0x01160000: "It is delivered with a dominant Variable value when a dependent Variable has changed but the change has not been applied.",
	0x01170000: "It is delivered with a dependent Variable value when a dominant Variable has changed but the change has not been applied.",
	0x01180000: "It is delivered with a dependent Variable value when a dominant or dependent Variable has changed but change has not been applied.",
	0x81190000: "It is delivered with a Variable value when Variable has changed but the value is not legal.",
	0x811A0000: "It is delivered with a Variable value when a source Variable has changed but the value is not legal.",
	0x811B0000: "It is delivered with a dependent Variable value when a dominant Variable has changed and the value is not legal.",
	0x811C0000: "It is delivered with a dependent Variable value when a dominant Variable has changed, the value is not legal and the change has not been applied.",
	0x811D0000: "It is delivered with a dependent Variable value when a dominant or dependent Variable has changed and the value is not legal.",
	0x811E0000: "It is delivered with a dependent Variable value when a dominant or dependent Variable has changed, the value is not legal and the change has not been applied.",
	0x00A70000: "The communication layer has raised an event.",
	0x00A80000: "The system is shutting down.",
	0x00A90000: "The operation is not finished and needs to be called again.",
	0x00AA0000: "A non-critical timeout occurred.",
	0x80AB0000: "One or more arguments are invalid.",
	0x80AC0000: "Could not establish a network connection to remote server.",
	0x80AD0000: "The server has disconnected from the client.",
	0x80AE0000: "The network connection has been closed.",
	0x80AF0000: "The operation cannot be completed because the object is closed, uninitialized or in some other invalid state.",
	0x80B00000: "Cannot move beyond end of the stream.",
	0x80B10000: "No data is currently available for reading from a non-blocking stream.",
	0x80B20000: "The asynchronous operation is waiting for a response.",
	0x80B30000: "The asynchronous operation was abandoned by the caller.",
	0x80B40000: "The stream did not return all data requested (possibly because it is a non-blocking stream).",
	0x80B50000: "Non blocking behaviour is required and the operation would block.",
	0x80B60000: "A value had an invalid syntax.",
	0x80B70000: "The operation could not be finished because all available connections are in use.",
	0x42080000: "The value may not be accurate because the transducer is in manual mode.",
	0x42090000: "The value is simulated.",
	0x420A0000: "The value may not be accurate due to a sensor calibration fault.",
	0x420F0000: "The value may not be accurate due to a configuration issue.",
	0x04010000: "The value source supports cascade handshaking and the value has been Initialized based on an initialization request from a cascade secondary.",
	0x04020000: "The value source supports cascade handshaking and is requesting initialization of a cascade primary.",
	0x04030000: "The value source supports cascade handshaking, however, the source's current state does not allow for cascade.",
	0x04040000: "The value source supports cascade handshaking, however, the source has not selected the corresponding cascade primary for use.",
	0x04070000: "There is a fault state condition active in the value source.",
	0x04080000: "A fault state condition is being requested of the destination.",
	0x04090000: "The value is accurate, and the signal source supports cascade handshaking.",
	0x80E70000: "The DataSet specified for the DataSetWriter creation is invalid.",
}

// statusDescription reports the description node-opcua attaches to a status.
func statusDescription(status ua.StatusCode) string {
	if description, ok := statusDescriptions[status&ua.StatusCode(statusCodeBaseMask)]; ok {
		return description
	}
	return statusDescriptions[ua.StatusCode(0x80000000)]
}

// invokeRequest is the operation payload of an invoke request.
type invokeRequest struct {
	Operation string          `json:"operation"`
	Value     any             `json:"value"`
	Arguments json.RawMessage `json:"arguments"`
}

// decodeInvokeInput mirrors body.input?.property: a missing or non-object
// input leaves every field empty, the way property access on a JavaScript
// string or array returned undefined.
func decodeInvokeInput(value any) invokeRequest {
	var input invokeRequest
	if value == nil {
		return input
	}
	encoded, err := json.Marshal(value)
	if err != nil {
		return input
	}
	if err := json.Unmarshal(encoded, &input); err != nil {
		return invokeRequest{}
	}
	return input
}

// invoke performs the read, write or method call Backend asked for.
func invoke(ctx context.Context, s session, definition *sourcestream.SourceDefinition, body Request) (json.RawMessage, error) {
	id, err := selectedNode(body, definition)
	if err != nil {
		return nil, err
	}
	input := decodeInvokeInput(body.Input)
	switch input.Operation {
	case "read":
		return invokeRead(ctx, s, id)
	case "write":
		return invokeWrite(ctx, s, id, input.Value)
	case "call":
		return invokeCall(ctx, s, id, input.Arguments)
	default:
		return nil, fail(codeProtocolFailed)
	}
}

// invokeReadResult is the read response, in the field order the Node adapter
// serialized.
type invokeReadResult struct {
	Value           json.RawMessage `json:"value"`
	SourceTimestamp json.RawMessage `json:"sourceTimestamp"`
	ServerTimestamp json.RawMessage `json:"serverTimestamp"`
	StatusCode      string          `json:"statusCode"`
	StatusMessage   string          `json:"statusMessage"`
	Good            bool            `json:"good"`
	Receipt         string          `json:"receipt"`
	DeviceExecuted  bool            `json:"deviceExecuted"`
	NamespaceUri    json.RawMessage `json:"namespaceUri"`
	EngineeringUnit json.RawMessage `json:"engineeringUnit"`
}

// invokeRead reads the process value and re-describes the node for the
// namespace and engineering unit. A bad process value is not a failed
// protocol exchange: its quality and timestamps travel with the response.
func invokeRead(ctx context.Context, s session, id *ua.NodeID) (json.RawMessage, error) {
	values, err := s.Read(ctx, &ua.ReadValueID{NodeID: id, AttributeID: ua.AttributeIDValue})
	if err != nil {
		return nil, err
	}
	if len(values) == 0 {
		return nil, fmt.Errorf("opcua: short read response for %s", nodeIDString(id))
	}
	value := values[0]
	namespaces, err := s.NamespaceArray(ctx)
	if err != nil {
		return nil, err
	}
	resource, err := describe(ctx, s, id, namespaces, nil)
	if err != nil {
		return nil, err
	}
	return mustJSON(invokeReadResult{
		Value:           jsonValue(value.Value).(json.RawMessage),
		SourceTimestamp: mustJSON(wireTime(value.SourceTimestamp, value.Has(ua.DataValueSourceTimestamp))),
		ServerTimestamp: mustJSON(wireTime(value.ServerTimestamp, value.Has(ua.DataValueServerTimestamp))),
		StatusCode:      statusName(value.Status),
		StatusMessage:   statusDescription(value.Status),
		Good:            hasGoodSeverity(value.Status),
		Receipt:         "response-received",
		NamespaceUri:    mustJSON(resource.Metadata["namespaceUri"]),
		EngineeringUnit: mustJSON(resource.Metadata["engineeringUnit"]),
	}), nil
}

// invokeWriteResult is the write response.
type invokeWriteResult struct {
	Receipt        string `json:"receipt"`
	DeviceExecuted bool   `json:"deviceExecuted"`
	StatusCode     string `json:"statusCode"`
}

// invokeWrite resolves the variable's built-in data type and writes the
// Backend value as that type. A value the Node Variant constructor rejected
// fails before any request reaches the device.
func invokeWrite(ctx context.Context, s session, id *ua.NodeID, value any) (json.RawMessage, error) {
	dataType, err := builtInDataType(ctx, s, id)
	if err != nil {
		return nil, err
	}
	if dataType == int32(ua.TypeIDExtensionObject) || dataType == int32(ua.TypeIDNull) {
		return nil, fail(codeProtocolFailed)
	}
	variant, err := variantFor(dataType, value)
	if err != nil {
		return nil, err
	}
	status, err := s.Write(ctx, &ua.WriteValue{
		NodeID:      id,
		AttributeID: ua.AttributeIDValue,
		Value:       &ua.DataValue{EncodingMask: ua.DataValueValue, Value: variant},
	})
	if err != nil {
		return nil, err
	}
	if err := statusFailure(status); err != nil {
		return nil, err
	}
	return mustJSON(invokeWriteResult{Receipt: "operation-accepted", StatusCode: statusName(status)}), nil
}

// invokeCallResult is the method call response.
type invokeCallResult struct {
	Receipt         string          `json:"receipt"`
	DeviceExecuted  bool            `json:"deviceExecuted"`
	OutputArguments json.RawMessage `json:"outputArguments"`
}

// invokeCall finds the single object owning the method through an inverse
// HasComponent browse, converts the declared arguments and calls the method.
func invokeCall(ctx context.Context, s session, id *ua.NodeID, arguments json.RawMessage) (json.RawMessage, error) {
	result, err := s.Browse(ctx, &ua.BrowseDescription{
		NodeID:          id,
		BrowseDirection: ua.BrowseDirectionInverse,
		ReferenceTypeID: ua.NewNumericNodeID(0, refHasComponent),
		IncludeSubtypes: true,
		ResultMask:      browseResultMask,
	})
	if err != nil {
		return nil, err
	}
	references := result.References
	if result.StatusCode != ua.StatusOK || len(references) != 1 || references[0].NodeClass != ua.NodeClassObject {
		return nil, fail(codeProtocolFailed)
	}
	objectID := referenceNodeID(references[0])
	if objectID == nil {
		return nil, fmt.Errorf("opcua: owner reference of method %s carries no node id", nodeIDString(id))
	}
	elements, err := callArguments(arguments)
	if err != nil {
		return nil, err
	}
	inputs := make([]*ua.Variant, 0, len(elements))
	for i, element := range elements {
		dataType, value, err := callArgumentType(element)
		if err != nil {
			return nil, err
		}
		variant, err := variantFor(dataType, value)
		if err != nil {
			return nil, fmt.Errorf("opcua: call argument %d: %w", i, err)
		}
		inputs = append(inputs, variant)
	}
	outcome, err := s.Call(ctx, &ua.CallMethodRequest{
		ObjectID:       objectID,
		MethodID:       id,
		InputArguments: inputs,
	})
	if err != nil {
		return nil, err
	}
	if err := statusFailure(outcome.StatusCode); err != nil {
		return nil, err
	}
	return mustJSON(invokeCallResult{
		Receipt:         "method-returned",
		OutputArguments: outputArgumentsJSON(outcome.OutputArguments),
	}), nil
}

// callArguments decodes body.input.arguments: absent or null yields no
// arguments and a JSON array its elements, anything else the protocol failure
// of the Node adapter's Array.isArray check.
func callArguments(arguments json.RawMessage) ([]any, error) {
	trimmed := bytes.TrimSpace(arguments)
	if len(trimmed) == 0 || trimmed[0] == 'n' {
		return nil, nil
	}
	if trimmed[0] != '[' {
		return nil, fail(codeProtocolFailed)
	}
	var decoded []any
	if err := json.Unmarshal(trimmed, &decoded); err != nil {
		return nil, failWith(codeProtocolFailed, err)
	}
	if len(decoded) > maxCallArguments {
		return nil, fail(codeProtocolFailed)
	}
	return decoded, nil
}

// callDataTypeNames are the built-in type names the DataType enum of
// node-opcua spells for the string form of a call argument data type.
var callDataTypeNames = map[string]int32{
	"Boolean": 1, "SByte": 2, "Byte": 3, "Int16": 4, "UInt16": 5, "Int32": 6,
	"UInt32": 7, "Int64": 8, "UInt64": 9, "Float": 10, "Double": 11,
	"String": 12, "DateTime": 13, "Guid": 14, "ByteString": 15,
	"XmlElement": 16, "NodeId": 17, "ExpandedNodeId": 18, "StatusCode": 19,
	"QualifiedName": 20, "LocalizedText": 21,
}

// callArgumentType resolves the declared data type of one call argument the
// way the Node adapter looked a string up in the DataType enum and passed a
// number through. Only built-in types 1 to 21 are accepted, and a null
// argument fails unwrapped the way its property access crashed there.
func callArgumentType(argument any) (int32, any, error) {
	if argument == nil {
		return 0, nil, fmt.Errorf("opcua: call argument carries no value")
	}
	object, ok := argument.(map[string]any)
	if !ok {
		return 0, nil, fail(codeProtocolFailed)
	}
	var dataType int32
	switch declared := object["dataType"].(type) {
	case string:
		resolved, ok := callDataTypeNames[declared]
		if !ok {
			return 0, nil, fail(codeProtocolFailed)
		}
		dataType = resolved
	case float64:
		if declared != math.Trunc(declared) {
			return 0, nil, fail(codeProtocolFailed)
		}
		dataType = int32(declared)
	default:
		return 0, nil, fail(codeProtocolFailed)
	}
	if dataType < 1 || dataType > int32(ua.TypeIDLocalizedText) {
		return 0, nil, fail(codeProtocolFailed)
	}
	return dataType, object["value"], nil
}

// outputArgumentsJSON renders the output variants the way JSON.stringify did
// over the node-opcua variants: the object form for a variant, null for an
// absent one.
func outputArgumentsJSON(outputs []*ua.Variant) json.RawMessage {
	var out bytes.Buffer
	out.WriteByte('[')
	for i, output := range outputs {
		if i > 0 {
			out.WriteByte(',')
		}
		if output == nil {
			out.WriteString("null")
			continue
		}
		out.Write(appendJSONVariant(nil, output, true))
	}
	out.WriteByte(']')
	return json.RawMessage(out.Bytes())
}

// builtInDataType resolves the built-in type of a variable's DataType the way
// node-opcua's getBuiltInDataType did. A failed attribute read threw there,
// so it reports an unwrapped error here and maps to resultUnknown.
func builtInDataType(ctx context.Context, s session, id *ua.NodeID) (int32, error) {
	values, err := s.Read(ctx, &ua.ReadValueID{NodeID: id, AttributeID: ua.AttributeIDDataType})
	if err != nil {
		return 0, err
	}
	if len(values) == 0 {
		return 0, fmt.Errorf("opcua: short read response for %s", nodeIDString(id))
	}
	if values[0].Status != ua.StatusOK {
		return 0, fmt.Errorf("opcua: cannot read DataType attribute of %s: %s", nodeIDString(id), statusName(values[0].Status))
	}
	dataType, _ := variantValue(values[0]).(*ua.NodeID)
	if dataType == nil {
		// The Node adapter dereferenced the value unguarded and failed there.
		return 0, fmt.Errorf("opcua: DataType of %s carries no value", nodeIDString(id))
	}
	return findBasicDataType(ctx, s, dataType, 0)
}

// findBasicDataType walks HasSubtype upwards to a built-in type: the
// Enumeration data type reports Int32 and a numeric id at or below
// DiagnosticInfo reports itself, whatever its namespace spells. node-opcua
// recursed unguarded, so a missing supertype crashed on references[0] and a
// datatype cycle exhausted the stack; both report a failure here.
func findBasicDataType(ctx context.Context, s session, dataTypeID *ua.NodeID, depth int) (int32, error) {
	const (
		maxSupertypeDepth = 64
		enumerationID     = 29
	)
	if depth > maxSupertypeDepth {
		return 0, fmt.Errorf("opcua: datatype %s has no built-in supertype", nodeIDString(dataTypeID))
	}
	switch dataTypeID.Type() {
	case ua.NodeIDTypeTwoByte, ua.NodeIDTypeFourByte, ua.NodeIDTypeNumeric:
		if value := dataTypeID.IntID(); value == enumerationID {
			return int32(ua.TypeIDInt32), nil
		} else if value <= uint32(ua.TypeIDDiagnosticInfo) {
			return int32(value), nil
		}
	}
	result, err := s.Browse(ctx, &ua.BrowseDescription{
		NodeID:          dataTypeID,
		BrowseDirection: ua.BrowseDirectionInverse,
		ReferenceTypeID: ua.NewNumericNodeID(0, refHasSubtype),
		IncludeSubtypes: false,
		ResultMask:      referenceTypeResultMask,
	})
	if err != nil {
		return 0, err
	}
	if len(result.References) == 0 || referenceNodeID(result.References[0]) == nil {
		return 0, fmt.Errorf("opcua: datatype %s has no supertype", nodeIDString(dataTypeID))
	}
	return findBasicDataType(ctx, s, referenceNodeID(result.References[0]), depth+1)
}

// variantFor builds the Variant the Node adapter constructed with
// new Variant({dataType, value}) from a decoded JSON value. Shapes the Node
// constructor threw on fail too; shapes it only carried through JavaScript
// number coercions (parseInt of strings, wrapped out-of-range array elements,
// 64-bit integer arrays) fail instead of silently converting. Every failure
// is unwrapped, mapping to resultUnknown like the constructor throws did.
func variantFor(dataType int32, value any) (*ua.Variant, error) {
	if array, ok := value.([]any); ok {
		return arrayVariantFor(dataType, array)
	}
	return scalarVariantFor(dataType, value)
}

// scalarVariantFor builds one typed value. Nulls are accepted only where the
// Node adapter produced an encoding gopcua spells identically.
func scalarVariantFor(dataType int32, value any) (*ua.Variant, error) {
	switch dataType {
	case int32(ua.TypeIDBoolean):
		if flag, ok := value.(bool); ok {
			return ua.NewVariant(flag)
		}
	case int32(ua.TypeIDSByte):
		if n, ok := jsonFloat(value); ok && n >= math.MinInt8 && n <= math.MaxInt8 {
			return ua.NewVariant(int8(n))
		}
	case int32(ua.TypeIDByte):
		if n, ok := jsonFloat(value); ok && n >= 0 && n <= math.MaxUint8 {
			return ua.NewVariant(byte(n))
		}
	case int32(ua.TypeIDInt16):
		if n, ok := jsonInteger(value); ok && n >= math.MinInt16 && n <= math.MaxInt16 {
			return ua.NewVariant(int16(n))
		}
	case int32(ua.TypeIDUint16):
		if n, ok := jsonInteger(value); ok && n >= 0 && n <= math.MaxUint16 {
			return ua.NewVariant(uint16(n))
		}
	case int32(ua.TypeIDInt32):
		if n, ok := jsonInteger(value); ok && n >= math.MinInt32 && n <= math.MaxInt32 {
			return ua.NewVariant(int32(n))
		}
	case int32(ua.TypeIDUint32):
		if n, ok := jsonInteger(value); ok && n >= 0 && n <= math.MaxUint32 {
			return ua.NewVariant(uint32(n))
		}
	case int32(ua.TypeIDInt64), int32(ua.TypeIDUint64):
		if bits, ok := jsonInt64Bits(value); ok {
			if dataType == int32(ua.TypeIDInt64) {
				return ua.NewVariant(int64(bits))
			}
			return ua.NewVariant(bits)
		}
	case int32(ua.TypeIDFloat):
		if n, ok := jsonFloatOrNull(value); ok {
			return ua.NewVariant(float32(n))
		}
	case int32(ua.TypeIDDouble):
		if n, ok := jsonFloatOrNull(value); ok {
			return ua.NewVariant(n)
		}
	case int32(ua.TypeIDString):
		switch text := value.(type) {
		case string:
			return ua.NewVariant(text)
		case nil:
			// The Node adapter wrote a null string, which is what gopcua
			// spells for the empty string.
			return ua.NewVariant("")
		}
	case int32(ua.TypeIDDateTime):
		if value == nil {
			// The Node adapter coerced a null value to the OPC UA epoch, the
			// tick count zero gopcua writes for the zero time as well.
			return ua.NewVariant(time.Time{})
		}
	case int32(ua.TypeIDGUID):
		if text, ok := value.(string); ok && isGUIDShape(text) {
			if guid := ua.NewGUID(text[:36]); guid != nil {
				return ua.NewVariant(guid)
			}
		}
	case int32(ua.TypeIDByteString):
		switch bound := value.(type) {
		case string:
			return ua.NewVariant([]byte(bound))
		case nil:
			return ua.NewVariant([]byte(nil))
		}
	case int32(ua.TypeIDXMLElement):
		switch bound := value.(type) {
		case string:
			return ua.NewVariant(ua.XMLElement(bound))
		case nil:
			// A null element shares the null string gopcua spells for the
			// empty element.
			return ua.NewVariant(ua.XMLElement(""))
		}
	case int32(ua.TypeIDStatusCode):
		switch n := value.(type) {
		case float64:
			if n == math.Trunc(n) && n >= 0 && n <= math.MaxUint32 {
				return ua.NewVariant(ua.StatusCode(uint32(n)))
			}
		case nil:
			// The Node adapter coerced a null status to zero.
			return ua.NewVariant(ua.StatusCode(0))
		}
	case int32(ua.TypeIDQualifiedName):
		qualified, err := qualifiedNameOf(value)
		if err == nil {
			return ua.NewVariant(qualified)
		}
	case int32(ua.TypeIDLocalizedText):
		localized, err := localizedTextOf(value)
		if err == nil {
			return ua.NewVariant(localized)
		}
	}
	return nil, fmt.Errorf("opcua: cannot write a %s value from %v", builtInTypeName(dataType), value)
}

// arrayVariantFor builds an array Variant the way the constructor detected an
// unspecified arrayType from a JavaScript array. Every element must carry the
// declared type: the Node adapter wrapped out-of-range typed array elements
// and coerced the rest through JavaScript truthiness, which fails here
// instead. The 64-bit integers have no JSON array form, matching the
// constructor throw.
func arrayVariantFor(dataType int32, elements []any) (*ua.Variant, error) {
	switch dataType {
	case int32(ua.TypeIDBoolean):
		flags := make([]bool, len(elements))
		for i, element := range elements {
			flag, ok := element.(bool)
			if !ok {
				return nil, fmt.Errorf("opcua: boolean array element %d is not a boolean", i)
			}
			flags[i] = flag
		}
		return ua.NewVariant(flags)
	case int32(ua.TypeIDSByte):
		return numbersVariant[int8](elements, math.MinInt8, math.MaxInt8)
	case int32(ua.TypeIDByte):
		return numbersVariant[byte](elements, 0, math.MaxUint8)
	case int32(ua.TypeIDInt16):
		return numbersVariant[int16](elements, math.MinInt16, math.MaxInt16)
	case int32(ua.TypeIDUint16):
		return numbersVariant[uint16](elements, 0, math.MaxUint16)
	case int32(ua.TypeIDInt32):
		return numbersVariant[int32](elements, math.MinInt32, math.MaxInt32)
	case int32(ua.TypeIDUint32):
		return numbersVariant[uint32](elements, 0, math.MaxUint32)
	case int32(ua.TypeIDInt64), int32(ua.TypeIDUint64):
		return nil, fmt.Errorf("opcua: 64-bit integer arrays have no JSON form")
	case int32(ua.TypeIDFloat), int32(ua.TypeIDDouble):
		floats := make([]float64, len(elements))
		for i, element := range elements {
			n, ok := element.(float64)
			if !ok {
				return nil, fmt.Errorf("opcua: %s array element %d is not a number", builtInTypeName(dataType), i)
			}
			floats[i] = n
		}
		if dataType == int32(ua.TypeIDFloat) {
			narrow := make([]float32, len(floats))
			for i, n := range floats {
				narrow[i] = float32(n)
			}
			return ua.NewVariant(narrow)
		}
		return ua.NewVariant(floats)
	case int32(ua.TypeIDString):
		values := make([]string, len(elements))
		for i, element := range elements {
			switch bound := element.(type) {
			case string:
				values[i] = bound
			case nil:
				// A null element shares the null string gopcua spells for the
				// empty string.
				values[i] = ""
			default:
				return nil, fmt.Errorf("opcua: string array element %d is not a string", i)
			}
		}
		return ua.NewVariant(values)
	case int32(ua.TypeIDGUID):
		values := make([]*ua.GUID, len(elements))
		for i, element := range elements {
			text, ok := element.(string)
			if !ok || !isGUIDShape(text) {
				return nil, fmt.Errorf("opcua: guid array element %d is not a GUID", i)
			}
			guid := ua.NewGUID(text[:36])
			if guid == nil {
				return nil, fmt.Errorf("opcua: guid array element %d is not a GUID", i)
			}
			values[i] = guid
		}
		return ua.NewVariant(values)
	case int32(ua.TypeIDByteString):
		return nil, fmt.Errorf("opcua: byte string arrays have no gopcua form")
	case int32(ua.TypeIDXMLElement):
		values := make([]ua.XMLElement, len(elements))
		for i, element := range elements {
			switch bound := element.(type) {
			case string:
				values[i] = ua.XMLElement(bound)
			case nil:
				values[i] = ua.XMLElement("")
			default:
				return nil, fmt.Errorf("opcua: xml element array element %d is not a string", i)
			}
		}
		return ua.NewVariant(values)
	case int32(ua.TypeIDStatusCode):
		values := make([]ua.StatusCode, len(elements))
		for i, element := range elements {
			switch n := element.(type) {
			case float64:
				if n != math.Trunc(n) || n < 0 || n > math.MaxUint32 {
					return nil, fmt.Errorf("opcua: status code array element %d is out of range", i)
				}
				values[i] = ua.StatusCode(uint32(n))
			case nil:
				values[i] = 0
			default:
				return nil, fmt.Errorf("opcua: status code array element %d is not a number", i)
			}
		}
		return ua.NewVariant(values)
	case int32(ua.TypeIDQualifiedName):
		values := make([]*ua.QualifiedName, len(elements))
		for i, element := range elements {
			qualified, err := qualifiedNameOf(element)
			if err != nil {
				return nil, fmt.Errorf("opcua: qualified name array element %d: %w", i, err)
			}
			values[i] = qualified
		}
		return ua.NewVariant(values)
	case int32(ua.TypeIDLocalizedText):
		values := make([]*ua.LocalizedText, len(elements))
		for i, element := range elements {
			localized, err := localizedTextOf(element)
			if err != nil {
				return nil, fmt.Errorf("opcua: localized text array element %d: %w", i, err)
			}
			values[i] = localized
		}
		return ua.NewVariant(values)
	}
	return nil, fmt.Errorf("opcua: cannot write %s values from a JSON array", builtInTypeName(dataType))
}

// numbersVariant converts every element through the truncation and range
// check of the declared integer type.
func numbersVariant[T int8 | int16 | int32 | byte | uint16 | uint32](elements []any, low, high float64) (*ua.Variant, error) {
	values := make([]T, len(elements))
	for i, element := range elements {
		n, ok := jsonInteger(element)
		if !ok || n < low || n > high {
			return nil, fmt.Errorf("opcua: array element %d is not a number in range", i)
		}
		values[i] = T(n)
	}
	return ua.NewVariant(values)
}

// jsonInteger accepts a JSON number and truncates it, the way parseInt did
// before the range checks of the integer variants.
func jsonInteger(value any) (float64, bool) {
	n, ok := value.(float64)
	if !ok || math.IsNaN(n) || math.IsInf(n, 0) {
		return 0, false
	}
	return math.Trunc(n), true
}

// jsonFloat accepts a JSON number without truncating: the byte-wide integers
// validated the raw value and truncated only when the wire encoder coerced.
func jsonFloat(value any) (float64, bool) {
	n, ok := value.(float64)
	if !ok || math.IsNaN(n) || math.IsInf(n, 0) {
		return 0, false
	}
	return n, true
}

// jsonFloatOrNull accepts a JSON number, and the null the Node adapter
// encoded as zero through JavaScript's number coercion.
func jsonFloatOrNull(value any) (float64, bool) {
	if value == nil {
		return 0, true
	}
	return jsonFloat(value)
}

// jsonInt64Bits coerces a JSON number or decimal string the way coerceUInt64
// did: negative numbers only down to the single low word it could borrow
// into, strings through arbitrary-precision wrap modulo 2^64.
func jsonInt64Bits(value any) (uint64, bool) {
	const lowWordMask = 0xffffffff
	switch bound := value.(type) {
	case float64:
		if math.IsNaN(bound) || math.IsInf(bound, 0) {
			return 0, false
		}
		if bound < 0 {
			// node-opcua built the two's complement from the low word alone
			// and asserted it stayed in range; below that it threw.
			if bound < -lowWordMask {
				return 0, false
			}
			low := uint32(math.Trunc(lowWordMask + bound + 1))
			return 0xffffffff00000000 | uint64(low), true
		}
		bits, _ := new(big.Float).SetFloat64(bound).Int(nil)
		if !bits.IsUint64() {
			return 0, false
		}
		return bits.Uint64(), true
	case string:
		parsed, ok := new(big.Int).SetString(bound, 10)
		if !ok {
			return 0, false
		}
		parsed.And(parsed, new(big.Int).SetUint64(math.MaxUint64))
		return parsed.Uint64(), true
	}
	return 0, false
}

// qualifiedNameOf builds a QualifiedName the way its constructor coerced: a
// string names the qualified name, an object carries name and namespace
// index, and a null builds the empty name.
func qualifiedNameOf(value any) (*ua.QualifiedName, error) {
	qualified := &ua.QualifiedName{}
	switch bound := value.(type) {
	case nil:
	case string:
		qualified.Name = bound
	case map[string]any:
		switch name := bound["name"].(type) {
		case string:
			qualified.Name = name
		case nil:
		default:
			return nil, fmt.Errorf("opcua: qualified name is not a string")
		}
		switch index := bound["namespaceIndex"].(type) {
		case float64:
			if index != math.Trunc(index) || index < 0 || index > math.MaxUint16 {
				return nil, fmt.Errorf("opcua: qualified name namespace index out of range")
			}
			qualified.NamespaceIndex = uint16(index)
		case nil:
		default:
			return nil, fmt.Errorf("opcua: qualified name namespace index is not a number")
		}
	default:
		return nil, fmt.Errorf("opcua: qualified name is neither a string nor an object")
	}
	return qualified, nil
}

// localizedTextOf builds a LocalizedText the way its constructor coerced: a
// string is the text, an object carries locale and text, and a null builds
// the empty text.
func localizedTextOf(value any) (*ua.LocalizedText, error) {
	localized := &ua.LocalizedText{}
	switch bound := value.(type) {
	case nil:
	case string:
		localized.Text = bound
	case map[string]any:
		switch locale := bound["locale"].(type) {
		case string:
			localized.Locale = locale
		case nil:
		default:
			return nil, fmt.Errorf("opcua: localized text locale is not a string")
		}
		switch text := bound["text"].(type) {
		case string:
			localized.Text = text
		case nil:
		default:
			return nil, fmt.Errorf("opcua: localized text is not a string")
		}
	default:
		return nil, fmt.Errorf("opcua: localized text is neither a string nor an object")
	}
	return localized, nil
}

// builtInTypeName spells a built-in type id the DataType enum did.
func builtInTypeName(dataType int32) string {
	if name, ok := dataTypeNames[ua.TypeID(dataType)]; ok {
		return name
	}
	return strconv.Itoa(int(dataType))
}
