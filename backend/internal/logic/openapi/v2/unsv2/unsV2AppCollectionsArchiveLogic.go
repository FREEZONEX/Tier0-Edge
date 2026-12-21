// Code scaffolded by goctl. Safe to edit.
package unsv2

import (
	"context"

	"backend/internal/svc"
	"backend/internal/types"

	"github.com/zeromicro/go-zero/core/logx"
)

type UnsV2AppCollectionsArchiveLogic struct {
	logx.Logger
	ctx    context.Context
	svcCtx *svc.ServiceContext
}

func NewUnsV2AppCollectionsArchiveLogic(ctx context.Context, svcCtx *svc.ServiceContext) *UnsV2AppCollectionsArchiveLogic {
	return &UnsV2AppCollectionsArchiveLogic{Logger: logx.WithContext(ctx), ctx: ctx, svcCtx: svcCtx}
}
func (l *UnsV2AppCollectionsArchiveLogic) UnsV2AppCollectionsArchive(req *types.UnsV2AppCollectionAliasReq) (resp *types.UnsV2Envelope, err error) {
	return execute(l.ctx, l.svcCtx, req)
}
