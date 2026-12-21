// Code scaffolded by goctl. Safe to edit.
package unsv2

import (
	"context"

	"backend/internal/svc"
	"backend/internal/types"

	"github.com/zeromicro/go-zero/core/logx"
)

type UnsV2SampleSubscriptionGetLogic struct {
	logx.Logger
	ctx    context.Context
	svcCtx *svc.ServiceContext
}

func NewUnsV2SampleSubscriptionGetLogic(ctx context.Context, svcCtx *svc.ServiceContext) *UnsV2SampleSubscriptionGetLogic {
	return &UnsV2SampleSubscriptionGetLogic{Logger: logx.WithContext(ctx), ctx: ctx, svcCtx: svcCtx}
}
func (l *UnsV2SampleSubscriptionGetLogic) UnsV2SampleSubscriptionGet(req *types.UnsV2SampleSubscriptionIDReq) (resp *types.UnsV2Envelope, err error) {
	return execute(l.ctx, l.svcCtx, req)
}
