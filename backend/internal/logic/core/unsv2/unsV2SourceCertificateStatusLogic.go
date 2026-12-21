// Code scaffolded by goctl. Safe to edit.
package unsv2

import (
	"context"

	"backend/internal/svc"
	"backend/internal/types"

	"github.com/zeromicro/go-zero/core/logx"
)

type UnsV2SourceCertificateStatusLogic struct {
	logx.Logger
	ctx    context.Context
	svcCtx *svc.ServiceContext
}

func NewUnsV2SourceCertificateStatusLogic(ctx context.Context, svcCtx *svc.ServiceContext) *UnsV2SourceCertificateStatusLogic {
	return &UnsV2SourceCertificateStatusLogic{Logger: logx.WithContext(ctx), ctx: ctx, svcCtx: svcCtx}
}
func (l *UnsV2SourceCertificateStatusLogic) UnsV2SourceCertificateStatus(req *types.UnsV2SourceCertificateStatusReq) (resp *types.UnsV2Envelope, err error) {
	return execute(l.ctx, l.svcCtx, req)
}
