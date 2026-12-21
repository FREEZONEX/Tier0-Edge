// Code scaffolded by goctl. Safe to edit.
package unsv2

import (
	"context"

	"backend/internal/svc"
	"backend/internal/types"

	"github.com/zeromicro/go-zero/core/logx"
)

type UnsV2EdgeNodesListLogic struct {
	logx.Logger
	ctx    context.Context
	svcCtx *svc.ServiceContext
}

func NewUnsV2EdgeNodesListLogic(ctx context.Context, svcCtx *svc.ServiceContext) *UnsV2EdgeNodesListLogic {
	return &UnsV2EdgeNodesListLogic{Logger: logx.WithContext(ctx), ctx: ctx, svcCtx: svcCtx}
}
func (l *UnsV2EdgeNodesListLogic) UnsV2EdgeNodesList(req *types.UnsV2EdgeNodesListReq) (resp *types.UnsV2Envelope, err error) {
	return execute(l.ctx, l.svcCtx, req)
}
