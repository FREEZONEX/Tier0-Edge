package main

import (
	"crypto/ed25519"
	"crypto/rand"
	"crypto/tls"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/pem"
	"errors"
	"fmt"
	"math/big"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"time"

	"backend/internal/bootstrap"
	"backend/internal/config"
	"backend/internal/domain/cluster"
	"backend/internal/fleetlink"
	"backend/internal/handler"
	"backend/internal/httpx"
	"backend/internal/infra/privatefs"
	"backend/internal/middleware"
	"backend/internal/runtimeenv"
	"backend/internal/svc"

	"github.com/zeromicro/go-zero/rest"
	"github.com/zeromicro/go-zero/rest/router"
)

// Fleet ingress deliberately has no SPA, gateway, general management, database proxy or
// arbitrary forwarding routes. Route registration comes from the same contract
// as the normal OpenAPI listener. Domain authentication is never bypassed.
func newFleetIngressServer(c config.Config, app *bootstrap.App, ctx *svc.ServiceContext) (*rest.Server, error) {
	port := c.Cluster.IngressPort
	if port == 0 {
		return nil, nil
	}
	if !c.Cluster.CollaborationEnabled || port < 1 || port > 65535 || port == c.Https.Port {
		return nil, fmt.Errorf("invalid or conflicting Fleet ingress listener")
	}
	check := c
	check.Https.Port = port
	if err := config.ValidateHTTPSListener(check); err != nil {
		return nil, err
	}
	conf := c.RestConf
	conf.Port, conf.CertFile, conf.KeyFile = port, "", ""
	if c.Cluster.IngressProtocol != "http" {
		conf.CertFile, conf.KeyFile = c.Cluster.IngressTLSCertFile, c.Cluster.IngressTLSKeyFile
		if conf.KeyFile == "" {
			conf.KeyFile = conf.CertFile
		}
		if err := config.ValidateTLSCert(conf.CertFile, conf.KeyFile); err != nil {
			return nil, fmt.Errorf("Fleet ingress requires verified TLS configuration: %w", err)
		}
	}
	if c.Cluster.IngressHost != "" {
		conf.Host = c.Cluster.IngressHost
	}
	conf.Name += "-fleet"
	conf.Middlewares.Log = false
	server := rest.MustNewServer(conf)
	server.Use(middleware.NewAuditLogMiddleware(app.Audit).Handle)
	handler.RegisterFleetIngressHandlers(server, ctx)
	return server, nil
}

// The two gateways may have different socket peers. Never admit a Fleet
// request using the UI proxy list or an untrusted forwarding header.
func fleetIngressOptions(c config.Config) (func(*http.Server), error) {
	if c.Cluster.IngressProtocol != "http" {
		return func(srv *http.Server) {
			srv.Handler = httpx.FilterProxyHeaders(srv.Handler, c.Gateway.TrustedProxyNetworks())
		}, nil
	}
	proxy := config.GatewayConf{TrustedProxyCIDRs: c.Cluster.IngressTrustedProxyCIDRs, TrustProxyHeaders: true}
	if err := proxy.PrepareTrustedProxies(true); err != nil {
		return nil, errors.New("Fleet HTTP upstream requires explicit FLEET_INGRESS_TRUSTED_PROXY_CIDRS")
	}
	return func(srv *http.Server) {
		next := srv.Handler
		srv.Handler = httpx.FilterProxyHeaders(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if proto := r.Header.Values("X-Forwarded-Proto"); len(proto) != 1 || proto[0] != "https" {
				http.Error(w, "Fleet requires a trusted HTTPS gateway", http.StatusForbidden)
				return
			}
			next.ServeHTTP(w, r)
		}), proxy.TrustedProxyNetworks())
	}, nil
}

// Registration pins the gateway's leaf public key. Only the gateway owns its key.
func validateFleetGateway(c config.ClusterConf) error {
	if !runtimeenv.IsK3s() || c.IngressTLSKeyFile != "" || c.HeadscaleOrigin != "" {
		return errors.New("Fleet HTTP upstream requires direct K3s routing without an application TLS key")
	}
	origin, err := url.Parse(c.NodeAPIBaseURL)
	if err != nil || origin.Scheme != "https" || origin.Hostname() == "" || origin.User != nil ||
		(origin.Path != "" && origin.Path != "/") || origin.RawQuery != "" || origin.Fragment != "" {
		return errors.New("Fleet gateway requires a public HTTPS origin")
	}
	ca, err := os.ReadFile(c.TLSCAFile)
	roots := x509.NewCertPool()
	if err != nil || !roots.AppendCertsFromPEM(ca) {
		return errors.New("Fleet gateway requires a trusted CA bundle")
	}
	raw, err := os.ReadFile(c.IngressTLSCertFile)
	if err != nil {
		return fmt.Errorf("read Fleet gateway certificate: %w", err)
	}
	block, chain := pem.Decode(raw)
	if block == nil || block.Type != "CERTIFICATE" {
		return errors.New("missing Fleet gateway leaf certificate")
	}
	leaf, err := x509.ParseCertificate(block.Bytes)
	if err != nil {
		return err
	}
	intermediates := x509.NewCertPool()
	intermediates.AppendCertsFromPEM(chain)
	_, err = leaf.Verify(x509.VerifyOptions{Roots: roots, Intermediates: intermediates, DNSName: origin.Hostname()})
	return err
}

