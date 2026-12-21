package identityprovider

import (
	domainauth "backend/internal/domain/auth"
	respx "backend/internal/httpx"
	"backend/internal/logic/logicx"
	"errors"
)

func providerError(err error) error {
	switch {
	case errors.Is(err, domainauth.ErrIdentityProviderInvalid):
		return respx.NewHTTPError(400, err.Error())
	case errors.Is(err, domainauth.ErrIdentityProviderConflict):
		return respx.NewHTTPError(409, err.Error())
	case errors.Is(err, domainauth.ErrOIDCUnavailable):
		return respx.NewHTTPError(503, err.Error())
	default:
		return logicx.Error(err)
	}
}
