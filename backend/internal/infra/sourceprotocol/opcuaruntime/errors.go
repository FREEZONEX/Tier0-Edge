package opcuaruntime

import (
	"errors"

	"backend/internal/domain/sourcestream"
	"github.com/gopcua/opcua/ua"
)

// Error codes are the contract Backend maps onto SourceStream errors.
const (
	codeProtocolFailed             = "SourceStream.protocolFailed"
	codeUnavailable                = "SourceStream.unavailable"
	codeCredentialInvalid          = "SourceStream.credentialInvalid"
	codeDeviceConnectFailed        = "SourceStream.deviceConnectFailed"
	codeClientCertificateUntrusted = "SourceStream.opcuaClientCertificateUntrusted"
	codeDeviceSessionFailed        = "SourceStream.deviceSessionFailed"
	codeCertificateReadFailed      = "SourceStream.certificateReadFailed"
	codePointReadFailed            = "SourceStream.pointReadFailed"
	codeUnknownResult              = "SourceStream.resultUnknown"
	codeSecurityUnsupported        = "SourceStream.opcuaSecurityUnsupported"
	codeAlreadyWatching            = "SourceStream.alreadyWatching"
	codeResourceScope              = "SourceStream.resourceScope"
	codeDiscoveryLimit             = "SourceStream.discoveryLimit"
	codeFolderPreviewLimit         = "SourceStream.opcuaFolderLimit"
	codeDiscoveryRuleLimit         = "SourceStream.opcuaRuleLimit"
	codeNoSample                   = "SourceStream.noSample"
)

// Error is a failure reported to Backend. The code is stable; the diagnostic
// keeps the protocol library's own code and message without translation.
type Error struct {
	Code       string
	Diagnostic *sourcestream.NativeErrorDetail
	cause      error
}

func (e *Error) Error() string { return e.Code }

func (e *Error) Unwrap() error { return e.cause }

func fail(code string) *Error { return &Error{Code: code} }

func failWith(code string, cause error) *Error {
	if cause == nil {
		return fail(code)
	}
	return &Error{Code: code, Diagnostic: errorDetail(cause), cause: cause}
}

// wireCode is the code Backend receives for err. An operation that may have
// reached the device with an unknown outcome is a resultUnknown; anything
// unrecognized is a protocol failure.
func wireCode(err error, uncertain bool) string {
	var failure *Error
	if errors.As(err, &failure) {
		return failure.Code
	}
	if uncertain {
		return codeUnknownResult
	}
	return codeProtocolFailed
}

// errorDetail keeps the protocol library's own code and message. It does not
// maintain a whitelist of codes.
func errorDetail(err error) *sourcestream.NativeErrorDetail {
	if err == nil {
		return nil
	}
	var failure statusError
	if errors.As(err, &failure) {
		return &sourcestream.NativeErrorDetail{Code: statusName(failure.status), Message: statusDescription(failure.status)}
	}
	var status ua.StatusCode
	if errors.As(err, &status) {
		return &sourcestream.NativeErrorDetail{Code: statusName(status), Message: status.Error()}
	}
	if code := connectionCode(err); code != "" {
		return &sourcestream.NativeErrorDetail{Code: code, Message: err.Error()}
	}
	return sourcestream.NativeErrorInfo(err)
}
