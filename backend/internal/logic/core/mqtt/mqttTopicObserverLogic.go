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

type MqttTopicObserverLogic struct {
	logx.Logger
	ctx    context.Context
	svcCtx *svc.ServiceContext
}

func NewMqttTopicObserverLogic(ctx context.Context, svcCtx *svc.ServiceContext) *MqttTopicObserverLogic {
	return &MqttTopicObserverLogic{
		Logger: logx.WithContext(ctx),
		ctx:    ctx,
		svcCtx: svcCtx,
	}
}

func (l *MqttTopicObserverLogic) MqttTopicObserver(req *types.MqttTopicObserverReq) (resp *types.Envelope, err error) {
	data, err := l.svcCtx.App.MQTT.CreateTopicObserver(l.ctx, req.SourceIds)
	if err != nil {
		return nil, logicx.Error(err)
	}
	return respx.Envelope(data), nil
}