// The overlay listener uses an installation-owned key, authenticated by signed
// registration, independently of public web TLS and the SSH CA. One PEM file
// makes certificate/key creation atomic and restart-safe.
func prepareFleetIngressTLS(c *config.Config) error {
	switch c.Cluster.IngressProtocol {
	case "", "https":
	case "http":
		if c.Cluster.IngressPort == 0 {
			return errors.New("Fleet HTTP upstream requires a dedicated port")
		}
	default:
		return errors.New("invalid FLEET_INGRESS_PROTOCOL")
	}
	if c.Cluster.IngressPort == 0 {
		return nil
	}
	if !c.Cluster.CollaborationEnabled || c.Cluster.IdentityDir == "" {
		return fmt.Errorf("Fleet ingress identity is not configured")
	}
	if c.Cluster.IngressProtocol == "http" {
		return validateFleetGateway(c.Cluster)
	}
	if c.Cluster.IngressTLSCertFile != "" || c.Cluster.IngressTLSKeyFile != "" {
		if c.Cluster.IngressTLSCertFile == "" || c.Cluster.IngressTLSKeyFile == "" ||
			c.Cluster.TLSCAFile == "" || c.Cluster.NodeAPIBaseURL == "" {
			return fmt.Errorf("managed Fleet ingress requires certificate, key, trust CA and site origin")
		}
		return config.ValidateTLSCert(c.Cluster.IngressTLSCertFile, c.Cluster.IngressTLSKeyFile)
	}
	if err := os.MkdirAll(c.Cluster.IdentityDir, 0700); err != nil {
		return err
	}
	info, err := os.Lstat(c.Cluster.IdentityDir)
	if err != nil || !info.IsDir() || !privatefs.IsPrivate(c.Cluster.IdentityDir, info) {
		return fmt.Errorf("Fleet ingress identity directory permissions invalid")
	}
	path := filepath.Join(c.Cluster.IdentityDir, "ingress.pem")
	if stat, err := os.Lstat(path); err == nil {
		if !stat.Mode().IsRegular() || !privatefs.IsPrivate(path, stat) {
			return fmt.Errorf("Fleet ingress key permissions invalid")
		}
	} else if os.IsNotExist(err) {
		public, key, e := ed25519.GenerateKey(rand.Reader)
		if e != nil {
			return e
		}
		serial, e := rand.Int(rand.Reader, new(big.Int).Lsh(big.NewInt(1), 128))
		if e != nil {
			return e
		}
		template := x509.Certificate{SerialNumber: serial, Subject: pkix.Name{CommonName: "Tier0 Fleet ingress"}, NotBefore: time.Now().Add(-time.Minute), NotAfter: time.Now().AddDate(5, 0, 0), KeyUsage: x509.KeyUsageDigitalSignature, ExtKeyUsage: []x509.ExtKeyUsage{x509.ExtKeyUsageServerAuth}, BasicConstraintsValid: true}
		cert, e := x509.CreateCertificate(rand.Reader, &template, &template, public, key)
		if e != nil {
			return e
		}
		private, e := x509.MarshalPKCS8PrivateKey(key)
		if e != nil {
			return e
		}
		raw := append(pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: cert}), pem.EncodeToMemory(&pem.Block{Type: "PRIVATE KEY", Bytes: private})...)
		file, e := os.CreateTemp(c.Cluster.IdentityDir, ".ingress-*")
		if e != nil {
			return e
		}
		defer os.Remove(file.Name())
		_, w := file.Write(raw)
		syncErr := file.Sync()
		closeErr := file.Close()
		if e = errors.Join(w, syncErr, closeErr); e != nil {
			return e
		}
		if e = os.Rename(file.Name(), path); e != nil {
			return e
		}
	} else {
		return err
	}
	if _, err := tls.LoadX509KeyPair(path, path); err != nil {
		return fmt.Errorf("Fleet ingress certificate unavailable: %w", err)
	}
	c.Cluster.IngressTLSCertFile = path
	return nil
}

// Register under the existing trusted-proxy and TLS entrance filters. The
// upgraded connection must not inherit a REST handler timeout.
func fleetSessionOption(app *bootstrap.App) func(*http.Server) {
	return func(srv *http.Server) {
		next := srv.Handler
		srv.Handler = http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if r.URL.Path == fleetlink.Path || r.URL.Path == fleetlink.DataPath {
				proto := r.Header.Values("X-Forwarded-Proto")
				if r.TLS == nil && (len(proto) != 1 || proto[0] != "https") {
					http.Error(w, "Fleet requires HTTPS", http.StatusForbidden)
					return
				}
				if r.URL.Path == fleetlink.DataPath {
					app.Cluster.FleetDataSession(w, r)
				} else {
					app.Cluster.FleetSession(w, r)
				}
				return
			}
			next.ServeHTTP(w, r)
		})
	}
}

// Use the generated operation handlers including FleetAuth and route
// variables. The link dispatcher selects an exact action before routing.
func bindFleetExecution(server *rest.Server, app *bootstrap.App) {
	local := router.NewRouter()
	audit := middleware.NewAuditLogMiddleware(app.Audit)
	for _, route := range server.Routes() {
		if route.Method != http.MethodPost || !(strings.HasPrefix(route.Path, "/api/node/v1/fleet/execution/") || strings.HasPrefix(route.Path, "/openapi/v1/controls/")) {
			continue
		}
		if err := local.Handle(route.Method, route.Path, audit.Handle(route.Handler)); err != nil {
			panic(err)
		}
	}
	app.Cluster.BindFleetExecution(local)
}

func validateFleetManagement(c config.Config) error {
	return cluster.ValidateFleetTransports(c.Cluster)
}
