// Code scaffolded by goctl. Safe to edit.
package unsv2

import (
	"context"

	"backend/internal/svc"
	"backend/internal/types"

	"github.com/zeromicro/go-zero/core/logx"
)

type UnsV2EdgeConfigUpdateLogic struct {
	logx.Logger
	ctx    context.Context
	svcCtx *svc.ServiceContext
}

func NewUnsV2EdgeConfigUpdateLogic(ctx context.Context, svcCtx *svc.ServiceContext) *UnsV2EdgeConfigUpdateLogic {
	return &UnsV2EdgeConfigUpdateLogic{Logger: logx.WithContext(ctx), ctx: ctx, svcCtx: svcCtx}
}
func (l *UnsV2EdgeConfigUpdateLogic) UnsV2EdgeConfigUpdate(req *types.UnsV2EdgeConfigUpdateReq) (resp *types.UnsV2Envelope, err error) {
	return execute(l.ctx, l.svcCtx, req)
}
