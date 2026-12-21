// Code scaffolded by goctl. Safe to edit.
// goctl 1.9.2-1

package cluster

import (
	"context"

	domaincluster "backend/internal/domain/cluster"
	respx "backend/internal/httpx"
	"backend/internal/logic/logicx"
	"backend/internal/svc"
	"backend/internal/types"

	"github.com/zeromicro/go-zero/core/logx"
)

type ClusterSyncLogListLogic struct {
	logx.Logger
	ctx    context.Context
	svcCtx *svc.ServiceContext
}

func NewClusterSyncLogListLogic(ctx context.Context, svcCtx *svc.ServiceContext) *ClusterSyncLogListLogic {
	return &ClusterSyncLogListLogic{
		Logger: logx.WithContext(ctx),
		ctx:    ctx,
		svcCtx: svcCtx,
	}
}

func (l *ClusterSyncLogListLogic) ClusterSyncLogList(req *types.ClusterSyncLogListReq) (resp *types.Envelope, err error) {
	data, err := l.svcCtx.App.Cluster.ListSyncLogs(l.ctx, domaincluster.SyncLogListFilter{
		Page:             req.Page,
		Size:             req.Size,
		SyncType:         req.SyncType,
		Direction:        req.Direction,
		Status:           req.Status,
		ConnectClientKey: req.ConnectClientKey,
		NodeID:           req.NodeID,
	})
	if err != nil {
		return nil, logicx.Error(err)
	}
	return respx.Envelope(data), nil
}
