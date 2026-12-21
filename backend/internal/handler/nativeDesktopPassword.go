package handler

import (
	_ "embed"
	"encoding/json"
	"errors"
	"mime"
	"net/http"
	"strings"

	"backend/internal/domain/iam"
)

//go:embed nativeDesktopPassword.html
var nativePasswordPage []byte

func (d *nativeDesktop) passwordPage(w http.ResponseWriter, _ *http.Request) {
	w.Header().Set("Content-Type", "text/html; charset=utf-8")
	w.Header().Set("Content-Security-Policy", "default-src 'none'; style-src 'unsafe-inline'; script-src 'unsafe-inline'; connect-src 'self'; img-src 'self'; frame-ancestors 'none'; base-uri 'none'; form-action 'none'")
	_, _ = w.Write(nativePasswordPage)
}

func (d *nativeDesktop) setPassword(w http.ResponseWriter, r *http.Request) {
	// An ordinary admin session does not authorize a reset without the old password.
	token, ok := strings.CutPrefix(r.Header.Get("Authorization"), "Bearer ")
	if !ok || token == "" || r.Header.Get("Origin") != d.origin {
		w.WriteHeader(http.StatusForbidden)
		return
	}
	mediaType, _, _ := mime.ParseMediaType(r.Header.Get("Content-Type"))
	var input struct {
		Password string `json:"password"`
	}
	body := json.NewDecoder(http.MaxBytesReader(w, r.Body, 1024))
	body.DisallowUnknownFields()
	if mediaType != "application/json" || body.Decode(&input) != nil {
		w.WriteHeader(http.StatusBadRequest)
		return
	}
	d.mu.Lock()
	valid := d.password.matches(token)
	if valid {
		d.password = nativeTicket{}
	}
	d.mu.Unlock()
	if !valid {
		w.WriteHeader(http.StatusForbidden)
		return
	}
	err := d.ctx.App.IAM.SetNativeAdminPassword(r.Context(), input.Password)
	switch {
	case errors.Is(err, iam.ErrInvalidPassword):
		w.WriteHeader(http.StatusBadRequest)
	case err != nil:
		w.WriteHeader(http.StatusServiceUnavailable)
	default:
		w.WriteHeader(http.StatusNoContent)
	}
}
