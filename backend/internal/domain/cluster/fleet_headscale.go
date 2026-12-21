package cluster

import (
	"backend/internal/fleetprotocol"
	"backend/internal/runtimeenv"
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"net"
	"net/http"
	"net/netip"
	"net/url"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"time"

	"tailscale.com/tsnet"
)

const (
	headscaleAPI     = "http://headscale:8080/api/v1/preauthkey"
	fleetOverlayPort = "9443"
	fleetCenterTag   = "tag:tier0-center"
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

func (s *Service) centerFleetOverlay(ctx context.Context) (string, error) {
	s.mu.Lock()
	identity, err := s.fleetIdentity()
	s.mu.Unlock()
	if err != nil {
		return "", err
	}
	return s.joinFleetOverlay(ctx, s.cfg.HeadscaleOrigin, identity.InstallationID, fleetCenterTag,
		func(ctx context.Context) (string, error) { return s.newHeadscaleKey(ctx, fleetCenterTag) })
}

func (s *Service) restoreFleetOverlay(ctx context.Context) {
	if s.cfg.HeadscaleOrigin != "" {
		_, _ = s.centerFleetOverlay(ctx)
		return
	}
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

func (s *Service) HeadscaleReady() bool {
	s.overlay.mu.Lock()
	defer s.overlay.mu.Unlock()
	return s.overlay.server != nil
}

func (s *Service) newHeadscaleKey(ctx context.Context, tag string) (string, error) {
	if s.cfg.HeadscaleOrigin == "" || !runtimeenv.IsK3s() {
		return "", ErrUnauthorized
	}
	key, err := os.ReadFile(s.cfg.HeadscaleAPIKeyFile)
	if err != nil || strings.TrimSpace(string(key)) == "" {
		return "", errors.New("Headscale administration credentials unavailable")
	}
	userFile, err := os.ReadFile(s.cfg.HeadscaleUserIDFile)
	if err != nil {
		return "", errors.New("Headscale enrollment user unavailable")
	}
	user, err := strconv.ParseUint(strings.TrimSpace(string(userFile)), 10, 64)
	if err != nil || user == 0 {
		return "", errors.New("Headscale enrollment user unavailable")
	}
	payload, err := json.Marshal(map[string]any{
		"user": strconv.FormatUint(user, 10), "reusable": false, "ephemeral": false,
		"expiration": time.Now().UTC().Add(5 * time.Minute).Format(time.RFC3339),
		"aclTags":    []string{tag},
	})
	if err != nil {
		return "", err
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, headscaleAPI, bytes.NewReader(payload))
	if err != nil {
		return "", err
	}
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Authorization", "Bearer "+strings.TrimSpace(string(key)))
	client := &http.Client{
		Timeout:       5 * time.Second,
		Transport:     &http.Transport{},
		CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse },
	}
	defer client.CloseIdleConnections()
	response, err := client.Do(req)
	if err != nil {
		return "", ErrFleetPeerUnavailable
	}
	defer response.Body.Close()
	var result struct {
		PreAuthKey struct {
			Key string `json:"key"`
		} `json:"preAuthKey"`
	}
	if response.StatusCode != http.StatusOK ||
		json.NewDecoder(io.LimitReader(response.Body, 8192)).Decode(&result) != nil || result.PreAuthKey.Key == "" {
		return "", errors.New("Headscale rejected the Fleet enrollment request")
	}
	return result.PreAuthKey.Key, nil
}
