package opcuaruntime

import (
	"errors"
	"net"
	"syscall"
	"testing"

	"github.com/gopcua/opcua/ua"
	"github.com/stretchr/testify/require"
)

func TestErrorDetailStatusCode(t *testing.T) {
	// The bare gopcua status is an error value in itself.
	detail := errorDetail(ua.StatusBadTimeout)
	require.NotNil(t, detail)
	require.Equal(t, "BadTimeout", detail.Code)
	require.NotEmpty(t, detail.Message)

	// Through statusFailure the code must still use node-opcua's spelling.
	detail = errorDetail(statusFailure(ua.StatusBadTimeout))
	require.NotNil(t, detail)
	require.Equal(t, "BadTimeout", detail.Code)
	require.NotEmpty(t, detail.Message)
}

func TestErrorDetailConnectionErrno(t *testing.T) {
	for _, tc := range []struct {
		errno syscall.Errno
		code  string
	}{
		{syscall.ECONNREFUSED, "ECONNREFUSED"},
		{syscall.ECONNRESET, "ECONNRESET"},
		{syscall.ETIMEDOUT, "ETIMEDOUT"},
		{syscall.EHOSTUNREACH, "EHOSTUNREACH"},
		{syscall.ENETUNREACH, "ENETUNREACH"},
	} {
		err := &net.OpError{Op: "dial", Net: "tcp", Err: tc.errno}
		detail := errorDetail(err)
		require.NotNil(t, detail, tc.code)
		require.Equal(t, tc.code, detail.Code)
		require.Equal(t, err.Error(), detail.Message)
		require.NotEmpty(t, detail.Message)
	}
}

func TestErrorDetailDNS(t *testing.T) {
	notFound := &net.DNSError{Err: "no such host", Name: "device.invalid", IsNotFound: true}
	require.Equal(t, "ENOTFOUND", errorDetail(notFound).Code)
	temporary := &net.DNSError{Err: "i/o timeout", Name: "device.invalid", IsTemporary: true}
	require.Equal(t, "EAI_AGAIN", errorDetail(temporary).Code)
}

func TestErrorDetailPlainError(t *testing.T) {
	err := errors.New("query SELECT * FROM missing_table")
	detail := errorDetail(err)
	require.NotNil(t, detail)
	require.Empty(t, detail.Code)
	require.Equal(t, err.Error(), detail.Message)
}

func TestErrorDetailNil(t *testing.T) {
	require.Nil(t, errorDetail(nil))
}

func TestConnectionCodeIgnoresOtherErrors(t *testing.T) {
	require.Empty(t, connectionCode(errors.New("not a connection error")))
	require.Empty(t, connectionCode(&net.DNSError{Err: "server misbehaving", Name: "device.invalid"}))
}

func TestWireCode(t *testing.T) {
	require.Equal(t, codeDeviceConnectFailed, wireCode(fail(codeDeviceConnectFailed), false))
	require.Equal(t, codeUnknownResult, wireCode(errors.New("boom"), true))
	require.Equal(t, codeProtocolFailed, wireCode(errors.New("boom"), false))
}

func TestStatusFailure(t *testing.T) {
	require.Nil(t, statusFailure(ua.StatusOK))
	err := statusFailure(ua.StatusBadTimeout)
	require.NotNil(t, err)
	// The message is the status description node-opcua reported; the code
	// carries the name.
	require.Equal(t, "The operation timed out.", err.Error())
	detail := errorDetail(err)
	require.NotNil(t, detail)
	require.Equal(t, "BadTimeout", detail.Code)
	require.Equal(t, "The operation timed out.", detail.Message)
}
