package streamexecutor

import (
	"crypto/tls"
	"crypto/x509"
	"errors"
	"net"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"time"
	"unicode"

	"backend/internal/streamexec"
)

func validateHTTPSToken(token string) error {
	if len(token) < 32 || len(token) > 4096 || strings.IndexFunc(token, func(r rune) bool { return unicode.IsSpace(r) || unicode.IsControl(r) }) >= 0 {
		return errors.New("Stream executor HTTPS requires a token of 32 to 4096 non-whitespace characters")
	}
	return nil
}

// NewHTTPS preserves the private execution protocol with one prebuilt slot per
// comma-separated origin. When the list dials by address, the certificate is
// still verified against the first DNS origin.
func NewHTTPS(endpoint, caFile, token string, tlsServerName ...string) (*Client, error) {
	return NewHTTPSWithSlots(endpoint, caFile, token, 1, tlsServerName...)
}

// NewHTTPSWithSlots lets one Kubernetes Service own multiple independent HTTPS
// connections. Each connection remains pinned to one backend Pod, while scoped
// work can be distributed across the Service's replicas without enumerating
// transient Pod addresses.
func NewHTTPSWithSlots(endpoint, caFile, token string, serviceSlots int, tlsServerName ...string) (*Client, error) {
	origins := strings.Split(endpoint, ",")
	if len(origins) == 0 || len(origins) > maxExecutorSlots {
		return nil, errors.New("Stream executor HTTPS requires 1 to 128 origins")
	}
	if serviceSlots < 1 || serviceSlots > maxExecutorSlots {
		return nil, errors.New("Stream executor HTTPS service slots must be between 1 and 128")
	}
	if serviceSlots > 1 && len(origins) != 1 {
		return nil, errors.New("Stream executor HTTPS service slots require exactly one origin")
	}
	if err := validateHTTPSToken(token); err != nil {
		return nil, err
	}
	if !filepath.IsAbs(caFile) {
		return nil, errors.New("Stream executor HTTPS requires an absolute CA file path")
	}
	pem, err := os.ReadFile(caFile)
	if err != nil {
		return nil, errors.New("cannot read Stream executor HTTPS CA file")
	}
	roots := x509.NewCertPool()
	if !roots.AppendCertsFromPEM(pem) {
		return nil, errors.New("invalid Stream executor HTTPS CA file")
	}
	bases := make([]*url.URL, 0, len(origins))
	names := map[int]string{}
	serverName := ""
	if len(tlsServerName) > 0 {
		serverName = strings.TrimSpace(tlsServerName[0])
	}
	seen := map[string]bool{}
	for _, origin := range origins {
		origin = strings.TrimSpace(origin)
		if origin == "" || seen[origin] {
			return nil, errors.New("Stream executor HTTPS origins must be unique")
		}
		seen[origin] = true
		base, err := url.Parse(origin)
		if err != nil || base.Scheme != "https" || base.Host == "" || base.Hostname() == "" || base.User != nil || (base.Path != "" && base.Path != "/") || base.RawQuery != "" || base.ForceQuery || base.Fragment != "" || base.Opaque != "" {
			return nil, errors.New("Stream executor HTTPS requires absolute HTTPS origins without credentials, path, query or fragment")
		}
		if net.ParseIP(base.Hostname()) == nil {
			if serverName == "" {
				serverName = base.Hostname()
			}
			names[len(bases)] = base.Hostname()
		}
		bases = append(bases, base)
	}
	slotBases := make([]*url.URL, 0, len(bases)*serviceSlots)
	slotNames := make([]string, 0, len(bases)*serviceSlots)
	for index, base := range bases {
		for range serviceSlots {
			slotBases = append(slotBases, base)
			slotNames = append(slotNames, names[index])
		}
	}
	client := &Client{available: make([]uint64, (len(slotBases)+63)/64), admission: make(chan struct{}, len(slotBases)*3), poolChanged: make(chan struct{}), routes: map[string]int{}, initialized: map[string]bool{}}
	for index, base := range slotBases {
		tlsConfig := &tls.Config{RootCAs: roots, MinVersion: tls.VersionTLS12, NextProtos: []string{"http/1.1"}}
		if slotNames[index] != "" {
			tlsConfig.ServerName = slotNames[index]
		} else if serverName != "" {
			tlsConfig.ServerName = serverName
		}
		transport := &http.Transport{
			DialContext:         (&net.Dialer{Timeout: 5 * time.Second, KeepAlive: 30 * time.Second}).DialContext,
			TLSClientConfig:     tlsConfig,
			TLSHandshakeTimeout: 5 * time.Second,
			TLSNextProto:        map[string]func(string, *tls.Conn) http.RoundTripper{},
			MaxConnsPerHost:     1,
			IdleConnTimeout:     10 * time.Second,
		}
		newClient := func(tr *http.Transport, timeout time.Duration) *http.Client {
			return &http.Client{Transport: &httpsTransport{base: base, token: token, transport: tr}, Timeout: timeout,
				CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }}
		}
		client.slots = append(client.slots, newClient(transport, streamexec.MaxExecutorTransportTimeout))
		client.health = append(client.health, newClient(transport.Clone(), time.Second))
		client.available[index/64] |= 1 << (index % 64)
	}
	client.http = client.slots[0]
	return client, nil
}

type httpsTransport struct {
	base      *url.URL
	token     string
	transport *http.Transport
}

func (t *httpsTransport) RoundTrip(request *http.Request) (*http.Response, error) {
	// Clone keeps context/httptrace and the streaming Body without buffering or
	// replay. The execution methods retain their existing unknown-result fences.
	forward := request.Clone(request.Context())
	forward.URL.Scheme, forward.URL.Host = t.base.Scheme, t.base.Host
	forward.Host = t.base.Host
	forward.Header.Set("Authorization", "Bearer "+t.token)
	return t.transport.RoundTrip(forward)
}

func (t *httpsTransport) CloseIdleConnections() { t.transport.CloseIdleConnections() }
