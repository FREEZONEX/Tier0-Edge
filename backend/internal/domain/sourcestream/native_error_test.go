package sourcestream

// 覆盖通用错误提取、未知原生代码和长消息，以及原执行分类与类型链的保留。
import (
	"errors"
	"fmt"
	"net"
	"strings"
	"syscall"
	"testing"

	"github.com/stretchr/testify/require"
)

func TestNativeErrorInfoAndWrapping(t *testing.T) {
	require.Nil(t, NativeErrorInfo(nil))
	require.Nil(t, WithNativeError(nil, &NativeErrorDetail{Message: "unused"}))
	cause := &net.DNSError{Err: "native resolver detail", Name: "source.invalid"}
	require.Same(t, cause, WithNativeError(cause, nil))
	require.Same(t, cause, WithNativeError(cause, &NativeErrorDetail{}))
	require.Equal(t, &NativeErrorDetail{Message: cause.Error()}, NativeErrorInfo(cause))
	detail := &NativeErrorDetail{Code: "new.vendor.code", Message: strings.Repeat("原始消息\n", 4096)}
	err := WithNativeError(errors.Join(ErrUnknownResult, cause), detail)
	require.ErrorIs(t, err, ErrUnknownResult)
	require.ErrorIs(t, err, cause)
	var original *net.DNSError
	require.ErrorAs(t, err, &original)
	require.Same(t, cause, original)
	require.Equal(t, detail.Message, err.Error())
	require.Equal(t, detail, NativeErrorInfo(fmt.Errorf("context: %w", err)))
	require.Equal(t, &NativeErrorDetail{Code: fmt.Sprint(int(syscall.ECONNREFUSED)), Message: syscall.ECONNREFUSED.Error()}, NativeErrorInfo(syscall.ECONNREFUSED))
}
