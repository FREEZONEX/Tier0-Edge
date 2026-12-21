package appgateway

import (
	"context"
	"crypto/tls"
	"errors"
	"fmt"
	"net"
	"net/http"
	"os"
	"strconv"
	"strings"
	"sync"

	"backend/internal/config"
	"backend/internal/httpx"
	"backend/internal/repo"
	"backend/share/utils"

	"github.com/zeromicro/go-zero/core/logx"
)

// Gateway 应用网关
type Gateway struct {
	conf          config.AppGatewayConfig
	appConf       config.Config
	router        *Router
	tlsConfig     *tls.Config
	listeners     map[int]net.Listener
	listenerMu    sync.Mutex
	nativeHandler func(http.ResponseWriter, *http.Request, string)
	nativeMu      sync.Mutex
	nativePorts   map[int]string
	nativeDomains map[string]string
}

// applyDefaults 补充 YAML 中缺失的默认值，支持环境变量覆盖
func applyDefaults(c config.AppGatewayConfig) config.AppGatewayConfig {
	portModeEnabled := c.IsPortModeEnabled()
	if v := strings.TrimSpace(os.Getenv("APP_GATEWAY_PORT_MODE_ENABLED")); v != "" {
		switch strings.ToLower(v) {
		case "1", "true", "yes", "y", "on":
			portModeEnabled = true
		case "0", "false", "no", "n", "off":
			portModeEnabled = false
		}
	}
	c.PortModeEnabled = &portModeEnabled
	if portModeEnabled {
		if c.PortRangeStart == 0 {
			logx.Infof("[AppGateway] [WARN] PortRangeStart 未配置，使用默认值 30000")
			c.PortRangeStart = 30000
		}
		if c.PortRangeEnd == 0 {
			logx.Infof("[AppGateway] [WARN] PortRangeEnd 未配置，使用默认值 30099")
			c.PortRangeEnd = 30099
		}
	}
	c.DefaultAccessMode = strings.ToLower(strings.TrimSpace(os.ExpandEnv(c.DefaultAccessMode)))
	if c.DefaultAccessMode == "" {
		if portModeEnabled {
			c.DefaultAccessMode = "port"
		} else {
			c.DefaultAccessMode = "path"
		}
	}
	c.Scheme = config.NormalizeAppGatewayScheme(c.Scheme)
	if c.CertPath == "" {
		c.CertPath = "/app/certs/cert.pem"
	}
	if c.KeyPath == "" {
		c.KeyPath = "/app/certs/key.pem"
	}
	if v := os.Getenv("APP_GATEWAY_ENABLED"); v != "" {
		c.Enabled = v == "true" || v == "1"
	}
	if v := os.Getenv("APP_GATEWAY_DOMAIN_SUFFIX"); v != "" {
		c.SubdomainSuffix = v
	}
	if v := os.Getenv("APP_GATEWAY_ACCESS_MODE"); v != "" {
		c.DefaultAccessMode = strings.ToLower(strings.TrimSpace(v))
	}
	if v := os.Getenv("APP_GATEWAY_LOGIN_URL"); v != "" {
		c.LoginURL = v
	}
	if v := os.Getenv("APP_GATEWAY_SKIP_AUTH"); v == "true" || v == "1" {
		c.SkipAuth = true
	}
	if v := os.Getenv("APP_GATEWAY_EXTERNAL_HOST"); v != "" {
		c.ExternalHost = v
	}
	if v := os.Getenv("APP_GATEWAY_EXTERNAL_PORT"); v != "" {
		if port, err := strconv.Atoi(v); err == nil {
			c.ExternalPort = port
		}
	}
	if v := os.Getenv("APP_GATEWAY_SCHEME"); v != "" {
		c.Scheme = config.NormalizeAppGatewayScheme(v)
	}
	if v := os.Getenv("APP_GATEWAY_LISTENER_SCHEME"); v != "" {
		c.ListenerScheme = v
	}
	c.ListenerScheme = config.NormalizeAppGatewayListenerScheme(c.ListenerScheme, c.Scheme)
	return c
}

func NewGateway(c config.Config) *Gateway {
	conf := applyDefaults(c.AppGateway)
	c.AppGateway = conf
	g := &Gateway{
		conf:          conf,
		appConf:       c,
		listeners:     make(map[int]net.Listener),
		nativePorts:   make(map[int]string),
		nativeDomains: make(map[string]string),
	}
	g.router = NewRouterWithSuffix(conf.SubdomainSuffix)
	return g
}

// PortModeEnabled reports whether dedicated port listeners are enabled for this deployment.
func (g *Gateway) PortModeEnabled() bool {
	return g != nil && g.conf.IsPortModeEnabled()
}

// Start 启动应用网关
func (g *Gateway) Start() error {
	if !g.conf.Enabled {
		logx.Info("[AppGateway] 已禁用")
		return nil
	}

	// 从 DB 加载路由表
	if err := g.router.LoadFromDB(context.Background()); err != nil {
		return fmt.Errorf("load App routes: %w", err)
	}
	if err := g.ensurePortTLSConfig(); err != nil {
		return err
	}
	// 按实际路由懒监听端口
	g.startPortListeners()

	logx.Info("[AppGateway] 网关启动完成")
	return nil
}

