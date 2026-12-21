package fleetlink

import (
	"bufio"
	"bytes"
	"context"
	"crypto/tls"
	"encoding/json"
	"errors"
	"io"
	"net"
	"net/http"
	"sync"
	"time"

	"github.com/gorilla/websocket"
	"golang.org/x/sync/semaphore"
)

// DataPath is a separate, Edge-initiated socket. Each binary message is a
// bounded JSON header, LF, then the exact bytes of one Fleet request or reply.
// The connection ID space is for multiplexing only. Storage batch IDs remain
// authoritative across retries and reconnects.
const (
	DataPath        = "/api/node/v2/fleet/data"
	dataBuffer      = 32 << 10
	dataHeaderLimit = 12 << 10
	dataTimeout     = 20 * time.Second
	// Bound raw request bodies across all nodes, before domain admission.
	// This covers eight maximum-size storage requests on a single Center.
	dataReadBudget = 64 << 20
)

type DataLimits struct {
	Request, Response, Window int
}

type dataHeader struct {
	ID     uint64 `json:"id"`
	Scope  string `json:"scope,omitempty"`
	Token  string `json:"token,omitempty"`
	Status int    `json:"status,omitempty"`
	Size   int    `json:"size"`
}

type dataSocket struct {
	ws     *websocket.Conn
	stream BinaryStream
	parent context.Context
	writer chan struct{}
}

func (d *dataSocket) close() {
	if d.stream != nil {
		d.stream.Close()
		return
	}
	_ = d.ws.Close()
}

func (d *dataSocket) readHeader(limit int) (dataHeader, *bufio.Reader, error) {
	var h dataHeader
	_ = d.ws.SetReadDeadline(time.Now().Add(time.Minute))
	kind, r, err := d.ws.NextReader()
	if err != nil {
		return h, nil, err
	}
	if kind != websocket.BinaryMessage {
		return h, nil, ErrInvalid
	}
	_ = d.ws.SetReadDeadline(time.Now().Add(dataTimeout))
	reader := bufio.NewReaderSize(r, dataHeaderLimit)
	line, err := reader.ReadSlice('\n')
	if err != nil || !h.parse(line, limit) {
		return h, nil, ErrInvalid
	}
	return h, reader, nil
}

func (h *dataHeader) parse(line []byte, limit int) bool {
	return len(line) <= dataHeaderLimit && json.Unmarshal(line, h) == nil && h.ID != 0 && h.Size > 0 && h.Size <= limit
}

// Native WebSockets can wait for admission before allocating the body.
// A gRPC frame already owns its entire payload. Keep a slice of it and
// never retain a second multi-MiB copy or a backlog outside the budget.
type incomingData struct {
	dataHeader
	reader *bufio.Reader
	body   []byte
}

var errDataBusy = errors.New("Fleet data buffer budget exhausted")

func (d *dataSocket) readRequest(limit int) (incomingData, error) {
	var in incomingData
	if d.stream == nil {
		var err error
		in.dataHeader, in.reader, err = d.readHeader(limit)
		return in, err
	}
	ctx, cancel := context.WithTimeout(d.parent, time.Minute)
	defer cancel()
	frame, err := d.stream.ReadFrame(ctx)
	if err != nil {
		return in, err
	}
	end := bytes.IndexByte(frame, '\n') + 1
	if end == 0 || !in.parse(frame[:end], limit) || len(frame)-end != in.Size {
		return in, ErrInvalid
	}
	in.body = frame[end:]
	return in, nil
}

func (in incomingData) acquire(ctx context.Context, budget *semaphore.Weighted) ([]byte, error) {
	size := int64(in.Size)
	if in.reader == nil {
		if !budget.TryAcquire(size) {
			return nil, errDataBusy
		}
		return in.body, nil
	}
	if err := budget.Acquire(ctx, size); err != nil {
		return nil, err
	}
	body, err := readDataBody(in.reader, in.Size)
	if err != nil {
		budget.Release(size)
	}
	return body, err
}

func readDataBody(reader *bufio.Reader, size int) ([]byte, error) {
	body := make([]byte, size)
	if _, err := io.ReadFull(reader, body); err != nil {
		return nil, err
	}
	if _, err := reader.ReadByte(); err != io.EOF {
		return nil, ErrInvalid
	}
	return body, nil
}

