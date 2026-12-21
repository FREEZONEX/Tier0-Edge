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

type MqttSessionDisconnectLogic struct {
	logx.Logger
	ctx    context.Context
	svcCtx *svc.ServiceContext
}

func NewMqttSessionDisconnectLogic(ctx context.Context, svcCtx *svc.ServiceContext) *MqttSessionDisconnectLogic {
	return &MqttSessionDisconnectLogic{
		Logger: logx.WithContext(ctx),
		ctx:    ctx,
		svcCtx: svcCtx,
	}
}

func (l *MqttSessionDisconnectLogic) MqttSessionDisconnect(req *types.MqttSessionDisconnectReq) (resp *types.Envelope, err error) {
	err = l.svcCtx.App.MQTT.DisconnectSession(l.ctx, req.ClientID)
	if err != nil {
		return nil, logicx.Error(err)
	}
	return respx.Empty(), nil
}
