// Code scaffolded by goctl. Safe to edit.
package unsv2

import (
	"context"

	"backend/internal/svc"
	"backend/internal/types"

	"github.com/zeromicro/go-zero/core/logx"
)

type UnsV2AutoIndexDisableLogic struct {
	logx.Logger
	ctx    context.Context
	svcCtx *svc.ServiceContext
}

func NewUnsV2AutoIndexDisableLogic(ctx context.Context, svcCtx *svc.ServiceContext) *UnsV2AutoIndexDisableLogic {
	return &UnsV2AutoIndexDisableLogic{Logger: logx.WithContext(ctx), ctx: ctx, svcCtx: svcCtx}
}
func (l *UnsV2AutoIndexDisableLogic) UnsV2AutoIndexDisable(req *types.CloudAutoIndexDisableReq) (resp *types.UnsV2Envelope, err error) {
	return execute(l.ctx, l.svcCtx, req)
}
