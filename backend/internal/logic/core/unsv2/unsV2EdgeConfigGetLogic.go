// Code scaffolded by goctl. Safe to edit.
package unsv2

import (
	"context"

	"backend/internal/svc"
	"backend/internal/types"

	"github.com/zeromicro/go-zero/core/logx"
)

type UnsV2EdgeConfigGetLogic struct {
	logx.Logger
	ctx    context.Context
	svcCtx *svc.ServiceContext
}

func NewUnsV2EdgeConfigGetLogic(ctx context.Context, svcCtx *svc.ServiceContext) *UnsV2EdgeConfigGetLogic {
	return &UnsV2EdgeConfigGetLogic{Logger: logx.WithContext(ctx), ctx: ctx, svcCtx: svcCtx}
}
func (l *UnsV2EdgeConfigGetLogic) UnsV2EdgeConfigGet(req *types.UnsV2EdgeConfigGetReq) (resp *types.UnsV2Envelope, err error) {
	return execute(l.ctx, l.svcCtx, req)
}
