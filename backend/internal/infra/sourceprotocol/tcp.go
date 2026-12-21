package sourceprotocol

import (
	"context"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/url"
	"strconv"
	"sync"
	"sync/atomic"
	"time"
	"unicode/utf8"

	"backend/internal/domain/sourcestream"

	"github.com/google/uuid"
	"github.com/zeromicro/go-zero/core/logx"
)

const tcpResource = "tcp:frames"
const tcpDeliveryTimeout = 5 * time.Second

type TCPDriver struct {
	PortStart int
	PortEnd   int
	mu        sync.Mutex
	listeners map[int64]string
	clients   map[int64]string
	rejected  atomic.Uint64
	failures  atomic.Uint64
	oversized atomic.Uint64
	timedOut  atomic.Uint64
}

func (d *TCPDriver) Probe(ctx context.Context, id int64, def sourcestream.RuntimeSource, _ sourcestream.Credential) error {
	if def.Validate() != nil {
		return ErrProtocol
	}
	u, _ := url.Parse(def.Endpoint)
	if def.ConnectionRole() == sourcestream.ServerRole {
		_, err := d.serverPort(u)
		if err != nil {
			return err
		}
		key, _ := json.Marshal([]any{def.Endpoint, def.TCP})
		d.mu.Lock()
		defer d.mu.Unlock()
		if d.listeners[id] == string(key) {
			return nil
		}
		listener, err := net.Listen("tcp", net.JoinHostPort("0.0.0.0", u.Port()))
		if err != nil {
			return err
		}
		return listener.Close()
	}
	key, _ := json.Marshal([]any{def.Endpoint, def.TCP})
	d.mu.Lock()
	active := d.clients[id] == string(key)
	d.mu.Unlock()
	if active {
		return nil
	}
	conn, err := (&net.Dialer{}).DialContext(ctx, "tcp", u.Host)
	if err != nil {
		return err
	}
	return conn.Close()
}

func (*TCPDriver) Discover(_ context.Context, _ int64, def sourcestream.RuntimeSource, _ sourcestream.Credential, parent string) ([]sourcestream.NativeResource, error) {
	if def.Validate() != nil {
		return nil, ErrProtocol
	}
	if parent != "" {
		return []sourcestream.NativeResource{}, nil
	}
	return []sourcestream.NativeResource{{ID: tcpResource, Name: "TCP frames", Models: []sourcestream.AccessModel{sourcestream.Publish}}}, nil
}

func (*TCPDriver) Invoke(context.Context, int64, sourcestream.RuntimeSource, sourcestream.Credential, string, any) (any, error) {
	return nil, sourcestream.ErrUnavailable
}

func (d *TCPDriver) Watch(ctx context.Context, id int64, def sourcestream.RuntimeSource, _ sourcestream.Credential, emit func(Input) error) error {
	if def.Validate() != nil || emit == nil {
		return ErrProtocol
	}
	u, _ := url.Parse(def.Endpoint)
	if def.ConnectionRole() == sourcestream.ClientRole {
		conn, err := (&net.Dialer{Timeout: 10 * time.Second}).DialContext(ctx, "tcp", u.Host)
		if err != nil {
			return err
		}
		defer conn.Close()
		key, _ := json.Marshal([]any{def.Endpoint, def.TCP})
		d.mu.Lock()
		if d.clients == nil {
			d.clients = make(map[int64]string)
		}
		d.clients[id] = string(key)
		d.mu.Unlock()
		defer func() {
			d.mu.Lock()
			if d.clients[id] == string(key) {
				delete(d.clients, id)
			}
			d.mu.Unlock()
		}()
		sourcestream.ReportWatchReady(ctx, true)
		defer sourcestream.ReportWatchReady(ctx, false)
		err = readTCPConnection(ctx, conn, *def.TCP, emit)
		if errors.Is(err, errTCPFrameTooLarge) {
			logx.WithContext(ctx).Errorf("TCP Source %d rejected oversized frame, driver_total=%d", id, d.oversized.Add(1))
		} else if errors.Is(err, context.DeadlineExceeded) && ctx.Err() == nil {
			logx.WithContext(ctx).Errorf("TCP Source %d delivery timed out, driver_total=%d", id, d.timedOut.Add(1))
		}
		return err
	}
	_, err := d.serverPort(u)
	if err != nil {
		return err
	}
	key, _ := json.Marshal([]any{def.Endpoint, def.TCP})
	d.mu.Lock()
	listener, err := net.Listen("tcp", net.JoinHostPort("0.0.0.0", u.Port()))
	if err == nil {
		if d.listeners == nil {
			d.listeners = make(map[int64]string)
		}
		d.listeners[id] = string(key)
	}
	d.mu.Unlock()
	if err != nil {
		return err
	}
	defer func() {
		d.mu.Lock()
		if d.listeners[id] == string(key) {
			delete(d.listeners, id)
		}
		d.mu.Unlock()
	}()
	var mu sync.Mutex
	connections := make(map[net.Conn]struct{})
	var workers sync.WaitGroup
	emitSlot := make(chan struct{}, 1)
	stop := context.AfterFunc(ctx, func() {
		_ = listener.Close()
		mu.Lock()
		defer mu.Unlock()
		for conn := range connections {
			_ = conn.Close()
		}
	})
	defer stop()
	defer func() {
		_ = listener.Close()
		mu.Lock()
		for conn := range connections {
			_ = conn.Close()
		}
		mu.Unlock()
		workers.Wait()
	}()
	sourcestream.ReportWatchReady(ctx, true)
	defer sourcestream.ReportWatchReady(ctx, false)
	for {
		conn, err := listener.Accept()
		if err != nil {
			if ctx.Err() != nil {
				return ctx.Err()
			}
			return err
		}
		mu.Lock()
		if len(connections) >= 64 {
			mu.Unlock()
			_ = conn.Close()
			logx.WithContext(ctx).Errorf("TCP Source %d rejected connection: limit reached, driver_total=%d", id, d.rejected.Add(1))
			continue
		}
		connections[conn] = struct{}{}
		workers.Add(1)
		mu.Unlock()
		go func() {
			defer workers.Done()
			defer func() {
				_ = conn.Close()
				mu.Lock()
				delete(connections, conn)
				mu.Unlock()
			}()
			err := readTCPConnection(ctx, conn, *def.TCP, func(input Input) error {
				select {
				case emitSlot <- struct{}{}:
					defer func() { <-emitSlot }()
				case <-input.DeliveryContext.Done():
					return input.DeliveryContext.Err()
				}
				return emit(input)
			})
			if err != nil && !errors.Is(err, io.EOF) && !errors.Is(err, context.Canceled) {
				if errors.Is(err, errTCPFrameTooLarge) {
					logx.WithContext(ctx).Errorf("TCP Source %d rejected oversized frame, driver_total=%d", id, d.oversized.Add(1))
				} else if errors.Is(err, context.DeadlineExceeded) && ctx.Err() == nil {
					logx.WithContext(ctx).Errorf("TCP Source %d delivery timed out, driver_total=%d", id, d.timedOut.Add(1))
				} else {
					logx.WithContext(ctx).Errorf("TCP Source %d connection closed after read or delivery failure, driver_total=%d", id, d.failures.Add(1))
				}
			}
		}()
	}
}

