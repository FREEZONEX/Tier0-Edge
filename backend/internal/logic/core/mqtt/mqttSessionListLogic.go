// Code scaffolded by goctl. Safe to edit.
// goctl 1.9.2

package mqtt

import (
	respx "backend/internal/httpx"
	"backend/internal/logic/logicx"
	"context"

	"backend/internal/svc"
	"backend/internal/types"

	"github.com/zeromicro/go-zero/core/logx"
)

type MqttSessionListLogic struct {
	logx.Logger
	ctx    context.Context
	svcCtx *svc.ServiceContext
}

func NewMqttSessionListLogic(ctx context.Context, svcCtx *svc.ServiceContext) *MqttSessionListLogic {
	return &MqttSessionListLogic{
		Logger: logx.WithContext(ctx),
		ctx:    ctx,
		svcCtx: svcCtx,
	}
}

func (l *MqttSessionListLogic) MqttSessionList(req *types.MqttSessionListReq) (resp *types.Envelope, err error) {
	data, err := l.svcCtx.App.MQTT.ListSessions(l.ctx, req.Page, req.Size, req.Keyword)
	if err != nil {
		return nil, logicx.Error(err)
	}
	return respx.Envelope(data), nil
}
