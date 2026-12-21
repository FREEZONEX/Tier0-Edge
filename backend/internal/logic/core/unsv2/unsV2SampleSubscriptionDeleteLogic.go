// Code scaffolded by goctl. Safe to edit.
package unsv2

import (
	"context"

	"backend/internal/svc"
	"backend/internal/types"

	"github.com/zeromicro/go-zero/core/logx"
)

type UnsV2SampleSubscriptionDeleteLogic struct {
	logx.Logger
	ctx    context.Context
	svcCtx *svc.ServiceContext
}

func NewUnsV2SampleSubscriptionDeleteLogic(ctx context.Context, svcCtx *svc.ServiceContext) *UnsV2SampleSubscriptionDeleteLogic {
	return &UnsV2SampleSubscriptionDeleteLogic{Logger: logx.WithContext(ctx), ctx: ctx, svcCtx: svcCtx}
}
func (l *UnsV2SampleSubscriptionDeleteLogic) UnsV2SampleSubscriptionDelete(req *types.UnsV2SampleSubscriptionIDReq) (resp *types.UnsV2Envelope, err error) {
	return execute(l.ctx, l.svcCtx, req)
}
