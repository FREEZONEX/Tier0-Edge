package cluster

import (
	"backend/internal/fleetprotocol"
	"backend/internal/runtimeenv"
	"context"
	"io"
	"net"
	"net/netip"
	"net/url"
	"os"
	"path/filepath"
	"strconv"
	"sync"
	"time"

	"tailscale.com/tsnet"
)

const (
	fleetOverlayPort = "9443"
	fleetEdgeTag     = "tag:tier0-edge"
)

var fleetOverlayPrefix = netip.MustParsePrefix("100.64.0.0/10")

// The Backend Pod owns the overlay transport so its service does not need host
// networking, a route to the host Agent, or a privileged TUN device.
type fleetOverlay struct {
	mu     sync.Mutex
	server *tsnet.Server
	scope  string
	ip     netip.Addr
}

func (o *fleetOverlay) close() {
	o.mu.Lock()
	defer o.mu.Unlock()
	if o.server != nil {
		_ = o.server.Close()
		o.server = nil
		o.ip = netip.Addr{}
	}
}

func isFleetOverlayAddress(address string) bool {
	host, port, err := net.SplitHostPort(address)
	if err != nil || port != fleetOverlayPort {
		return false
	}
	ip, err := netip.ParseAddr(host)
	return err == nil && fleetOverlayPrefix.Contains(ip)
}

func validHeadscaleOrigin(origin string) bool {
	u, err := url.Parse(origin)
	return err == nil && u.Scheme == "https" && u.Hostname() != "" &&
		u.User == nil && u.Path == "" && !u.ForceQuery && u.RawQuery == "" && u.Fragment == ""
}

func (s *Service) joinFleetOverlay(ctx context.Context, origin, id, tag string, key func(context.Context) (string, error)) (string, error) {
	if !runtimeenv.IsK3s() || !validHeadscaleOrigin(origin) || id == "" || s.cfg.IdentityDir == "" ||
		s.cfg.IngressTLSKeyFile == "" || s.cfg.IngressPort < 1 {
		return "", ErrInvalid
	}
	scope := digest([]byte(origin + "\x00" + id + "\x00" + tag))
	o := &s.overlay
	o.mu.Lock()
	defer o.mu.Unlock()
	select {
	case <-s.closed:
		return "", ErrFleetPeerUnavailable
	default:
	}
	if o.server != nil {
		if o.scope != scope {
			return "", ErrInvalid
		}
		return "https://" + net.JoinHostPort(o.ip.String(), fleetOverlayPort), nil
	}

	directory := filepath.Join(s.cfg.IdentityDir, "headscale", scope)
	if err := os.MkdirAll(directory, 0o700); err != nil {
		return "", err
	}
	authKey := ""
	if key != nil {
		var err error
		authKey, err = key(ctx)
		if err != nil {
			return "", err
		}
	} else if _, err := os.Stat(filepath.Join(directory, "tailscaled.state")); err != nil {
		return "", ErrFleetPeerUnavailable
	}
	server := &tsnet.Server{
		Dir: directory, Hostname: "fleet-" + scope[:24], ControlURL: origin,
		AuthKey: authKey, AdvertiseTags: []string{tag},
		UserLogf: func(string, ...any) {},
	}
	// Up waits until a real address is assigned. Do not publish an endpoint
	// when the control plane is unreachable or enrollment is unfinished.
	ctx, cancel := context.WithTimeout(ctx, 20*time.Second)
	defer cancel()
	if _, err := server.Up(ctx); err != nil {
		_ = server.Close()
		return "", ErrFleetPeerUnavailable
	}
	ip, _ := server.TailscaleIPs()
	if !fleetOverlayPrefix.Contains(ip) {
		_ = server.Close()
		return "", ErrFleetPeerUnavailable
	}
	listener, err := server.Listen("tcp", ":"+fleetOverlayPort)
	if err != nil {
		_ = server.Close()
		return "", ErrFleetPeerUnavailable
	}
	o.server, o.scope, o.ip = server, scope, ip
	go forwardFleetOverlay(listener, net.JoinHostPort("127.0.0.1", strconv.Itoa(s.cfg.IngressPort)))
	return "https://" + net.JoinHostPort(ip.String(), fleetOverlayPort), nil
}

func forwardFleetOverlay(listener net.Listener, target string) {
	for {
		incoming, err := listener.Accept()
		if err != nil {
			return
		}
		go func() {
			defer incoming.Close()
			outgoing, err := net.DialTimeout("tcp", target, 5*time.Second)
			if err != nil {
				return
			}
			defer outgoing.Close()
			done := make(chan struct{})
			go func() {
				_, _ = io.Copy(outgoing, incoming)
				_ = outgoing.Close()
				close(done)
			}()
			_, _ = io.Copy(incoming, outgoing)
			_ = incoming.Close()
			<-done
		}()
	}
}

func (s *Service) restoreFleetOverlay(ctx context.Context) {
	s.connectionMu.Lock()
	defer s.connectionMu.Unlock()
	if job, err := s.loadConnectionSwitch(); err == nil && job.State == "cancelled" {
		return
	}
	connection, err := s.storageConnection()
	if err == nil && connection.CenterType == "enterprise" && connection.NetworkMode == fleetprotocol.NetworkModeTailscale && connection.LoginServer != "" {
		_, _ = s.joinFleetOverlay(ctx, connection.LoginServer, connection.NodeID, fleetEdgeTag, nil)
	}
}
