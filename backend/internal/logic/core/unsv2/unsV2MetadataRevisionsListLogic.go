// Code scaffolded by goctl. Safe to edit.
package unsv2

import (
	"context"

	"backend/internal/svc"
	"backend/internal/types"

	"github.com/zeromicro/go-zero/core/logx"
)

type UnsV2MetadataRevisionsListLogic struct {
	logx.Logger
	ctx    context.Context
	svcCtx *svc.ServiceContext
}

func NewUnsV2MetadataRevisionsListLogic(ctx context.Context, svcCtx *svc.ServiceContext) *UnsV2MetadataRevisionsListLogic {
	return &UnsV2MetadataRevisionsListLogic{Logger: logx.WithContext(ctx), ctx: ctx, svcCtx: svcCtx}
}
func (l *UnsV2MetadataRevisionsListLogic) UnsV2MetadataRevisionsList(req *types.UnsV2MetadataRevisionsListReq) (resp *types.UnsV2Envelope, err error) {
	return execute(l.ctx, l.svcCtx, req)
}
