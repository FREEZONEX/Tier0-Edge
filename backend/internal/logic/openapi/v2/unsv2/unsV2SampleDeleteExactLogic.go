// Code scaffolded by goctl. Safe to edit.
package unsv2

import (
	"context"

	"backend/internal/svc"
	"backend/internal/types"

	"github.com/zeromicro/go-zero/core/logx"
)

type UnsV2SampleDeleteExactLogic struct {
	logx.Logger
	ctx    context.Context
	svcCtx *svc.ServiceContext
}

func NewUnsV2SampleDeleteExactLogic(ctx context.Context, svcCtx *svc.ServiceContext) *UnsV2SampleDeleteExactLogic {
	return &UnsV2SampleDeleteExactLogic{Logger: logx.WithContext(ctx), ctx: ctx, svcCtx: svcCtx}
}
func (l *UnsV2SampleDeleteExactLogic) UnsV2SampleDeleteExact(req *types.UnsV2SampleDeleteExactReq) (resp *types.UnsV2Envelope, err error) {
	return execute(l.ctx, l.svcCtx, req)
}
