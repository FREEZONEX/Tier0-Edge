// Code scaffolded by goctl. Safe to edit.
package unsv2

import (
	"context"

	"backend/internal/svc"
	"backend/internal/types"

	"github.com/zeromicro/go-zero/core/logx"
)

type UnsV2SourceCertificateActivateLogic struct {
	logx.Logger
	ctx    context.Context
	svcCtx *svc.ServiceContext
}

func NewUnsV2SourceCertificateActivateLogic(ctx context.Context, svcCtx *svc.ServiceContext) *UnsV2SourceCertificateActivateLogic {
	return &UnsV2SourceCertificateActivateLogic{Logger: logx.WithContext(ctx), ctx: ctx, svcCtx: svcCtx}
}
func (l *UnsV2SourceCertificateActivateLogic) UnsV2SourceCertificateActivate(req *types.UnsV2SourceCertificateActivateReq) (resp *types.UnsV2Envelope, err error) {
	return execute(l.ctx, l.svcCtx, req)
}