// Caller owns the write slot. Keeping the metadata and body as separate
// writes avoids converting []byte to base64 or copying a multi-MiB envelope.
func (d *dataSocket) write(ctx context.Context, h dataHeader, body []byte) error {
	h.Size = len(body)
	raw, err := json.Marshal(h)
	if err != nil || len(raw)+1 > dataHeaderLimit {
		return ErrInvalid
	}
	if d.stream != nil {
		frame := make([]byte, 0, len(raw)+1+len(body))
		frame = append(frame, raw...)
		frame = append(frame, '\n')
		return d.stream.WriteFrame(ctx, append(frame, body...))
	}
	deadline, _ := ctx.Deadline()
	_ = d.ws.SetWriteDeadline(deadline)
	stop := context.AfterFunc(ctx, func() { _ = d.ws.Close() })
	defer stop()
	w, err := d.ws.NextWriter(websocket.BinaryMessage)
	if err != nil {
		return err
	}
	if _, err = w.Write(append(raw, '\n')); err != nil {
		return err
	}
	if _, err = w.Write(body); err != nil {
		return err
	}
	return w.Close()
}

// DataClient has one reader and one ordered writer. Waiting for a receipt
// does not monopolize the writer. A failed socket wakes all callers without
// replaying any business operations inside the transport.
type DataClient struct {
	dataSocket
	limits  DataLimits
	slots   chan struct{}
	mu      sync.Mutex
	next    uint64
	pending map[uint64]chan Result
	done    chan struct{}
	once    sync.Once
}

func DialData(ctx context.Context, origin, token string, conf *tls.Config, dial func(context.Context, string, string) (net.Conn, error), limits DataLimits) (*DataClient, int, error) {
	if !validDataToken(token) || limits.Window < 1 || limits.Request < 1 || limits.Response < 1 {
		return nil, 0, ErrInvalid
	}
	headers := http.Header{"Authorization": []string{"Bearer " + token}}
	ws, status, err := dialSocket(ctx, origin, DataPath, headers, conf, dial)
	if err != nil {
		return nil, status, err
	}
	ws.SetReadLimit(int64(limits.Response + dataHeaderLimit))
	c := &DataClient{
		dataSocket: dataSocket{ws: ws, writer: make(chan struct{}, 1)}, limits: limits,
		slots: make(chan struct{}, limits.Window), pending: make(map[uint64]chan Result), done: make(chan struct{}),
	}
	go c.receiveReplies()
	return c, status, nil
}

func validDataToken(token string) bool {
	if len(token) == 0 || len(token) > 8192 {
		return false
	}
	for i := 0; i < len(token); i++ {
		b := token[i]
		if !(b >= 'a' && b <= 'z' || b >= 'A' && b <= 'Z' || b >= '0' && b <= '9' || b == '.' || b == '-' || b == '_') {
			return false
		}
	}
	return true
}

func (c *DataClient) Close() {
	c.once.Do(func() { close(c.done); _ = c.ws.Close() })
}
func (c *DataClient) Done() <-chan struct{} { return c.done }

func (c *DataClient) receiveReplies() {
	defer c.Close()
	for {
		h, reader, err := c.readHeader(c.limits.Response)
		if err != nil || h.Scope != "" || h.Token != "" || h.Status < 200 || h.Status > 599 {
			return
		}
		body, err := readDataBody(reader, h.Size)
		if err != nil {
			return
		}
		c.mu.Lock()
		if h.ID > c.next {
			c.mu.Unlock()
			return
		}
		ch := c.pending[h.ID]
		delete(c.pending, h.ID)
		c.mu.Unlock()
		// A late response can only refer to its expired request. IDs are
		// never reused on this socket.
		if ch != nil {
			ch <- Result{Status: h.Status, Body: body}
		}
	}
}

func (c *DataClient) Call(ctx context.Context, scope, token string, body []byte) (Result, error) {
	if scope == "" || len(scope) > 64 || !validDataToken(token) || len(body) == 0 || len(body) > c.limits.Request {
		return Result{}, ErrInvalid
	}
	ctx, cancel := context.WithTimeout(ctx, dataTimeout)
	defer cancel()
	select {
	case c.slots <- struct{}{}:
		defer func() { <-c.slots }()
	case <-ctx.Done():
		return Result{}, ctx.Err()
	case <-c.done:
		return Result{}, ErrOffline
	}
	select {
	case c.writer <- struct{}{}:
	case <-ctx.Done():
		return Result{}, ctx.Err()
	case <-c.done:
		return Result{}, ErrOffline
	}
	if err := ctx.Err(); err != nil {
		<-c.writer
		return Result{}, err
	}
	ch := make(chan Result, 1)
	c.mu.Lock()
	c.next++
	id := c.next
	c.pending[id] = ch
	c.mu.Unlock()
	defer func() { c.mu.Lock(); delete(c.pending, id); c.mu.Unlock() }()
	err := c.write(ctx, dataHeader{ID: id, Scope: scope, Token: token}, body)
	<-c.writer
	if err != nil {
		c.Close()
		return Result{}, err
	}
	select {
	case r := <-ch:
		return r, nil
	case <-c.done:
		return Result{}, ErrOffline
	case <-ctx.Done():
		return Result{}, ctx.Err()
	}
}

