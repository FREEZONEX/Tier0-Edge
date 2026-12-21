// Code scaffolded by goctl. Safe to edit.
package unsv2

import (
	"context"

	"backend/internal/svc"
	"backend/internal/types"

	"github.com/zeromicro/go-zero/core/logx"
)

type UnsV2AppCollectionsSchemaReplaceLogic struct {
	logx.Logger
	ctx    context.Context
	svcCtx *svc.ServiceContext
}

func NewUnsV2AppCollectionsSchemaReplaceLogic(ctx context.Context, svcCtx *svc.ServiceContext) *UnsV2AppCollectionsSchemaReplaceLogic {
	return &UnsV2AppCollectionsSchemaReplaceLogic{Logger: logx.WithContext(ctx), ctx: ctx, svcCtx: svcCtx}
}
func (l *UnsV2AppCollectionsSchemaReplaceLogic) UnsV2AppCollectionsSchemaReplace(req *types.UnsV2AppCollectionsSchemaReplaceReq) (resp *types.UnsV2Envelope, err error) {
	return execute(l.ctx, l.svcCtx, req)
}
