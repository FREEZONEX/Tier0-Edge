package cluster

import (
	"context"
	"net/http"

	"backend/internal/domain/license"
	"backend/internal/fleetlink"
)

func wssProvider() fleetProvider {
	return fleetProvider{
		name: fleetlink.WSS,
		dial: (*Service).dialManagementWSS,
		data: storageTransport{
			send: (*Service).sendStorageWSS, receipt: receiptInline, probe: true,
			stop: func(s *Service) { s.data.close() },
		},
	}
}

func (s *Service) dialManagementWSS(ctx context.Context, channel fleetlink.Channel, target sessionTarget) (fleetlink.Transport, error) {
	if channel != fleetlink.ManagementChannel {
		return nil, ErrInvalid
	}
	tr, _, err := s.newFleetTransport(ctx, target.origin+fleetlink.Path)
	if err != nil {
		return nil, err
	}
	return fleetlink.DialWSS(ctx, target.origin, target.session, tr.TLSClientConfig, tr.DialContext)
}

func (s *Service) FleetSession(w http.ResponseWriter, r *http.Request) {
	if !s.CollaborationEnabled() || !license.Default().IsHost() || !s.acceptsManagement(fleetlink.WSS) {
		http.NotFound(w, r)
		return
	}
	s.management.hub.Upgrade(r.Context(), w, r, s.managementHandler())
}
