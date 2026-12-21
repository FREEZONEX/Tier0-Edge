// Code scaffolded by goctl. Safe to edit.
package unsv2

import (
	"context"

	"backend/internal/svc"
	"backend/internal/types"

	"github.com/zeromicro/go-zero/core/logx"
)

type UnsV2SourceOpcuaPointsDiscoverLogic struct {
	logx.Logger
	ctx    context.Context
	svcCtx *svc.ServiceContext
}

func NewUnsV2SourceOpcuaPointsDiscoverLogic(ctx context.Context, svcCtx *svc.ServiceContext) *UnsV2SourceOpcuaPointsDiscoverLogic {
	return &UnsV2SourceOpcuaPointsDiscoverLogic{Logger: logx.WithContext(ctx), ctx: ctx, svcCtx: svcCtx}
}
func (l *UnsV2SourceOpcuaPointsDiscoverLogic) UnsV2SourceOpcuaPointsDiscover(req *types.UnsV2SourceOpcuaPointsDiscoverReq) (resp *types.UnsV2Envelope, err error) {
	return execute(l.ctx, l.svcCtx, req)
}
