// Code scaffolded by goctl. Safe to edit.
// goctl 1.9.2

package datacatalog

import (
	"context"

	respx "backend/internal/httpx"

	"backend/internal/svc"
	"backend/internal/types"

	"github.com/zeromicro/go-zero/core/logx"
)

type OpenLineageSyncLogic struct {
	logx.Logger
	ctx    context.Context
	svcCtx *svc.ServiceContext
}

func NewOpenLineageSyncLogic(ctx context.Context, svcCtx *svc.ServiceContext) *OpenLineageSyncLogic {
	return &OpenLineageSyncLogic{
		Logger: logx.WithContext(ctx),
		ctx:    ctx,
		svcCtx: svcCtx,
	}
}

func (l *OpenLineageSyncLogic) OpenLineageSync(req *types.OpenLineageSyncReq) (resp *types.Envelope, err error) {
	view, err := l.svcCtx.App.Lineage.Sync(l.ctx, req.Full)
	if err != nil {
		return nil, lineageError(err)
	}
	return respx.Envelope(view), nil
}
