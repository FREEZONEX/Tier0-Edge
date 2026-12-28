package sourcestream

import (
	"bytes"
	"context"
	"crypto/tls"
	"crypto/x509"
	"encoding/json"
	"errors"
	"io"
	"net"
	"net/http"
	"net/url"
	"os"
	"strings"
	"sync"
	"time"

	"github.com/zeromicro/go-zero/core/metric"
)

const (
	edgeSubscriptionPushMode = "http-v1"
	EdgeSourceEventsPath     = "/api/node/v1/fleet/edge-source/events"
	edgePushWorkers          = 8
	edgePushQueueMessages    = 32
	edgePushQueueBytes       = 1 << 20
	edgePushRequestTimeout   = 10 * time.Second
	edgePushConnectTimeout   = 2 * time.Second
)

var edgePushDeliveryCount = metric.NewCounterVec(&metric.CounterVecOpts{
	Namespace: "tier0", Subsystem: "source", Name: "edge_http_delivery_total",
	Help: "Edge source HTTP event delivery outcomes", Labels: []string{"result"},
})

// EdgeSourcePushDestination 由本地 Fleet 身份装配；请求参数不能提供目标主机。
type EdgeSourcePushDestination func(context.Context, string) (string, error)

type edgeSourceDelivery struct {
	peer, endpoint, token string
	expires               time.Time
}
type edgeSourceMessage struct{ body []byte }
type edgeSourcePushLane struct {
	sub                  *edgeSubscription
	ctx                  context.Context
	queue                []edgeSourceMessage
	bytes                int
	busy, queued, closed bool
}
type edgeSourcePublisher struct {
	resolve     EdgeSourcePushDestination
	client      *http.Client
	frameClient *http.Client
	clientMu    sync.Mutex
	caFile      string
	ctx         context.Context
	cancel      context.CancelFunc
	workers     sync.WaitGroup
	mu          sync.Mutex
	closed      bool
	lanes       map[*edgeSourcePushLane]struct{}
	ready       []*edgeSourcePushLane
	wake        chan struct{}
}

// ConfigureEdgeSourcePush 装配所有安装方式共用的 Backend 发送入口。
// Fleet Agent 不接触事件、凭据或业务 payload。
func (s *Service) ConfigureEdgeSourcePush(resolve EdgeSourcePushDestination, caFile string) error {
	if resolve == nil || s.edgeSourcePush != nil {
		return ErrUnavailable
	}
	ctx, cancel := context.WithCancel(context.Background())
	p := &edgeSourcePublisher{resolve: resolve, caFile: caFile,
		ctx: ctx, cancel: cancel, lanes: map[*edgeSourcePushLane]struct{}{}, wake: make(chan struct{}, 1)}
	s.edgeSourcePush = p
	for range edgePushWorkers {
		p.workers.Go(p.run)
	}
	return nil
}

// 只有已认证的云端订阅需要此 client；缺少中心、CA 或公网根不能阻止普通安装启动。
func (p *edgeSourcePublisher) httpClient(frames bool) (*http.Client, error) {
	p.clientMu.Lock()
	defer p.clientMu.Unlock()
	client, timeout := &p.client, edgePushRequestTimeout
	if frames {
		client, timeout = &p.frameClient, edgeCameraUploadTimeout
	}
	if *client != nil {
		return *client, nil
	}
	roots, err := x509.SystemCertPool()
	if err != nil {
		roots = x509.NewCertPool()
	}
	if p.caFile != "" {
		pem, err := os.ReadFile(p.caFile)
		if err != nil || !roots.AppendCertsFromPEM(pem) {
			return nil, errors.New("Edge source TLS CA unavailable")
		}
	}
	transport := http.DefaultTransport.(*http.Transport).Clone()
	transport.DialContext = (&net.Dialer{Timeout: edgePushConnectTimeout, KeepAlive: 30 * time.Second}).DialContext
	transport.TLSClientConfig = &tls.Config{MinVersion: tls.VersionTLS12, RootCAs: roots}
	transport.TLSHandshakeTimeout = edgePushConnectTimeout
	transport.ResponseHeaderTimeout = timeout
	transport.MaxConnsPerHost, transport.MaxIdleConnsPerHost = edgePushWorkers, edgePushWorkers
	transport.MaxIdleConns = edgePushWorkers
	transport.IdleConnTimeout = 90 * time.Second
	*client = &http.Client{Transport: transport, Timeout: timeout,
		CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }}
	return *client, nil
}

func (p *edgeSourcePublisher) delivery(ctx context.Context, peer string, req EdgeSubscriptionRequest) (edgeSourceDelivery, error) {
	var delivery edgeSourceDelivery
	if req.DeliveryToken == "" || len(req.DeliveryToken) > 8192 || strings.ContainsAny(req.DeliveryToken, "\r\n\t ") {
		return delivery, ErrForbidden
	}
	now := time.Now()
	expires := time.UnixMilli(req.DeliveryExpiresAt)
	if !expires.After(now) || expires.After(now.Add(edgeSubscriptionLease+30*time.Second)) {
		return delivery, ErrForbidden
	}
	endpoint, err := p.resolve(ctx, peer)
	u, parseErr := url.Parse(endpoint)
	if err != nil || parseErr != nil || u.Scheme != "https" || u.Hostname() == "" || u.User != nil ||
		u.Path != EdgeSourceEventsPath || u.RawPath != "" || u.RawQuery != "" || u.ForceQuery || u.Fragment != "" {
		return delivery, ErrForbidden
	}
	return edgeSourceDelivery{peer: peer, endpoint: endpoint, token: req.DeliveryToken, expires: expires}, nil
}

