// Code scaffolded by goctl. Safe to edit.
package unsv2

import (
	"context"

	"backend/internal/svc"
	"backend/internal/types"

	"github.com/zeromicro/go-zero/core/logx"
)

type UnsV2EdgeCollectionSyncValidateLogic struct {
	logx.Logger
	ctx    context.Context
	svcCtx *svc.ServiceContext
}

func NewUnsV2EdgeCollectionSyncValidateLogic(ctx context.Context, svcCtx *svc.ServiceContext) *UnsV2EdgeCollectionSyncValidateLogic {
	return &UnsV2EdgeCollectionSyncValidateLogic{Logger: logx.WithContext(ctx), ctx: ctx, svcCtx: svcCtx}
}
func (l *UnsV2EdgeCollectionSyncValidateLogic) UnsV2EdgeCollectionSyncValidate(req *types.UnsV2EdgeCollectionSyncValidateReq) (resp *types.UnsV2Envelope, err error) {
	return execute(l.ctx, l.svcCtx, req)
}
