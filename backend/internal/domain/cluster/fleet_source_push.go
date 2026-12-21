package cluster

import (
	"context"
	"errors"
	"net/url"
	"os"
	"strings"

	"backend/internal/domain/sourcestream"
)

// EdgeSourcePushDestination 只使用本安装已经通过 Fleet HTTPS 核验的 SaaS 身份。
// BusinessEndpoint 是业务节点路由，不可作为持有上报 Bearer 的新目的主机。
func (s *Service) EdgeSourcePushDestination(ctx context.Context, peer string) (string, error) {
	if ctx.Err() != nil {
		return "", ctx.Err()
	}
	connection, err := s.storageConnection()
	if err != nil || connection.CenterType != "cloud" || peer != "center:"+connection.CenterID {
		return "", ErrUnauthorized
	}
	if job, err := s.loadConnectionSwitch(); err == nil {
		if job.State != "ready" || job.CenterID != connection.CenterID || job.NodeID != connection.NodeID {
			return "", ErrUnauthorized
		}
	} else if !errors.Is(err, os.ErrNotExist) {
		return "", ErrUnauthorized
	}
	origin := strings.TrimRight(connection.CenterURL, "/")
	u, err := url.Parse(origin)
	if err != nil || u.Scheme != "https" || u.Hostname() == "" || u.User != nil || u.Path != "" ||
		u.RawPath != "" || u.RawQuery != "" || u.ForceQuery || u.Fragment != "" {
		return "", ErrUnauthorized
	}
	return origin + sourcestream.EdgeSourceEventsPath, nil
}
