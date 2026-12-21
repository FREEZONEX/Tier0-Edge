// Code scaffolded by goctl. Safe to edit.
package unsv2

import (
	"context"

	"backend/internal/svc"
	"backend/internal/types"

	"github.com/zeromicro/go-zero/core/logx"
)

type UnsV2SourceOpcdaPointsDiscoverLogic struct {
	logx.Logger
	ctx    context.Context
	svcCtx *svc.ServiceContext
}

func NewUnsV2SourceOpcdaPointsDiscoverLogic(ctx context.Context, svcCtx *svc.ServiceContext) *UnsV2SourceOpcdaPointsDiscoverLogic {
	return &UnsV2SourceOpcdaPointsDiscoverLogic{Logger: logx.WithContext(ctx), ctx: ctx, svcCtx: svcCtx}
}
func (l *UnsV2SourceOpcdaPointsDiscoverLogic) UnsV2SourceOpcdaPointsDiscover(req *types.UnsV2SourceOpcdaPointsDiscoverReq) (resp *types.UnsV2Envelope, err error) {
	return execute(l.ctx, l.svcCtx, req)
}