func (g *Gateway) ensurePortTLSConfig() error {
	g.listenerMu.Lock()
	defer g.listenerMu.Unlock()
	if !g.PortModeEnabled() || g.conf.ListenerScheme != "https" || len(g.router.PortRoutes()) == 0 || g.tlsConfig != nil {
		return nil
	}
	tlsConf, err := LoadTLSConfig(g.conf.CertPath, g.conf.KeyPath)
	if err != nil {
		return fmt.Errorf("load AppGateway port TLS certificate: %w", err)
	}
	g.tlsConfig = tlsConf
	return nil
}

func (g *Gateway) startPortListeners() {
	if !g.PortModeEnabled() {
		return
	}
	for _, route := range g.router.PortRoutes() {
		if err := g.ensureListenerForRoute(route); err != nil {
			logx.Errorf("[AppGateway] 为应用 %s 启动监听失败: %v", route.AppID, err)
			// 单个应用监听失败不应阻塞整个网关启动
		}
	}
}

func (g *Gateway) ensureListenerForRoute(route *repo.AppGatewayRoute) error {
	g.listenerMu.Lock()
	defer g.listenerMu.Unlock()

	if _, ok := g.listeners[route.Port]; ok {
		return nil
	}

	ln, err := net.Listen("tcp", fmt.Sprintf(":%d", route.Port))
	if err != nil {
		return fmt.Errorf("listen on App access port %d: %w", route.Port, err)
	}
	g.serveListener(ln, route.Port)
	g.listeners[route.Port] = ln
	return nil
}

// serveListener 在指定端口启动 HTTP/HTTPS 服务
func (g *Gateway) serveListener(ln net.Listener, port int) {
	handler := httpx.WithHSTS(g, g.appConf.Gateway.HSTSDisabled, g.appConf.Gateway.TrustProxyHeaders)
	handler = httpx.FilterProxyHeaders(handler, g.appConf.Gateway.TrustedProxyNetworks())
	if g.conf.ListenerScheme == "https" {
		tlsListener := tls.NewListener(ln, g.tlsConfig)
		utils.Go(context.Background(), func() {
			logx.Infof("[AppGateway] 监听端口 %d (HTTPS)", port)
			if err := http.Serve(tlsListener, handler); err != nil && !errors.Is(err, net.ErrClosed) && !errors.Is(err, http.ErrServerClosed) {
				logx.Errorf("[AppGateway] 端口 %d 服务停止: %v", port, err)
			}
		})
		return
	}

	utils.Go(context.Background(), func() {
		logx.Infof("[AppGateway] 监听端口 %d (HTTP)", port)
		if err := http.Serve(ln, handler); err != nil && !errors.Is(err, net.ErrClosed) && !errors.Is(err, http.ErrServerClosed) {
			logx.Errorf("[AppGateway] 端口 %d 服务停止: %v", port, err)
		}
	})
}

// stopListener 关闭某个端口的监听
func (g *Gateway) stopListener(port int) {
	g.listenerMu.Lock()
	defer g.listenerMu.Unlock()

	if ln, ok := g.listeners[port]; ok {
		_ = ln.Close()
		delete(g.listeners, port)
	}
}

func (g *Gateway) Close() {
	g.listenerMu.Lock()
	defer g.listenerMu.Unlock()
	for port, listener := range g.listeners {
		_ = listener.Close()
		delete(g.listeners, port)
	}
}

// MatchesDomainHost reports whether the main listener should dispatch this
// Host to AppGateway. Persisted exact domains remain routable even when the
// configured suffix or the default access mode changes.
func (g *Gateway) MatchesDomainHost(host string) bool {
	if g == nil || !g.conf.Enabled {
		return false
	}
	if g.matchesSubdomainHost(host) {
		return true
	}
	return g.router != nil && g.router.FindByDomain(host) != nil
}

// matchesSubdomainHost 判断 host 是否匹配通配父域后缀
func (g *Gateway) matchesSubdomainHost(host string) bool {
	h := host
	if strings.Contains(h, ":") {
		if hh, _, err := net.SplitHostPort(h); err == nil {
			h = hh
		}
	}
	suffix := g.conf.SubdomainSuffix
	if suffix == "" {
		return false
	}
	if !strings.HasSuffix(h, "."+suffix) {
		return false
	}
	sub := strings.TrimSuffix(h, "."+suffix)
	if sub == "" || strings.Contains(sub, ".") {
		return false
	}
	return true
}

func (g *Gateway) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	route := g.resolveRoute(r)
	if route == nil || route.OwnerKind != "native" {
		http.NotFound(w, r)
		return
	}
	if g.nativeHandler == nil {
		http.Error(w, "Native App runtime is unavailable", http.StatusServiceUnavailable)
		return
	}
	g.nativeHandler(w, r, route.AppID)
}

// resolveRoute 根据请求解析路由
func (g *Gateway) resolveRoute(r *http.Request) *repo.AppGatewayRoute {
	// Native listeners bind identity to their actual local socket. A forged
	// Host port on another listener cannot select a different App.
	if address, ok := r.Context().Value(http.LocalAddrContextKey).(net.Addr); ok {
		if _, localPort, e := net.SplitHostPort(address.String()); e == nil {
			port, _ := strconv.Atoi(localPort)
			if route := g.router.FindByPort(port); route != nil && route.OwnerKind == "native" {
				if _, requested, e := net.SplitHostPort(r.Host); e == nil && requested != localPort {
					return nil
				}
				return route
			}
		}
	}
	// 尝试从域名查路由
	host := r.Host
	if strings.Contains(host, ":") {
		host, _, _ = net.SplitHostPort(host)
	}
	return g.router.FindByDomain(strings.ToLower(host))
}
