// Code scaffolded by goctl. Safe to edit.
package unsv2

import (
	"context"

	"backend/internal/svc"
	"backend/internal/types"

	"github.com/zeromicro/go-zero/core/logx"
)

type UnsV2MetadataRevisionsDiffLogic struct {
	logx.Logger
	ctx    context.Context
	svcCtx *svc.ServiceContext
}

func NewUnsV2MetadataRevisionsDiffLogic(ctx context.Context, svcCtx *svc.ServiceContext) *UnsV2MetadataRevisionsDiffLogic {
	return &UnsV2MetadataRevisionsDiffLogic{Logger: logx.WithContext(ctx), ctx: ctx, svcCtx: svcCtx}
}
func (l *UnsV2MetadataRevisionsDiffLogic) UnsV2MetadataRevisionsDiff(req *types.UnsV2MetadataRevisionsDiffReq) (resp *types.UnsV2Envelope, err error) {
	return execute(l.ctx, l.svcCtx, req)
}
