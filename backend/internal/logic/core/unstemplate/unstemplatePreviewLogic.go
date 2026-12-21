// Code scaffolded by goctl. Safe to edit.
package unstemplate

import (
	"context"

	respx "backend/internal/httpx"
	"backend/internal/svc"
	"backend/internal/types"

	"github.com/zeromicro/go-zero/core/logx"
)

type UnstemplatePreviewLogic struct {
	logx.Logger
	ctx    context.Context
	svcCtx *svc.ServiceContext
}

func NewUnstemplatePreviewLogic(ctx context.Context, svcCtx *svc.ServiceContext) *UnstemplatePreviewLogic {
	return &UnstemplatePreviewLogic{Logger: logx.WithContext(ctx), ctx: ctx, svcCtx: svcCtx}
}

func (l *UnstemplatePreviewLogic) UnstemplatePreview(req *types.UnstemplatePreviewReq) (*types.Envelope, error) {
	data, err := l.svcCtx.App.Unstemplate.Preview(l.ctx, req.FileId, req.TargetRootId)
	if err != nil {
		l.Errorf("uns template preview failed: %v", err)
		return nil, err
	}
	return respx.Envelope(data), nil
}
