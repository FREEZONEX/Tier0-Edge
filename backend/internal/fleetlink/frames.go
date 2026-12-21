package fleetlink

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"sync"
	"time"
)

// BinaryStream preserves message boundaries across an authenticated gateway.
// Close is idempotent and must unblock both reads and writes. A stream is
// exclusively owned by either a management session or a data connection.
// ReadFrame transfers ownership of the returned bytes to the reader.
type BinaryStream interface {
	ReadFrame(context.Context) ([]byte, error)
	WriteFrame(context.Context, []byte) error
	Close()
}

type framedTransport struct {
	BinaryStream
	mu sync.Mutex
}

func (t *framedTransport) receive(ctx context.Context) (packet, error) {
	ctx, cancel := context.WithTimeout(ctx, stale+5*time.Second)
	defer cancel()
	raw, err := t.ReadFrame(ctx)
	return packet{data: raw}, err
}

func (t *framedTransport) send(ctx context.Context, p packet) error {
	t.mu.Lock()
	defer t.mu.Unlock()
	if err := ctx.Err(); err != nil {
		return err
	}
	return t.WriteFrame(ctx, p.data)
}

func (h *Hub) ServeStream(ctx context.Context, stream BinaryStream, id string, handler Handler) error {
	if stream == nil {
		return ErrInvalid
	}
	if len(id) != sessionLength || !h.CanUpgrade(id) {
		stream.Close()
		return ErrInvalid
	}
	return h.Serve(ctx, &framedTransport{BinaryStream: stream}, id, handler)
}

// OperationDigest is also the fingerprint of a durable operation receipt.
// A fresh service token must not change the identity of a command.
func OperationDigest(req Request, subject, grant string, revision int64, automatic bool) string {
	req.Token = ""
	raw, _ := json.Marshal([]any{req, subject, grant, revision, automatic})
	sum := sha256.Sum256(raw)
	return hex.EncodeToString(sum[:])
}

// ReportTopic is the only publish target of a managed reporting identity.
func (b Binding) ReportTopic() string         { return b.topic("report") }
func ReportSubscription(center string) string { return topic(center, "+", "report") }
