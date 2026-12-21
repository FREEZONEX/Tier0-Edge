package sourcestream

import (
	"context"
	"net/url"
	"time"
)

type OPCUAEndpointSecurity struct {
	Endpoint       string `json:"endpoint"`
	SecurityMode   string `json:"securityMode"`
	SecurityPolicy string `json:"securityPolicy"`
}

func (s *Service) OPCUAEndpoints(ctx context.Context, endpoint string) (OPCUAEndpointSecurity, error) {
	u, err := url.Parse(endpoint)
	if err != nil || len(endpoint) > 2048 || u.Scheme != "opc.tcp" || u.Hostname() == "" || u.User != nil || u.RawQuery != "" || u.Fragment != "" {
		return OPCUAEndpointSecurity{}, invalid("endpoint", "invalidEndpoint")
	}
	runtime, ok := s.runtime.(interface {
		OPCUAEndpoints(context.Context, string) (OPCUAEndpointSecurity, error)
	})
	if !ok {
		return OPCUAEndpointSecurity{}, opcuaCheckFailure(ErrUnavailable)
	}
	bounded, cancel := context.WithTimeout(ctx, 10*time.Second)
	defer cancel()
	result, err := runtime.OPCUAEndpoints(bounded, endpoint)
	return result, opcuaCheckFailure(err)
}
