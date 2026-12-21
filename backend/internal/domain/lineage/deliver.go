package lineage

import (
	"bytes"
	"context"
	"crypto/tls"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/netip"
	"strings"
	"time"
	"unicode/utf8"

	"backend/internal/domain/sourcestream"
	"backend/internal/repo"
)

const deliveryTimeout = 15 * time.Second

// ErrAddressNotAllowed reports a catalog address that resolves to a loopback,
// link-local, cloud metadata, platform service or own-interface address.
var ErrAddressNotAllowed = errors.New("the catalog address is not allowed")

// Target is where one event is posted.
type Target struct {
	URL   string
	Token string
}

// Destination posts one OpenLineage event and returns the HTTP status with an
// excerpt of the response body.
type Destination interface {
	Post(ctx context.Context, target Target, body []byte) (int, string, error)
}

// HTTPDestination posts events straight to the catalog. Connections follow
// the address rules of HTTP Sources, and redirects are not followed, so a
// token is only ever sent to the address the administrator entered.
type HTTPDestination struct {
	client  *http.Client
	resolve func(ctx context.Context, host string) ([]netip.Addr, error)
	dial    func(ctx context.Context, network, address string) (net.Conn, error)
}

func NewHTTPDestination() *HTTPDestination {
	d := &HTTPDestination{}
	transport := http.DefaultTransport.(*http.Transport).Clone()
	// A proxy would hide the address the rules have to check.
	transport.Proxy = nil
	transport.DialContext = d.dialContext
	transport.MaxConnsPerHost = 4
	transport.MaxIdleConns = 2
	transport.MaxIdleConnsPerHost = 2
	transport.IdleConnTimeout = time.Minute
	transport.ResponseHeaderTimeout = deliveryTimeout
	transport.MaxResponseHeaderBytes = 32 * 1024
	transport.TLSClientConfig = &tls.Config{MinVersion: tls.VersionTLS12}
	d.client = &http.Client{Transport: transport, Timeout: deliveryTimeout,
		CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }}
	return d
}

func (d *HTTPDestination) dialContext(ctx context.Context, network, address string) (net.Conn, error) {
	host, port, err := net.SplitHostPort(address)
	if err != nil {
		return nil, err
	}
	resolve := d.resolve
	if resolve == nil {
		resolve = func(ctx context.Context, host string) ([]netip.Addr, error) {
			return net.DefaultResolver.LookupNetIP(ctx, "ip", host)
		}
	}
	ips, err := resolve(ctx, host)
	if err != nil {
		return nil, err
	}
	if len(ips) == 0 {
		return nil, fmt.Errorf("%s has no address", host)
	}
	for _, ip := range ips {
		if !sourcestream.OutboundHTTPAddressAllowed(host, ip) {
			return nil, fmt.Errorf("%w: %s resolves to %s", ErrAddressNotAllowed, host, ip.Unmap())
		}
	}
	// Connect to the checked address, not to a second lookup of the name.
	address = net.JoinHostPort(ips[0].Unmap().String(), port)
	if d.dial != nil {
		return d.dial(ctx, network, address)
	}
	return (&net.Dialer{Timeout: 5 * time.Second}).DialContext(ctx, network, address)
}

func (d *HTTPDestination) Post(ctx context.Context, target Target, body []byte) (int, string, error) {
	ctx, cancel := context.WithTimeout(ctx, deliveryTimeout)
	defer cancel()
	request, err := http.NewRequestWithContext(ctx, http.MethodPost, target.URL, bytes.NewReader(body))
	if err != nil {
		return 0, "", err
	}
	request.Header.Set("Content-Type", "application/json")
	request.Header.Set("Accept", "application/json")
	request.Header.Set("User-Agent", "Tier0-OpenLineage")
	if target.Token != "" {
		request.Header.Set("Authorization", "Bearer "+target.Token)
	}
	response, err := d.client.Do(request)
	if err != nil {
		return 0, "", err
	}
	defer response.Body.Close()
	raw, _ := io.ReadAll(io.LimitReader(response.Body, 4096))
	return response.StatusCode, truncate(string(raw), 300), nil
}

// Deliver is the outbox handler. It sends the planned events in order; a
// failed event makes the whole declaration retry with the same run ID.
func (s *Service) Deliver(ctx context.Context, event repo.OutboxEvent) error {
	var payload deliveryPayload
	if err := json.Unmarshal(event.Payload, &payload); err != nil {
		// A payload this module cannot read will never succeed.
		return nil
	}
	stored, err := loadStored(ctx, ctx)
	if err != nil {
		return err
	}
	// Declarations planned for another target or before export was turned off
	// are obsolete; the next synchronization plans the current ones.
	if !stored.Enabled || stored.Scope() != payload.Scope {
		return nil
	}
	target := Target{URL: stored.Endpoint + stored.Path}
	if stored.AuthType == AuthBearer {
		if target.Token, err = s.openToken(stored.TokenSealed); err != nil {
			return err
		}
	}
	for _, runEvent := range payload.Events {
		body, err := json.Marshal(runEvent)
		if err != nil {
			return err
		}
		status, excerpt, err := s.destination.Post(ctx, target, body)
		if err != nil {
			return fmt.Errorf("send %s event: %w", runEvent.EventType, err)
		}
		if status < 200 || status >= 300 {
			return fmt.Errorf("send %s event: target answered HTTP %d %s", runEvent.EventType, status, excerpt)
		}
	}
	return nil
}

func truncate(value string, limit int) string {
	value = strings.TrimSpace(value)
	if utf8.RuneCountInString(value) <= limit {
		return value
	}
	return string([]rune(value)[:limit]) + "…"
}
