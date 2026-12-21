// Code scaffolded by goctl. Safe to edit.
package unsv2

import (
	"context"

	"backend/internal/svc"
	"backend/internal/types"

	"github.com/zeromicro/go-zero/core/logx"
)

type UnsV2SampleSubscriptionCreateLogic struct {
	logx.Logger
	ctx    context.Context
	svcCtx *svc.ServiceContext
}

func NewUnsV2SampleSubscriptionCreateLogic(ctx context.Context, svcCtx *svc.ServiceContext) *UnsV2SampleSubscriptionCreateLogic {
	return &UnsV2SampleSubscriptionCreateLogic{Logger: logx.WithContext(ctx), ctx: ctx, svcCtx: svcCtx}
}
func (l *UnsV2SampleSubscriptionCreateLogic) UnsV2SampleSubscriptionCreate(req *types.UnsV2SampleSubscriptionCreateReq) (resp *types.UnsV2Envelope, err error) {
	return execute(l.ctx, l.svcCtx, req)
}
