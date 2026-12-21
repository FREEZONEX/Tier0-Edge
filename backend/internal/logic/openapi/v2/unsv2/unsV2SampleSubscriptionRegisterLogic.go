// Code scaffolded by goctl. Safe to edit.
package unsv2

import (
	"context"

	"backend/internal/svc"
	"backend/internal/types"

	"github.com/zeromicro/go-zero/core/logx"
)

type UnsV2SampleSubscriptionRegisterLogic struct {
	logx.Logger
	ctx    context.Context
	svcCtx *svc.ServiceContext
}

func NewUnsV2SampleSubscriptionRegisterLogic(ctx context.Context, svcCtx *svc.ServiceContext) *UnsV2SampleSubscriptionRegisterLogic {
	return &UnsV2SampleSubscriptionRegisterLogic{Logger: logx.WithContext(ctx), ctx: ctx, svcCtx: svcCtx}
}
func (l *UnsV2SampleSubscriptionRegisterLogic) UnsV2SampleSubscriptionRegister(req *types.UnsV2SampleSubscriptionUpdateReq) (resp *types.UnsV2Envelope, err error) {
	return execute(l.ctx, l.svcCtx, req)
}
