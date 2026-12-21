// Code scaffolded by goctl. Safe to edit.
package unsv2

import (
	"context"

	"backend/internal/svc"
	"backend/internal/types"

	"github.com/zeromicro/go-zero/core/logx"
)

type UnsV2StreamDiagnosticRecordsLogic struct {
	logx.Logger
	ctx    context.Context
	svcCtx *svc.ServiceContext
}

func NewUnsV2StreamDiagnosticRecordsLogic(ctx context.Context, svcCtx *svc.ServiceContext) *UnsV2StreamDiagnosticRecordsLogic {
	return &UnsV2StreamDiagnosticRecordsLogic{Logger: logx.WithContext(ctx), ctx: ctx, svcCtx: svcCtx}
}
func (l *UnsV2StreamDiagnosticRecordsLogic) UnsV2StreamDiagnosticRecords(req *types.UnsV2StreamDiagnosticRecordsReq) (resp *types.UnsV2Envelope, err error) {
	return execute(l.ctx, l.svcCtx, req)
}
