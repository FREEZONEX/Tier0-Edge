// Code scaffolded by goctl. Safe to edit.
package unsv2

import (
	"context"

	"backend/internal/svc"
	"backend/internal/types"

	"github.com/zeromicro/go-zero/core/logx"
)

type UnsV2MetadataRevisionsRollbackLogic struct {
	logx.Logger
	ctx    context.Context
	svcCtx *svc.ServiceContext
}

func NewUnsV2MetadataRevisionsRollbackLogic(ctx context.Context, svcCtx *svc.ServiceContext) *UnsV2MetadataRevisionsRollbackLogic {
	return &UnsV2MetadataRevisionsRollbackLogic{Logger: logx.WithContext(ctx), ctx: ctx, svcCtx: svcCtx}
}
func (l *UnsV2MetadataRevisionsRollbackLogic) UnsV2MetadataRevisionsRollback(req *types.UnsV2MetadataRevisionsRollbackReq) (resp *types.UnsV2Envelope, err error) {
	return execute(l.ctx, l.svcCtx, req)
}
