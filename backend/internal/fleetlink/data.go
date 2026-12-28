package fleetlink

import (
	"bufio"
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
)

// DataPath is a separate, Edge-initiated socket. Each binary message is a
// bounded JSON header, LF, then one Fleet request or reply. Only negotiated
// storage requests may carry a compressed body. Replies always use plain JSON.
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
	ID       uint64 `json:"id"`
	Scope    string `json:"scope,omitempty"`
	Token    string `json:"token,omitempty"`
	Status   int    `json:"status,omitempty"`
	Size     int    `json:"size"`
	Encoding string `json:"encoding,omitempty"`
	RawSize  int    `json:"rawSize,omitempty"`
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
	if len(line) > dataHeaderLimit || json.Unmarshal(line, h) != nil || h.ID == 0 || h.Size <= 0 || h.Size > limit {
		return false
	}
	if h.Scope == "storage.target" && h.Size > storageBodyLimit {
		return false
	}
	if h.Encoding == "" {
		return h.RawSize == 0
	}
	return h.Encoding == "zstd" && h.Scope == "storage.target" && h.Status == 0 &&
		h.Size < h.RawSize && h.RawSize <= min(limit, storageBodyLimit)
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

// ErrDataNotSent distinguishes waiting for local capacity from a response timeout.
var ErrDataNotSent = errors.New("Fleet request stopped before socket write")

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
	if scope == "" || len(scope) > 64 || !validDataToken(token) || len(body) == 0 ||
		len(body) > c.limits.Request || scope == "storage.target" && len(body) > storageBodyLimit {
		return Result{}, ErrInvalid
	}
	ctx, cancel := context.WithTimeout(ctx, dataTimeout)
	defer cancel()
	select {
	case c.slots <- struct{}{}:
		defer func() { <-c.slots }()
	case <-ctx.Done():
		return Result{}, errors.Join(ErrDataNotSent, ctx.Err())
	case <-c.done:
		return Result{}, ErrOffline
	}
	h := dataHeader{Scope: scope, Token: token}
	wire := EncodeStorage(ctx, scope, body)
	if len(wire) < len(body) {
		h.Encoding, h.RawSize = "zstd", len(body)
	}
	select {
	case c.writer <- struct{}{}:
	case <-ctx.Done():
		return Result{}, errors.Join(ErrDataNotSent, ctx.Err())
	case <-c.done:
		return Result{}, ErrOffline
	}
	if err := ctx.Err(); err != nil {
		<-c.writer
		return Result{}, errors.Join(ErrDataNotSent, err)
	}
	ch := make(chan Result, 1)
	c.mu.Lock()
	c.next++
	id := c.next
	c.pending[id] = ch
	c.mu.Unlock()
	defer func() { c.mu.Lock(); delete(c.pending, id); c.mu.Unlock() }()
	h.ID = id
	err := c.write(ctx, h, wire)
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
