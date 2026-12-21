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

type IdentityProviderDeleteLogic struct {
	logx.Logger
	ctx    context.Context
	svcCtx *svc.ServiceContext
}

func NewIdentityProviderDeleteLogic(ctx context.Context, svcCtx *svc.ServiceContext) *IdentityProviderDeleteLogic {
	return &IdentityProviderDeleteLogic{
		Logger: logx.WithContext(ctx),
		ctx:    ctx,
		svcCtx: svcCtx,
	}
}

func (l *IdentityProviderDeleteLogic) IdentityProviderDelete(req *types.IdentityProviderPathReq) (resp *types.Envelope, err error) {
	if err := l.svcCtx.App.OIDC.DeleteIdentityProvider(l.ctx, req.Provider); err != nil {
		return nil, providerError(err)
	}
	return respx.Empty(), nil
}
