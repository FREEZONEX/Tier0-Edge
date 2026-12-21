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

type IdentityProviderListLogic struct {
	logx.Logger
	ctx    context.Context
	svcCtx *svc.ServiceContext
}

func NewIdentityProviderListLogic(ctx context.Context, svcCtx *svc.ServiceContext) *IdentityProviderListLogic {
	return &IdentityProviderListLogic{
		Logger: logx.WithContext(ctx),
		ctx:    ctx,
		svcCtx: svcCtx,
	}
}

func (l *IdentityProviderListLogic) IdentityProviderList() (resp *types.Envelope, err error) {
	data, err := l.svcCtx.App.OIDC.ListIdentityProviders(l.ctx)
	if err != nil {
		return nil, providerError(err)
	}
	return respx.Envelope(data), nil
}
