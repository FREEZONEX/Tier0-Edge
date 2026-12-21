// Code scaffolded by goctl. Safe to edit.
// goctl 1.9.2

package identityprovider

import (
	respx "backend/internal/httpx"
	"context"

	"backend/internal/svc"
	"backend/internal/types"

	"github.com/zeromicro/go-zero/core/logx"
)

type IdentityProviderTestLogic struct {
	logx.Logger
	ctx    context.Context
	svcCtx *svc.ServiceContext
}

func NewIdentityProviderTestLogic(ctx context.Context, svcCtx *svc.ServiceContext) *IdentityProviderTestLogic {
	return &IdentityProviderTestLogic{
		Logger: logx.WithContext(ctx),
		ctx:    ctx,
		svcCtx: svcCtx,
	}
}

func (l *IdentityProviderTestLogic) IdentityProviderTest(req *types.IdentityProviderPathReq) (resp *types.Envelope, err error) {
	data, err := l.svcCtx.App.OIDC.TestIdentityProvider(l.ctx, req.Provider)
	if err != nil {
		return nil, providerError(err)
	}
	return respx.Envelope(data), nil
}
