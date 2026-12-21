package fleetlink

import (
	"context"
	"crypto/tls"
	"net"
	"net/http"
	"net/url"
	"sync"
	"time"

	"github.com/gorilla/websocket"
)

const sessionHeader = "X-Fleet-Session"

type wsConn struct {
	conn    *websocket.Conn
	write   sync.Mutex
	packets chan packet
	done    chan struct{}
	once    sync.Once
}

func websocketTransport(conn *websocket.Conn) *wsConn {
	w := &wsConn{conn: conn, packets: make(chan packet), done: make(chan struct{})}
	conn.SetReadLimit(maxFrame)
	go func() {
		defer w.Close()
		for {
			_ = conn.SetReadDeadline(time.Now().Add(stale + 5*time.Second))
			kind, raw, err := conn.ReadMessage()
			if err != nil || kind != websocket.BinaryMessage {
				return
			}
			select {
			case w.packets <- packet{data: raw}:
			case <-w.done:
				return
			}
		}
	}()
	return w
}
func (w *wsConn) Close() { w.once.Do(func() { close(w.done); _ = w.conn.Close() }) }
func (w *wsConn) receive(ctx context.Context) (packet, error) {
	select {
	case p := <-w.packets:
		return p, nil
	case <-w.done:
		return packet{}, ErrOffline
	case <-ctx.Done():
		return packet{}, ctx.Err()
	}
}
func (w *wsConn) send(ctx context.Context, p packet) error {
	w.write.Lock()
	defer w.write.Unlock()
	if err := ctx.Err(); err != nil {
		return err
	}
	end, _ := ctx.Deadline()
	_ = w.conn.SetWriteDeadline(end)
	if err := w.conn.WriteMessage(websocket.BinaryMessage, p.data); err != nil {
		w.Close()
		return err
	}
	return nil
}

// DialWSS uses the registered HTTPS origin, CA, pin and network dialer.
// Never follow a redirect to a different host.
func DialWSS(ctx context.Context, origin, id string, conf *tls.Config, dial func(context.Context, string, string) (net.Conn, error)) (Transport, error) {
	if len(id) != sessionLength {
		return nil, ErrInvalid
	}
	conn, _, err := dialSocket(ctx, origin, Path, http.Header{sessionHeader: []string{id}}, conf, dial)
	if err != nil {
		return nil, err
	}
	return websocketTransport(conn), nil
}

func dialSocket(ctx context.Context, origin, path string, headers http.Header, conf *tls.Config, dial func(context.Context, string, string) (net.Conn, error)) (*websocket.Conn, int, error) {
	u, err := url.Parse(origin)
	if err != nil || u.Scheme != "https" || u.Hostname() == "" || u.User != nil || u.Path != "" || u.RawQuery != "" || u.ForceQuery || u.Fragment != "" || conf == nil {
		return nil, 0, ErrInvalid
	}
	u.Scheme = "wss"
	u.Path = path
	d := websocket.Dialer{HandshakeTimeout: 10 * time.Second, TLSClientConfig: conf, NetDialContext: dial}
	if path == DataPath {
		d.ReadBufferSize, d.WriteBufferSize = dataBuffer, dataBuffer
	}
	conn, resp, err := d.DialContext(ctx, u.String(), headers)
	var status int
	if resp != nil {
		status = resp.StatusCode
		resp.Body.Close()
	}
	return conn, status, err
}

func (h *Hub) Upgrade(ctx context.Context, w http.ResponseWriter, r *http.Request, handler Handler) {
	id := r.Header.Get(sessionHeader)
	if r.Method != "GET" || r.URL.Path != Path || r.URL.RawQuery != "" || r.Header.Get("Origin") != "" || !websocket.IsWebSocketUpgrade(r) || !h.CanUpgrade(id) {
		http.Error(w, "Fleet session unavailable", http.StatusForbidden)
		return
	}
	up := websocket.Upgrader{HandshakeTimeout: 5 * time.Second}
	conn, err := up.Upgrade(w, r, nil)
	if err != nil {
		return
	}
	_ = h.Serve(ctx, websocketTransport(conn), id, handler)
}
