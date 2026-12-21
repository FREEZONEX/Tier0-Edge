// Code scaffolded by goctl. Safe to edit.
package unsv2

import (
	"context"

	"backend/internal/svc"
	"backend/internal/types"

	"github.com/zeromicro/go-zero/core/logx"
)

type UnsV2RecordUpdateManyAtomicLogic struct {
	logx.Logger
	ctx    context.Context
	svcCtx *svc.ServiceContext
}

func NewUnsV2RecordUpdateManyAtomicLogic(ctx context.Context, svcCtx *svc.ServiceContext) *UnsV2RecordUpdateManyAtomicLogic {
	return &UnsV2RecordUpdateManyAtomicLogic{Logger: logx.WithContext(ctx), ctx: ctx, svcCtx: svcCtx}
}
func (l *UnsV2RecordUpdateManyAtomicLogic) UnsV2RecordUpdateManyAtomic(req *types.UnsV2RecordUpdateManyAtomicReq) (resp *types.UnsV2Envelope, err error) {
	return execute(l.ctx, l.svcCtx, req)
}