// DataServer tracks hijacked sockets for shutdown. One reader, at most Window
// workers per node, and one writer allow committed batches to finish out of order.
type DataServer struct {
	mu     sync.Mutex
	nodes  map[string]*dataSocket
	budget *semaphore.Weighted
	closed bool
}

type DataHandler func(ctx context.Context, scope, token string, body []byte) Result

func (s *DataServer) Close() {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.closed = true
	for _, d := range s.nodes {
		d.close()
	}
}

// The caller authenticates the upgrade and checks the live grant again in
// handler. This ingress has no arbitrary method, path, or user headers.
func (s *DataServer) Upgrade(w http.ResponseWriter, r *http.Request, node string, limits DataLimits, handler DataHandler) {
	if node == "" || r.Method != "GET" || r.URL.Path != DataPath || r.URL.RawQuery != "" || r.URL.ForceQuery ||
		r.Header.Get("Origin") != "" || !websocket.IsWebSocketUpgrade(r) || handler == nil ||
		limits.Window < 1 || limits.Request < 1 || limits.Request > dataReadBudget || limits.Response < 1 {
		http.Error(w, "Fleet data unavailable", http.StatusForbidden)
		return
	}
	up := websocket.Upgrader{HandshakeTimeout: 5 * time.Second, ReadBufferSize: dataBuffer, WriteBufferSize: dataBuffer}
	ws, err := up.Upgrade(w, r, nil)
	if err != nil {
		return
	}
	ws.SetReadLimit(int64(limits.Request + dataHeaderLimit))
	s.serve(r.Context(), &dataSocket{ws: ws}, node, limits, handler)
}

// ServeStream uses exactly the same bounds, ordering and receipt handling as
// Upgrade. Authentication of the opening credential belongs to the caller.
func (s *DataServer) ServeStream(ctx context.Context, stream BinaryStream, node string, limits DataLimits, handler DataHandler) {
	if stream == nil {
		return
	}
	if node == "" || handler == nil || limits.Request < 1 || limits.Request > dataReadBudget || limits.Response < 1 || limits.Window < 1 {
		stream.Close()
		return
	}
	s.serve(ctx, &dataSocket{stream: stream, parent: ctx}, node, limits, handler)
}

func (s *DataServer) serve(parent context.Context, d *dataSocket, node string, limits DataLimits, handler DataHandler) {
	defer d.close()
	d.writer = make(chan struct{}, 1)
	s.mu.Lock()
	if s.closed {
		s.mu.Unlock()
		return
	}
	if s.nodes == nil {
		s.nodes = make(map[string]*dataSocket)
		s.budget = semaphore.NewWeighted(dataReadBudget)
	}
	if old := s.nodes[node]; old != nil {
		old.close()
	}
	s.nodes[node] = d
	s.mu.Unlock()
	defer func() {
		s.mu.Lock()
		if s.nodes[node] == d {
			delete(s.nodes, node)
		}
		s.mu.Unlock()
	}()
	slots := make(chan struct{}, limits.Window)
	ctx, cancel := context.WithCancel(parent)
	var workers sync.WaitGroup
	defer func() { cancel(); d.close(); workers.Wait() }()
	var last uint64
	for {
		select {
		case slots <- struct{}{}:
		case <-ctx.Done():
			return
		}
		in, err := d.readRequest(limits.Request)
		h := in.dataHeader
		if err != nil || h.ID <= last || h.Status != 0 || !validDataToken(h.Token) || h.Scope == "" || len(h.Scope) > 64 {
			return
		}
		last = h.ID
		call, finish := context.WithTimeout(ctx, dataTimeout)
		body, err := in.acquire(call, s.budget)
		busy := err == errDataBusy
		if err != nil && !busy {
			finish()
			return
		}
		workers.Go(func() {
			defer finish()
			if !busy {
				defer s.budget.Release(int64(h.Size))
			}
			defer func() { <-slots }()
			defer func() {
				if recover() != nil {
					d.close()
				}
			}()
			if call.Err() != nil {
				d.close()
				return
			}
			// Reject only this frame. Closing the socket here could make a
			// different in-flight write lose its committed receipt.
			var reply Result
			if busy {
				reply = Result{Status: http.StatusTooManyRequests, Body: []byte(`{"code":429,"msg":"FLEET_BUSY","error":{"code":"FLEET_BUSY"}}`)}
			} else {
				reply = handler(call, h.Scope, h.Token, body)
			}
			if reply.Status < 200 || reply.Status > 599 || len(reply.Body) == 0 || len(reply.Body) > limits.Response {
				d.close()
				return
			}
			select {
			case d.writer <- struct{}{}:
				defer func() { <-d.writer }()
			case <-call.Done():
				d.close()
				return
			}
			if err := d.write(call, dataHeader{ID: h.ID, Status: reply.Status}, reply.Body); err != nil {
				d.close()
			}
		})
	}
}
