// Code scaffolded by goctl. Safe to edit.
package unsv2

import (
	"context"

	"backend/internal/svc"
	"backend/internal/types"

	"github.com/zeromicro/go-zero/core/logx"
)

type UnsV2AppCollectionsEnsureLogic struct {
	logx.Logger
	ctx    context.Context
	svcCtx *svc.ServiceContext
}

func NewUnsV2AppCollectionsEnsureLogic(ctx context.Context, svcCtx *svc.ServiceContext) *UnsV2AppCollectionsEnsureLogic {
	return &UnsV2AppCollectionsEnsureLogic{Logger: logx.WithContext(ctx), ctx: ctx, svcCtx: svcCtx}
}
func (l *UnsV2AppCollectionsEnsureLogic) UnsV2AppCollectionsEnsure(req *types.UnsV2AppCollectionsEnsureReq) (resp *types.UnsV2Envelope, err error) {
	return execute(l.ctx, l.svcCtx, req)
}
