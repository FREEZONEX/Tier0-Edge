package opcuaruntime

import (
	"strings"

	"github.com/gopcua/opcua/ua"
)

// statusError carries an OPC UA service status so its name reaches Backend.
type statusError struct{ status ua.StatusCode }

func hasGoodSeverity(status ua.StatusCode) bool {
	return uint32(status)>>30 == 0
}

// Error is the status description node-opcua reported, which is the message
// Backend stores beside the status name.
func (e statusError) Error() string { return statusDescription(e.status) }

// Unwrap lets errorDetail recover the code through errors.As.
func (e statusError) Unwrap() error { return e.status }

// The high two bits encode severity. DataValue information bits, including
// Overflow, remain visible in statusName without changing that severity.
func goodDataValueStatus(status ua.StatusCode) bool {
	return status == ua.StatusOK || statusCodeValue(status)>>30 == 0
}

// statusFailure turns a non-Good service status into an error.
func statusFailure(status ua.StatusCode) error {
	if status == ua.StatusOK {
		return nil
	}
	return statusError{status}
}

// statusName is the name node-opcua reports for a status code. Stored Samples
// and Stream scripts already contain these names, so the spelling is part of
// the contract: gopcua spells the same code StatusBadNodeIDUnknown.
//
// Like node-opcua's coercion, the low 16 info bits are masked off before the
// lookup, named info bits are appended after a '#', and a code unknown even
// after masking falls back to node-opcua's Bad constant.
func statusName(status ua.StatusCode) string {
	if name, ok := statusNames[status]; ok {
		return name
	}
	value := uint32(status)
	name, ok := statusNames[ua.StatusCode(value&statusCodeBaseMask)]
	if !ok {
		name = unknownStatusName
	}
	if suffix := extraBitsName(value & statusCodeInfoMask); suffix != "" {
		return name + "#" + suffix
	}
	return name
}

const (
	statusCodeBaseMask = 0xffff0000
	statusCodeInfoMask = 0x0000ffff
	unknownStatusName  = "Bad"
)

// extraStatusBits are node-opcua's named info bits, in the order its own
// name composition walks them. Masks may cover several bits, so a constant
// bit also lists the lower bits it includes.
var extraStatusBits = []struct {
	mask uint32
	name string
}{
	{0x8000, "StructureChanged"},
	{0x4000, "SemanticChanged"},
	{0x0400, "InfoTypeDataValue"},
	{0x0100, "LimitLow"},
	{0x0200, "LimitHigh"},
	{0x0300, "LimitConstant"},
	{0x0080, "Overflow"},
}

// extraBitsName mirrors node-opcua's suffix for info bits; unnamed bits add
// nothing.
func extraBitsName(info uint32) string {
	var names []string
	for _, bit := range extraStatusBits {
		if info&bit.mask == bit.mask {
			names = append(names, bit.name)
		}
	}
	return strings.Join(names, "|")
}
