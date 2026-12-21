// Code scaffolded by goctl. Safe to edit.
package unsv2

import (
	"context"

	"backend/internal/svc"
	"backend/internal/types"

	"github.com/zeromicro/go-zero/core/logx"
)

type UnsV2SourceOpcuaEndpointsLogic struct {
	logx.Logger
	ctx    context.Context
	svcCtx *svc.ServiceContext
}

func NewUnsV2SourceOpcuaEndpointsLogic(ctx context.Context, svcCtx *svc.ServiceContext) *UnsV2SourceOpcuaEndpointsLogic {
	return &UnsV2SourceOpcuaEndpointsLogic{Logger: logx.WithContext(ctx), ctx: ctx, svcCtx: svcCtx}
}
func (l *UnsV2SourceOpcuaEndpointsLogic) UnsV2SourceOpcuaEndpoints(req *types.UnsV2SourceOpcuaEndpointsReq) (resp *types.UnsV2Envelope, err error) {
	return execute(l.ctx, l.svcCtx, req)
}
