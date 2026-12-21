// Code scaffolded by goctl. Safe to edit.
package unstemplate

import (
	"context"

	domainunstemplate "backend/internal/domain/unstemplate"
	respx "backend/internal/httpx"
	"backend/internal/svc"
	"backend/internal/types"

	"github.com/zeromicro/go-zero/core/logx"
)

type UnstemplateImportLogic struct {
	logx.Logger
	ctx    context.Context
	svcCtx *svc.ServiceContext
}

func NewUnstemplateImportLogic(ctx context.Context, svcCtx *svc.ServiceContext) *UnstemplateImportLogic {
	return &UnstemplateImportLogic{Logger: logx.WithContext(ctx), ctx: ctx, svcCtx: svcCtx}
}

func (l *UnstemplateImportLogic) UnstemplateImport(req *types.UnstemplateImportReq) (*types.Envelope, error) {
	data, err := l.svcCtx.App.Unstemplate.Import(l.ctx, domainunstemplate.ImportOptions{
		TargetRootID:   req.TargetRootId,
		IdempotencyKey: req.IdempotencyKey,
		NodeIDs:        req.NodeIds,
		CollectionIDs:  req.CollectionIds,
	}, req.FileId)
	if err != nil {
		l.Errorf("uns template import failed: %v", err)
		return nil, err
	}
	return respx.Envelope(data), nil
}
