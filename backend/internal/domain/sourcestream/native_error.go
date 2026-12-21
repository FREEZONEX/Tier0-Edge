package sourcestream

import (
	"errors"
	"net/url"
	"strconv"
	"strings"
	"syscall"
)

// NativeErrorDetail 将协议诊断与执行状态分开传递，保留驱动原始错误。
type NativeErrorDetail struct {
	Code    string `json:"code,omitempty"`
	Message string `json:"message"`
}

// ErrSourceTransportDisconnected means the upstream device transport failed.
// A driver must keep adapter availability and point errors separate.
var ErrSourceTransportDisconnected = errors.New("SourceStream.transportDisconnected")

// ErrSourcePointRejected reports a confirmed device reply rejecting one point.
var ErrSourcePointRejected = errors.New("SourceStream.pointRejected")

type nativeDiagnosticError struct {
	detail NativeErrorDetail
	cause  error
}

func (e *nativeDiagnosticError) Error() string { return e.detail.Message }
func (e *nativeDiagnosticError) Unwrap() error { return e.cause }
func (e *nativeDiagnosticError) SourceError() (string, string) {
	return e.detail.Code, e.detail.Message
}

// NativeErrorInfo 读取原生错误码和消息，不维护协议错误码白名单。
func NativeErrorInfo(err error) *NativeErrorDetail {
	if err == nil {
		return nil
	}
	var source interface{ SourceError() (string, string) }
	if errors.As(err, &source) {
		code, message := source.SourceError()
		return &NativeErrorDetail{Code: code, Message: message}
	}
	out := &NativeErrorDetail{Message: err.Error()}
	// net/http 的传输错误包含完整 URL；只移除已知认证查询参数。
	var requestError *url.Error
	if errors.As(err, &requestError) {
		if target, parseErr := url.Parse(requestError.URL); parseErr == nil {
			query := target.Query()
			changed := false
			for _, key := range []string{"access_token", "signature", "app_signature", "sign"} {
				if query.Has(key) {
					query.Set(key, "[redacted]")
					changed = true
				}
			}
			if changed {
				target.RawQuery = query.Encode()
				safe := *requestError
				safe.URL = target.String()
				out.Message = strings.ReplaceAll(out.Message, requestError.Error(), safe.Error())
			}
		}
	}

	var errno syscall.Errno
	if errors.As(err, &errno) {
		out.Code = strconv.FormatUint(uint64(errno), 10)
	}
	return out
}

// WithNativeError 在保留执行错误链的同时附带原生诊断。
func WithNativeError(err error, detail *NativeErrorDetail) error {
	if err == nil || detail == nil || detail.Message == "" {
		return err
	}
	return &nativeDiagnosticError{detail: *detail, cause: err}
}
