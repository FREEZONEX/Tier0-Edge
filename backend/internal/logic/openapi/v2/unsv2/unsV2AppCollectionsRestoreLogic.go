// Code scaffolded by goctl. Safe to edit.
package unsv2

import (
	"context"

	"backend/internal/svc"
	"backend/internal/types"

	"github.com/zeromicro/go-zero/core/logx"
)

type UnsV2AppCollectionsRestoreLogic struct {
	logx.Logger
	ctx    context.Context
	svcCtx *svc.ServiceContext
}

func NewUnsV2AppCollectionsRestoreLogic(ctx context.Context, svcCtx *svc.ServiceContext) *UnsV2AppCollectionsRestoreLogic {
	return &UnsV2AppCollectionsRestoreLogic{Logger: logx.WithContext(ctx), ctx: ctx, svcCtx: svcCtx}
}
func (l *UnsV2AppCollectionsRestoreLogic) UnsV2AppCollectionsRestore(req *types.UnsV2AppCollectionAliasReq) (resp *types.UnsV2Envelope, err error) {
	return execute(l.ctx, l.svcCtx, req)
}
