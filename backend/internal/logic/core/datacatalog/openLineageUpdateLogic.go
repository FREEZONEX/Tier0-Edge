// Code scaffolded by goctl. Safe to edit.
// goctl 1.9.2

package datacatalog

import (
	"context"

	"backend/internal/domain/lineage"
	respx "backend/internal/httpx"
	"backend/internal/logic/logicx"
	"backend/internal/openlineage"

	"backend/internal/svc"
	"backend/internal/types"

	"github.com/zeromicro/go-zero/core/logx"
)

type OpenLineageUpdateLogic struct {
	logx.Logger
	ctx    context.Context
	svcCtx *svc.ServiceContext
}

func NewOpenLineageUpdateLogic(ctx context.Context, svcCtx *svc.ServiceContext) *OpenLineageUpdateLogic {
	return &OpenLineageUpdateLogic{
		Logger: logx.WithContext(ctx),
		ctx:    ctx,
		svcCtx: svcCtx,
	}
}

func (l *OpenLineageUpdateLogic) OpenLineageUpdate(req *types.OpenLineageSettingsReq) (resp *types.Envelope, err error) {
	view, err := l.svcCtx.App.Lineage.Update(l.ctx, lineage.UpdateInput{UserID: logicx.UserID(l.ctx), Token: req.Token, Settings: lineage.Settings{
		Enabled: req.Enabled, Endpoint: req.Endpoint, AuthType: lineage.AuthType(req.AuthType), Path: req.Path, Profile: openlineage.Profile(req.Profile),
		JobNamespace: req.JobNamespace, DatasetNamespace: req.DatasetNamespace, IntervalSeconds: req.IntervalSeconds,
		IncludeApps: req.IncludeApps, Revision: req.Revision,
	}})
	if err != nil {
		return nil, lineageError(err)
	}
	return respx.Envelope(view), nil
}