func (p *edgeSourcePublisher) register(ctx context.Context, sub *edgeSubscription) (*edgeSourcePushLane, error) {
	p.mu.Lock()
	defer p.mu.Unlock()
	if p.closed || len(p.lanes) >= 128 {
		return nil, ErrUnavailable
	}
	lane := &edgeSourcePushLane{sub: sub, ctx: ctx}
	p.lanes[lane] = struct{}{}
	return lane, nil
}

func (p *edgeSourcePublisher) signal() {
	select {
	case p.wake <- struct{}{}:
	default:
	}
}

// 调用者持有 sub.mu；队满拒绝新事件，保持原 push 的序号递增和有损语义。
func (p *edgeSourcePublisher) publish(lane *edgeSourcePushLane, event EdgeSubscriptionEvent) bool {
	body, err := json.Marshal(event)
	if err != nil {
		return false
	}
	p.mu.Lock()
	defer p.mu.Unlock()
	if p.closed || lane.closed || lane.ctx.Err() != nil || len(lane.queue) >= edgePushQueueMessages || lane.bytes+len(body) > edgePushQueueBytes {
		return false
	}
	lane.queue = append(lane.queue, edgeSourceMessage{body: body})
	lane.bytes += len(body)
	if !lane.busy && !lane.queued {
		lane.queued = true
		p.ready = append(p.ready, lane)
		p.signal()
	}
	return true
}

func (p *edgeSourcePublisher) next() (*edgeSourcePushLane, edgeSourceMessage, bool) {
	for {
		p.mu.Lock()
		if p.closed {
			p.mu.Unlock()
			return nil, edgeSourceMessage{}, false
		}
		if len(p.ready) != 0 {
			lane := p.ready[0]
			p.ready[0] = nil
			p.ready = p.ready[1:]
			lane.queued, lane.busy = false, true
			message := lane.queue[0]
			lane.queue[0] = edgeSourceMessage{}
			lane.queue = lane.queue[1:]
			lane.bytes -= len(message.body)
			if len(p.ready) != 0 {
				p.signal()
			}
			p.mu.Unlock()
			return lane, message, true
		}
		p.mu.Unlock()
		select {
		case <-p.ctx.Done():
			return nil, edgeSourceMessage{}, false
		case <-p.wake:
		}
	}
}

func (p *edgeSourcePublisher) run() {
	for {
		lane, message, ok := p.next()
		if !ok {
			return
		}
		result := p.send(lane, message)
		if result != "accepted" {
			lane.sub.mu.Lock()
			lane.sub.dropped++
			lane.sub.mu.Unlock()
		}
		edgePushDeliveryCount.Inc(result)
		p.mu.Lock()
		lane.busy = false
		if !p.closed && !lane.closed && len(lane.queue) != 0 {
			lane.queued = true
			p.ready = append(p.ready, lane)
			p.signal()
		}
		p.mu.Unlock()
	}
}

func (p *edgeSourcePublisher) send(lane *edgeSourcePushLane, message edgeSourceMessage) string {
	lane.sub.mu.Lock()
	delivery, lease := lane.sub.delivery, lane.sub.expires
	lane.sub.mu.Unlock()
	if lane.ctx.Err() != nil || !time.Now().Before(lease) || !time.Now().Before(delivery.expires) {
		return "expired_or_stopped"
	}
	deadline := time.Now().Add(edgePushRequestTimeout)
	if lease.Before(deadline) {
		deadline = lease
	}
	if delivery.expires.Before(deadline) {
		deadline = delivery.expires
	}
	ctx, cancel := context.WithDeadline(lane.ctx, deadline)
	defer cancel()
	stop := context.AfterFunc(p.ctx, cancel)
	defer stop()
	endpoint, err := p.resolve(ctx, delivery.peer)
	if err != nil || endpoint != delivery.endpoint {
		return "binding_changed"
	}
	request, err := http.NewRequestWithContext(ctx, http.MethodPost, endpoint, bytes.NewReader(message.body))
	if err != nil {
		return "request_invalid"
	}
	request.Header.Set("Content-Type", "application/json")
	request.Header.Set("Authorization", "Bearer "+delivery.token)
	client, err := p.httpClient(false)
	if err != nil {
		return "tls_unavailable"
	}
	response, err := client.Do(request)
	if err != nil {
		return "request_failed"
	}
	defer response.Body.Close()
	// 读至 EOF 才能复用连接；超量响应和错误正文从不进入日志。
	n, readErr := io.Copy(io.Discard, io.LimitReader(response.Body, 4097))
	if readErr != nil || n > 4096 {
		return "response_failed"
	}
	if response.StatusCode < 200 || response.StatusCode >= 300 {
		return "rejected"
	}
	return "accepted"
}

func (p *edgeSourcePublisher) unregister(lane *edgeSourcePushLane) {
	p.mu.Lock()
	defer p.mu.Unlock()
	lane.closed = true
	delete(p.lanes, lane)
	lane.queue, lane.bytes = nil, 0
	for i, ready := range p.ready {
		if ready == lane {
			p.ready = append(p.ready[:i], p.ready[i+1:]...)
			break
		}
	}
}

func (p *edgeSourcePublisher) close() {
	p.mu.Lock()
	p.closed = true
	for lane := range p.lanes {
		lane.closed = true
		lane.queue = nil
		lane.bytes = 0
	}
	p.ready = nil
	p.mu.Unlock()
	p.cancel()
	p.workers.Wait()
	p.clientMu.Lock()
	if p.client != nil {
		p.client.CloseIdleConnections()
	}
	if p.frameClient != nil {
		p.frameClient.CloseIdleConnections()
	}
	p.clientMu.Unlock()
}
