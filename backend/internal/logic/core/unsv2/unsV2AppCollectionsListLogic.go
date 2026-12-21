// Code scaffolded by goctl. Safe to edit.
package unsv2

import (
	"context"

	"backend/internal/svc"
	"backend/internal/types"

	"github.com/zeromicro/go-zero/core/logx"
)

type UnsV2AppCollectionsListLogic struct {
	logx.Logger
	ctx    context.Context
	svcCtx *svc.ServiceContext
}

func NewUnsV2AppCollectionsListLogic(ctx context.Context, svcCtx *svc.ServiceContext) *UnsV2AppCollectionsListLogic {
	return &UnsV2AppCollectionsListLogic{Logger: logx.WithContext(ctx), ctx: ctx, svcCtx: svcCtx}
}
func (l *UnsV2AppCollectionsListLogic) UnsV2AppCollectionsList(req *types.UnsV2AppCollectionsListReq) (resp *types.UnsV2Envelope, err error) {
	return execute(l.ctx, l.svcCtx, req)
}
