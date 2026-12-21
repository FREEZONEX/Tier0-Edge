package unsv2

import (
	"backend/internal/domain/sourcestream"
	"errors"
)

// 旧分类继续决定业务响应状态，原生错误通过可选诊断单独传递。
func sourceReadFault(err error) *Fault {
	diagnostic := sourcestream.SourceReadDiagnostic(err)
	var native interface{ SourceError() (string, string) }
	if diagnostic == nil {
		if !errors.As(err, &native) {
			return nil
		}
		diagnostic = &sourcestream.RunError{Code: "SOURCE_ERROR"}
	}
	detail := sourcestream.NativeErrorInfo(err)
	message := diagnostic.Message
	if detail != nil {
		message = detail.Message
	}
	return &Fault{Code: diagnostic.Code, Message: message, Repair: diagnostic.Repair, Path: diagnostic.Path, Reason: diagnostic.Reason, Diagnostic: detail}
}