func (d *TCPDriver) serverPort(u *url.URL) (int, error) {
	port, err := strconv.Atoi(u.Port())
	if err != nil || d.PortStart < 1 || d.PortEnd > 65535 || d.PortStart > d.PortEnd || port < d.PortStart || port > d.PortEnd {
		return 0, ErrProtocol
	}
	return port, nil
}

func readTCPConnection(ctx context.Context, conn net.Conn, options sourcestream.TCPOptions, emit func(Input) error) error {
	return readTCPConnectionWithTimeout(ctx, conn, options, tcpDeliveryTimeout, emit)
}

func readTCPConnectionWithTimeout(ctx context.Context, conn net.Conn, options sourcestream.TCPOptions, timeout time.Duration, emit func(Input) error) error {
	delimiter, err := hex.DecodeString(options.DelimiterHex)
	if err != nil {
		return ErrProtocol
	}
	framer := tcpFramer{mode: tcpFrameMode(options.Framing), delimiter: delimiter, fixedSize: options.FixedSize, maxFrame: options.MaxFrameBytes, includeDelimiter: options.IncludeDelimiter}
	connectionID := uuid.NewString()
	var once sync.Once
	closeConn := func() { once.Do(func() { _ = conn.Close() }) }
	stop := context.AfterFunc(ctx, closeConn)
	defer stop()
	buf := make([]byte, 4096)
	for {
		if options.IdleTimeoutMs > 0 {
			if err := conn.SetReadDeadline(time.Now().Add(time.Duration(options.IdleTimeoutMs) * time.Millisecond)); err != nil {
				return err
			}
		}
		n, readErr := conn.Read(buf)
		if n > 0 {
			err = framer.feed(buf[:n], func(frame []byte) error {
				data := map[string]any{
					"payload": base64.StdEncoding.EncodeToString(frame), "encoding": "base64", "connectionId": connectionID, "remoteAddress": conn.RemoteAddr().String(),
				}
				if utf8.Valid(frame) {
					data["text"] = string(frame)
				}
				delivery, cancel := context.WithTimeout(ctx, timeout)
				defer cancel()
				err := emit(Input{ResourceRef: tcpResource, ReceivedAt: time.Now().UnixMilli(), Data: data, DeliveryContext: delivery})
				if err != nil && delivery.Err() != nil {
					return delivery.Err()
				}
				return err
			})
			if err != nil {
				return err
			}
		}
		if readErr != nil {
			if ctx.Err() != nil {
				return ctx.Err()
			}
			if errors.Is(readErr, io.EOF) && len(framer.pending) != 0 {
				return fmt.Errorf("%w: incomplete frame", ErrProtocol)
			}
			return readErr
		}
	}
}
