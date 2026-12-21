package sourcestream

import (
	"context"
	"net/url"
	"strings"
	"time"
)

// OPCDAServer is one OPC DA server enumerated through OPCEnum.
type OPCDAServer struct {
	CLSID    string `json:"clsid"`
	ProgID   string `json:"progId,omitempty"`
	UserType string `json:"userType,omitempty"`
}

// OPCDAServers lists OPC DA servers registered on the target Windows host.
// Credentials are used only for the remote OPCEnum DCOM activation.
func (s *Service) OPCDAServers(ctx context.Context, endpoint, username, secret string, timeoutMs int) ([]OPCDAServer, error) {
	u, err := url.Parse(endpoint)
	if err != nil || len(endpoint) > 2048 || u.Scheme != "opcda" || u.Hostname() == "" || u.Port() != "" || (u.Path != "" && u.Path != "/") || u.User != nil || u.RawQuery != "" || u.Fragment != "" {
		return nil, invalid("endpoint", "invalidEndpoint")
	}
	if strings.TrimSpace(username) == "" || len(username) > 1024 || secret == "" || len(secret) > 65536 {
		return nil, invalid("credentials", "invalid")
	}
	if timeoutMs < 100 || timeoutMs > 10000 {
		return nil, invalid("timeoutMs", "outOfRange")
	}
	runtime, ok := s.runtime.(interface {
		OPCDAServers(context.Context, string, string, string, time.Duration) ([]OPCDAServer, error)
	})
	if !ok {
		return nil, ErrUnavailable
	}
	bounded, cancel := context.WithTimeout(ctx, time.Duration(timeoutMs)*time.Millisecond)
	defer cancel()
	return runtime.OPCDAServers(bounded, endpoint, username, secret, time.Duration(timeoutMs)*time.Millisecond)
}

// OPCDAServersForSource enumerates OPC DA servers with the saved credentials of
// an existing OPC DA Source without exposing them to the caller.
func (s *Service) OPCDAServersForSource(ctx context.Context, id int64, timeoutMs int) ([]OPCDAServer, error) {
	if timeoutMs < 100 || timeoutMs > 10000 {
		return nil, invalid("timeoutMs", "outOfRange")
	}
	def, credential, _, err := s.connection(ctx, id, nil)
	if err != nil {
		return nil, err
	}
	if def.Protocol != OPCDA {
		return nil, invalid("id", "opcdaSourceRequired")
	}
	return s.OPCDAServers(ctx, def.Endpoint, credential.Username, credential.Secret, timeoutMs)
}
