// Code scaffolded by goctl. Safe to edit.
// goctl 1.9.2

package identityprovider

import (
	domainauth "backend/internal/domain/auth"
	respx "backend/internal/httpx"
	"backend/internal/logic/logicx"
	"context"

	"backend/internal/svc"
	"backend/internal/types"

	"github.com/zeromicro/go-zero/core/logx"
)

type IdentityProviderUpdateLogic struct {
	logx.Logger
	ctx    context.Context
	svcCtx *svc.ServiceContext
}

func NewIdentityProviderUpdateLogic(ctx context.Context, svcCtx *svc.ServiceContext) *IdentityProviderUpdateLogic {
	return &IdentityProviderUpdateLogic{
		Logger: logx.WithContext(ctx),
		ctx:    ctx,
		svcCtx: svcCtx,
	}
}

func (l *IdentityProviderUpdateLogic) IdentityProviderUpdate(req *types.IdentityProviderReq) (resp *types.Envelope, err error) {
	data, err := l.svcCtx.App.OIDC.SaveIdentityProvider(l.ctx, domainauth.IdentityProviderCommand{ID: req.Provider, Name: req.Name, Issuer: req.Issuer, ClientID: req.ClientId, ClientSecret: req.ClientSecret, AuthMethod: req.AuthMethod, Scopes: req.Scopes, Enabled: req.Enabled, AllowRegistration: req.AllowRegistration, Revision: req.Revision, DefaultUserGroupID: req.DefaultUserGroupId, IconFileID: req.IconFileId, UserID: logicx.UserID(l.ctx), Assets: l.svcCtx.App.Asset})
	if err != nil {
		return nil, providerError(err)
	}
	return respx.Envelope(data), nil
}
