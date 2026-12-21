// Package onboard exposes only the device onboarding capability over an
// explicitly configured Unix socket. It is never mounted on the public server.
package onboard

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"time"

	"backend/internal/domain/cluster"
)

type Service interface {
	OnboardIdentity(context.Context) (cluster.OnboardIdentity, error)
	OnboardStatus(context.Context) (*cluster.OnboardStatus, error)
	OnboardConnect(context.Context, cluster.OnboardConnectionRequest) (*cluster.OnboardStatus, error)
}

type Server struct {
	http    *http.Server
	cleanup func()
}

func Start(path, origin string, service Service) (*Server, error) {
	if path == "" {
		return nil, nil
	}
	if service == nil || cluster.ValidateOnboardOrigin(origin) != nil {
		return nil, errors.New("invalid Edge onboarding configuration")
	}
	listener, cleanup, err := listen(path)
	if err != nil {
		return nil, err
	}
	server := &http.Server{Handler: handler(service), ReadHeaderTimeout: 3 * time.Second, ReadTimeout: 5 * time.Second, WriteTimeout: 30 * time.Second, IdleTimeout: 5 * time.Second, MaxHeaderBytes: 4096}
	result := &Server{http: server, cleanup: cleanup}
	go func() { _ = server.Serve(listener) }()
	return result, nil
}

func (s *Server) Close() {
	if s == nil {
		return
	}
	_ = s.http.Close()
	s.cleanup()
}

func handler(service Service) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		w.Header().Set("Cache-Control", "no-store")
		if r.URL.RawQuery != "" {
			failure(w, http.StatusBadRequest, "ONBOARD_INVALID_REQUEST")
			return
		}
		ctx, cancel := context.WithTimeout(r.Context(), 25*time.Second)
		defer cancel()
		var value any
		var err error
		status := http.StatusOK
		switch {
		case r.Method == http.MethodGet && r.URL.Path == "/v1/identity":
			value, err = service.OnboardIdentity(ctx)
		case r.Method == http.MethodGet && r.URL.Path == "/v1/status":
			value, err = service.OnboardStatus(ctx)
		case r.Method == http.MethodPost && r.URL.Path == "/v1/connection":
			r.Body = http.MaxBytesReader(w, r.Body, 16*1024)
			decoder := json.NewDecoder(r.Body)
			decoder.DisallowUnknownFields()
			var request cluster.OnboardConnectionRequest
			if decoder.Decode(&request) != nil || decoder.Decode(new(any)) != io.EOF {
				failure(w, http.StatusBadRequest, "ONBOARD_INVALID_REQUEST")
				return
			}
			value, err = service.OnboardConnect(ctx, request)
			status = http.StatusAccepted
		default:
			failure(w, http.StatusNotFound, "ONBOARD_NOT_FOUND")
			return
		}
		if err != nil {
			code, status := errorCode(err)
			failure(w, status, code)
			return
		}
		w.WriteHeader(status)
		_ = json.NewEncoder(w).Encode(value)
	})
}

// Error text can contain a remote endpoint or credential: emit an allowlist only.
func errorCode(err error) (string, int) {
	switch {
	case errors.Is(err, cluster.ErrOnboardScope):
		return "ONBOARD_SCOPE_MISMATCH", http.StatusForbidden
	case errors.Is(err, cluster.ErrOnboardBinding):
		return "ONBOARD_BINDING_CONFLICT", http.StatusConflict
	case errors.Is(err, cluster.ErrInvalid):
		return "ONBOARD_INVALID_REQUEST", http.StatusBadRequest
	case errors.Is(err, cluster.ErrUnauthorized):
		return "ONBOARD_CREDENTIAL_REJECTED", http.StatusForbidden
	case errors.Is(err, cluster.ErrHostCannotConnect):
		return "ONBOARD_UNSUPPORTED", http.StatusConflict
	case errors.Is(err, cluster.ErrFleetPeerUnavailable), errors.Is(err, context.DeadlineExceeded):
		return "ONBOARD_CLOUD_UNAVAILABLE", http.StatusBadGateway
	default:
		return "ONBOARD_BACKEND_UNAVAILABLE", http.StatusServiceUnavailable
	}
}

func failure(w http.ResponseWriter, status int, code string) {
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(map[string]any{"error": map[string]string{"code": code}})
}
