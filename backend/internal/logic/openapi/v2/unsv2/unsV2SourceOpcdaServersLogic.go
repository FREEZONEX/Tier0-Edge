// Code scaffolded by goctl. Safe to edit.
package unsv2

import (
	"context"

	"backend/internal/svc"
	"backend/internal/types"

	"github.com/zeromicro/go-zero/core/logx"
)

type UnsV2SourceOpcdaServersLogic struct {
	logx.Logger
	ctx    context.Context
	svcCtx *svc.ServiceContext
}

func NewUnsV2SourceOpcdaServersLogic(ctx context.Context, svcCtx *svc.ServiceContext) *UnsV2SourceOpcdaServersLogic {
	return &UnsV2SourceOpcdaServersLogic{Logger: logx.WithContext(ctx), ctx: ctx, svcCtx: svcCtx}
}
func (l *UnsV2SourceOpcdaServersLogic) UnsV2SourceOpcdaServers(req *types.UnsV2SourceOpcdaServersReq) (resp *types.UnsV2Envelope, err error) {
	return execute(l.ctx, l.svcCtx, req)
}
