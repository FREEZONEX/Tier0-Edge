// Package wire contains the small common contract for read-only industrial drivers.
package wire

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net"
	"time"
)

// ScalarPoint belongs to a read-only Stream acquisition.
type ScalarPoint struct {
	ID       string `json:"id"`
	Address  string `json:"address"`
	Count    int    `json:"count"`
	DataType string `json:"dataType,omitempty"`
}

type Point struct {
	Writable  bool   `json:"writable,omitempty"`
	WriteType string `json:"writeType,omitempty"`
	ID        string `json:"id"`
	Address   string `json:"address"`
	Count     int    `json:"count,omitempty"`
}
type Options struct {
	OperationTimeoutMs int     `json:"operationTimeoutMs,omitempty"`
	Points             []Point `json:"points"`
}
type Writer interface {
	ValidateWrite(Point) error
	Write(context.Context, string, Point, json.RawMessage) (any, error)
}
type Driver interface {
	Validate(Point) error
	Read(context.Context, string, Point) (any, error)
}

func Decode(raw json.RawMessage, v any) error {
	d := json.NewDecoder(bytes.NewReader(raw))
	d.DisallowUnknownFields()
	if err := d.Decode(v); err != nil {
		return err
	}
	if d.Decode(new(any)) != io.EOF {
		return fmt.Errorf("expected one options object")
	}
	return nil
}

// Timeout caps library calls that do not accept a context. Each driver refreshes
// it before an operation rather than starting a new independent request budget.
func Timeout(ctx context.Context) (time.Duration, error) {
	if err := ctx.Err(); err != nil {
		return 0, err
	}
	timeout := 10 * time.Second
	if end, ok := ctx.Deadline(); ok && time.Until(end) < timeout {
		timeout = time.Until(end)
	}
	if timeout <= 0 {
		return 0, context.DeadlineExceeded
	}
	return timeout, nil
}

// Open is for a host-validated numerical address, not a user supplied hostname.
func Open(ctx context.Context, network, address string) (net.Conn, func(), error) {
	timeout, err := Timeout(ctx)
	if err != nil {
		return nil, nil, err
	}
	c, err := (&net.Dialer{Timeout: timeout}).DialContext(ctx, network, address)
	if err != nil {
		return nil, nil, err
	}
	if err = c.SetDeadline(time.Now().Add(timeout)); err != nil {
		c.Close()
		return nil, nil, err
	}
	stop := context.AfterFunc(ctx, func() { c.Close() })
	return c, func() { stop(); c.Close() }, nil
}

func Write(c io.Writer, data []byte) error {
	n, err := c.Write(data)
	if err == nil && n != len(data) {
		return io.ErrShortWrite
	}
	return err
}
