package cluster

import (
	"context"
	"net/http"
	"strings"
	"time"

	"backend/internal/domain/license"
	"backend/internal/fleetlink"
	"github.com/gorilla/websocket"
)

var dataLimits = fleetlink.DataLimits{Request: maxStorageRequestBytes, Response: collectionReceiptResponseBytes, Window: storageWindowMax}

type dataBindingKey struct{}
type dataBinding struct {
	node, installation string
	registered         int64
}

func (b dataBinding) matches(c FleetServiceClaims) bool {
	return b.node == c.Subject && b.installation == c.InstallationID && b.registered == c.RegisteredAt
}

func dataPath(scope string) string {
	switch scope {
	case "storage.definition":
		return "/api/node/v1/fleet/execution/storage/definition"
	case "storage.target":
		return "/api/node/v1/fleet/execution/storage/target"
	default:
		return ""
	}
}

// The first resource token admits an authenticated installation, never the
// entire connection's traffic. Every subsequent message goes through the
// generated Fleet handlers and their current per-resource grant checks.
func (s *Service) dataBinding(ctx context.Context, token string) (dataBinding, error) {
	claims, err := s.verifyStorageToken(ctx, token, "", "")
	if err != nil {
		return dataBinding{}, err
	}
	if claims.Subject == "" || claims.RegisteredAt <= 0 {
		return dataBinding{}, ErrUnauthorized
	}
	return dataBinding{claims.Subject, claims.InstallationID, claims.RegisteredAt}, nil
}

func (s *Service) FleetDataSession(w http.ResponseWriter, r *http.Request) {
	if !s.CollaborationEnabled() || !license.Default().IsHost() || s.fleetExecution.Load() == nil {
		http.NotFound(w, r)
		return
	}
	token, ok := strings.CutPrefix(r.Header.Get("Authorization"), "Bearer ")
	if !ok || len(r.Header.Values("Authorization")) != 1 || r.Method != http.MethodGet || r.URL.RawQuery != "" || r.Header.Get("Origin") != "" || !websocket.IsWebSocketUpgrade(r) {
		http.Error(w, "Fleet data unavailable", http.StatusForbidden)
		return
	}
	ctx, cancel := context.WithTimeout(r.Context(), 5*time.Second)
	b, err := s.dataBinding(ctx, token)
	cancel()
	if err != nil {
		http.Error(w, "Fleet data unavailable", http.StatusForbidden)
		return
	}
	r = r.WithContext(context.WithValue(r.Context(), dataBindingKey{}, b))
	s.data.server.Upgrade(w, r, b.node, dataLimits, s.dispatchData)
}

func (s *Service) dispatchData(ctx context.Context, scope, token string, body []byte) fleetlink.Result {
	// A registration without any synchronized Collections can still verify
	// the selected socket end to end. This request cannot mutate a definition.
	if scope == "storage.probe" {
		if _, err := s.VerifyFleetServiceToken(ctx, token, "storage.definition", "node"); err == nil && string(body) == "{}" {
			return fleetlink.Result{Status: http.StatusOK, Body: []byte(`{"code":200,"data":true}`)}
		}
		return managementError(http.StatusForbidden, "FLEET_UNAUTHORIZED")
	}
	path := dataPath(scope)
	if path == "" {
		return managementError(http.StatusForbidden, "FLEET_UNAUTHORIZED")
	}
	return s.dispatchFleetExecution(ctx, path, fleetlink.Request{Token: token, Body: body, Scope: scope}, dataLimits.Response)
}
