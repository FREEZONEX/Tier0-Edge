// Code scaffolded by goctl. Safe to edit.
package unsv2

import (
	"context"

	"backend/internal/svc"
	"backend/internal/types"

	"github.com/zeromicro/go-zero/core/logx"
)

type UnsV2StreamSampleTestLogic struct {
	logx.Logger
	ctx    context.Context
	svcCtx *svc.ServiceContext
}

func NewUnsV2StreamSampleTestLogic(ctx context.Context, svcCtx *svc.ServiceContext) *UnsV2StreamSampleTestLogic {
	return &UnsV2StreamSampleTestLogic{Logger: logx.WithContext(ctx), ctx: ctx, svcCtx: svcCtx}
}
func (l *UnsV2StreamSampleTestLogic) UnsV2StreamSampleTest(req *types.UnsV2StreamSampleTestReq) (resp *types.UnsV2Envelope, err error) {
	return execute(l.ctx, l.svcCtx, req)
}
