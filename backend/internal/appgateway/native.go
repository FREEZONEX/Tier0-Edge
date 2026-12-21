package appgateway

import (
	"context"
	"errors"
	"fmt"
	"net"
	"net/http"
	"net/url"
	"strings"
	"sync"

	"backend/internal/config"
	"backend/internal/repo"
)

// NativeReservation owns sockets until the installation commits. Published
// routes contain App identity, never a candidate's ephemeral address or token.
type NativeReservation struct {
	gateway   *Gateway
	appID     string
	Routes    []repo.AppGatewayRoute
	Port      int
	listeners map[int]net.Listener
	domains   []string
	once      sync.Once
}

func (g *Gateway) BindNativeHandler(handler func(http.ResponseWriter, *http.Request, string)) {
	g.nativeHandler = handler
}
func (g *Gateway) NativeConfig() config.AppGatewayConfig { return g.conf }
func (g *Gateway) NativeReady() bool                     { return g != nil && g.conf.Enabled && g.nativeHandler != nil }

func (g *Gateway) PrepareNative(ctx context.Context, appID, mode string, port int, domains []string) (*NativeReservation, error) {
	r := &NativeReservation{gateway: g, appID: appID, listeners: map[int]net.Listener{}, domains: append([]string{}, domains...)}
	if mode == "" || mode == "path" {
		return r, nil
	}
	if !g.NativeReady() {
		return nil, errors.New("App gateway is unavailable")
	}
	g.nativeMu.Lock()
	defer g.nativeMu.Unlock()
	if g.nativePorts == nil {
		g.nativePorts = map[int]string{}
	}
	if g.nativeDomains == nil {
		g.nativeDomains = map[string]string{}
	}
	all, err := repo.NewAppGatewayRouteRepo(ctx).ListAll(ctx)
	if err != nil {
		return nil, err
	}
	for _, existing := range all {
		if existing.AppID == appID && existing.OwnerKind != "native" {
			return nil, errors.New("App gateway ownership conflict")
		}
	}
	if mode == "subdomain" {
		if len(domains) == 0 {
			return nil, errors.New("App domain is required")
		}
		for _, domain := range domains {
			if g.platformDomain(domain) {
				return nil, errors.New("App domain conflicts with a platform entry")
			}
			if _, busy := g.nativeDomains[domain]; busy {
				return nil, errors.New("App domain is already in use")
			}
			for _, existing := range all {
				if strings.EqualFold(existing.Domain, domain) && (existing.AppID != appID || existing.OwnerKind != "native") {
					return nil, errors.New("App domain is already in use")
				}
			}
			r.Routes = append(r.Routes, repo.AppGatewayRoute{OwnerKind: "native", AppID: appID, AccessMode: "subdomain", Domain: domain})
		}
		for _, domain := range domains {
			g.nativeDomains[domain] = appID
		}
		return r, nil
	}
	if mode != "port" {
		return nil, errors.New("Invalid App access mode")
	}
	if !g.PortModeEnabled() {
		return nil, errors.New("dedicated port access mode is disabled in this deployment")
	}
	if g.conf.PortRangeStart < 1 || g.conf.PortRangeEnd > 65535 || g.conf.PortRangeStart > g.conf.PortRangeEnd {
		return nil, errors.New("App access port is outside the configured range")
	}
	if port != 0 && (port < g.conf.PortRangeStart || port > g.conf.PortRangeEnd) {
		return nil, errors.New("App access port is outside the configured range")
	}
	start, end := port, port
	if port == 0 {
		// An existing automatic allocation stays stable across updates and restarts.
		for _, existing := range all {
			if existing.OwnerKind == "native" && existing.AppID == appID && existing.AccessMode == "port" {
				start = existing.Port
				end = start
				break
			}
		}
		if start == 0 {
			start = g.conf.PortRangeStart
			end = g.conf.PortRangeEnd
		}
	}
	for selected := start; selected <= end; selected++ {
		if _, busy := g.nativePorts[selected]; busy {
			continue
		}
		occupied := false
		for _, existing := range all {
			if existing.Port == selected && (existing.AppID != appID || existing.OwnerKind != "native") {
				occupied = true
				break
			}
		}
		if occupied {
			continue
		}
		g.listenerMu.Lock()
		listener := g.listeners[selected]
		g.listenerMu.Unlock()
		if listener != nil {
			active := g.router.FindByPort(selected)
			if active == nil || active.OwnerKind != "native" || active.AppID != appID {
				continue
			}
		} else {
			g.listenerMu.Lock()
			if g.conf.ListenerScheme == "https" && g.tlsConfig == nil {
				tlsConfig, loadErr := LoadTLSConfig(g.conf.CertPath, g.conf.KeyPath)
				if loadErr != nil {
					g.listenerMu.Unlock()
					return nil, fmt.Errorf("App gateway TLS certificate: %w", loadErr)
				}
				g.tlsConfig = tlsConfig
			}
			g.listenerMu.Unlock()
			listener, err = net.Listen("tcp", fmt.Sprintf(":%d", selected))
			if err != nil {
				continue
			}
			r.listeners[selected] = listener
		}
		g.nativePorts[selected] = appID
		r.Port = selected
		r.Routes = []repo.AppGatewayRoute{{OwnerKind: "native", AppID: appID, AccessMode: "port", Port: selected}}
		return r, nil
	}
	return nil, errors.New("App access port is already in use")
}

