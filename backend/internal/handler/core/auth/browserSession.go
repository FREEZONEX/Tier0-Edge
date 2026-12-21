package auth

import (
	"net/http"
	"time"

	respx "backend/internal/httpx"
	"backend/internal/svc"
	"backend/internal/types"
)

func setLoginSession(w http.ResponseWriter, r *http.Request, c *svc.ServiceContext, envelope *types.Envelope) error {
	login, ok := envelope.Data.(types.LoginResp)
	if !ok || login.Token == "" {
		return respx.NewHTTPError(http.StatusInternalServerError, "invalid login session")
	}
	expires, err := time.Parse(time.RFC3339, login.SessionExpireAt)
	if err != nil {
		return respx.NewHTTPError(http.StatusInternalServerError, "invalid login session expiry")
	}
	respx.SetBrowserSession(w, login.Token, expires, respx.BrowserSessionSecure(r, c.Config.AppGateway.Scheme))
	return nil
}
