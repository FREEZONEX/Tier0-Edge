package cluster

import (
	"context"
	"encoding/json"
	"strings"

	"backend/internal/fleetlink"
)

func httpsProvider() fleetProvider {
	return fleetProvider{
		name: fleetlink.HTTPS,
		data: storageTransport{
			closeIdle: (*Service).closeStoragePagePool,
			send:      (*Service).sendStorageHTTPS,
			window:    (*Service).reuseStoragePageTransport,
		},
	}
}

func (s *Service) sendStorageHTTPS(ctx context.Context, c storageConnection, scope, token string, body []byte, limit int) (json.RawMessage, error) {
	endpoint := strings.TrimRight(c.endpoint(), "/") + "/api/node/v1/fleet/execution/" + strings.ReplaceAll(scope, ".", "/")
	wire := fleetlink.EncodeStorage(ctx, scope, body)
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	var headers map[string]string
	if len(wire) < len(body) {
		headers = map[string]string{"Content-Encoding": "zstd"}
	}
	return s.fleetHTTPHeadersLimit(ctx, endpoint, token, wire, headers, limit)
}
