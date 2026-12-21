// Code scaffolded by goctl. Safe to edit.
package unsv2

import (
	"context"

	"backend/internal/svc"
	"backend/internal/types"

	"github.com/zeromicro/go-zero/core/logx"
)

type UnsV2AutoIndexPinLogic struct {
	logx.Logger
	ctx    context.Context
	svcCtx *svc.ServiceContext
}

func NewUnsV2AutoIndexPinLogic(ctx context.Context, svcCtx *svc.ServiceContext) *UnsV2AutoIndexPinLogic {
	return &UnsV2AutoIndexPinLogic{Logger: logx.WithContext(ctx), ctx: ctx, svcCtx: svcCtx}
}
func (l *UnsV2AutoIndexPinLogic) UnsV2AutoIndexPin(req *types.CloudAutoIndexPinReq) (resp *types.UnsV2Envelope, err error) {
	return execute(l.ctx, l.svcCtx, req)
}