func (g *Gateway) platformDomain(domain string) bool {
	for _, value := range []string{g.conf.ExternalHost, g.appConf.Gateway.LaunchpadDomain, g.conf.LoginURL, g.appConf.Cluster.ExternalHTTPBaseURL} {
		if value == "" {
			continue
		}
		if !strings.Contains(value, "://") {
			value = "http://" + value
		}
		parsed, err := url.Parse(value)
		if err == nil && strings.EqualFold(parsed.Hostname(), domain) {
			return true
		}
	}
	return false
}

func (r *NativeReservation) Abort() {
	if r == nil {
		return
	}
	r.once.Do(func() {
		g := r.gateway
		g.nativeMu.Lock()
		defer g.nativeMu.Unlock()
		for port, listener := range r.listeners {
			listener.Close()
			delete(g.nativePorts, port)
		}
		if r.Port > 0 {
			delete(g.nativePorts, r.Port)
		}
		for _, domain := range r.domains {
			delete(g.nativeDomains, domain)
		}
	})
}
func (r *NativeReservation) Publish() {
	if r == nil {
		return
	}
	r.once.Do(func() {
		g := r.gateway
		g.nativeMu.Lock()
		defer g.nativeMu.Unlock()
		oldPorts := []int{}
		g.router.rw.Lock()
		for port, route := range g.router.portRoutes {
			if route.AppID == r.appID && route.OwnerKind == "native" {
				delete(g.router.portRoutes, port)
				oldPorts = append(oldPorts, port)
			}
		}
		for domain, route := range g.router.domainRoutes {
			if route.AppID == r.appID && route.OwnerKind == "native" {
				delete(g.router.domainRoutes, domain)
			}
		}
		for domain, route := range g.router.subdomainRoutes {
			if route.AppID == r.appID && route.OwnerKind == "native" {
				delete(g.router.subdomainRoutes, domain)
			}
		}
		for i := range r.Routes {
			route := r.Routes[i]
			if route.AccessMode == "port" {
				g.router.portRoutes[route.Port] = &route
			} else {
				g.router.domainRoutes[route.Domain] = &route
				if key := g.router.subdomainKey(route.Domain); key != "" {
					g.router.subdomainRoutes[key] = &route
				}
			}
		}
		g.router.rw.Unlock()
		g.listenerMu.Lock()
		for port, listener := range r.listeners {
			g.listeners[port] = listener
			g.serveListener(listener, port)
		}
		for _, port := range oldPorts {
			if port != r.Port {
				if listener := g.listeners[port]; listener != nil {
					listener.Close()
					delete(g.listeners, port)
				}
			}
		}
		g.listenerMu.Unlock()
		if r.Port > 0 {
			delete(g.nativePorts, r.Port)
		}
		for _, domain := range r.domains {
			delete(g.nativeDomains, domain)
		}
	})
}
