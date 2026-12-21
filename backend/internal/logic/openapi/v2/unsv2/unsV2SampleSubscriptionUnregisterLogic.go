// Code scaffolded by goctl. Safe to edit.
package unsv2

import (
	"context"

	"backend/internal/svc"
	"backend/internal/types"

	"github.com/zeromicro/go-zero/core/logx"
)

type UnsV2SampleSubscriptionUnregisterLogic struct {
	logx.Logger
	ctx    context.Context
	svcCtx *svc.ServiceContext
}

func NewUnsV2SampleSubscriptionUnregisterLogic(ctx context.Context, svcCtx *svc.ServiceContext) *UnsV2SampleSubscriptionUnregisterLogic {
	return &UnsV2SampleSubscriptionUnregisterLogic{Logger: logx.WithContext(ctx), ctx: ctx, svcCtx: svcCtx}
}
func (l *UnsV2SampleSubscriptionUnregisterLogic) UnsV2SampleSubscriptionUnregister(req *types.UnsV2SampleSubscriptionUpdateReq) (resp *types.UnsV2Envelope, err error) {
	return execute(l.ctx, l.svcCtx, req)
}
