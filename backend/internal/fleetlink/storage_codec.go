package fleetlink

import (
	"context"
	"io"
	"net/http"
	"strings"
	"sync"

	"github.com/klauspost/compress/zstd"
)

const (
	storageBodyLimit   = 8 << 20
	storageCompressMin = 1 << 10
)

// Opt in only after negotiating with this Center. Keep the original JSON
// (including its hash and byte budget) until the transport writes it.
type storageZstdKey struct{}

func WithStorageZstd(ctx context.Context) context.Context {
	return context.WithValue(ctx, storageZstdKey{}, true)
}

// EncodeAll and DecodeAll share bounded pools internally. Small requests,
// peers without the capability and replies never initialize an encoder.
var storageEncoder = sync.OnceValues(func() (*zstd.Encoder, error) {
	return zstd.NewWriter(nil, zstd.WithEncoderLevel(zstd.SpeedFastest),
		zstd.WithEncoderConcurrency(2), zstd.WithLowerEncoderMem(true))
})

var storageDecoder = sync.OnceValues(func() (*zstd.Decoder, error) {
	return zstd.NewReader(nil, zstd.WithDecoderConcurrency(2),
		zstd.WithDecoderMaxMemory(storageBodyLimit), zstd.WithDecoderMaxWindow(storageBodyLimit),
		zstd.WithDecodeAllCapLimit(true))
})

// EncodeStorage returns the original slice when compression is not beneficial.
func EncodeStorage(ctx context.Context, scope string, body []byte) []byte {
	if scope != "storage.target" || len(body) < storageCompressMin || len(body) > storageBodyLimit || ctx.Value(storageZstdKey{}) != true {
		return body
	}
	enc, err := storageEncoder()
	if err == nil {
		if compressed := enc.EncodeAll(body, nil); len(compressed) < len(body) {
			return compressed
		}
	}
	return body
}

// The Edge sends a checksummed EncodeAll frame with a content size. Bound
// the allocation before decoding, then verify the actual size and checksum.
func DecodeStorage(body []byte, limit int) ([]byte, error) {
	limit = min(limit, storageBodyLimit)
	var h zstd.Header
	if limit <= 0 || len(body) > limit || h.Decode(body) != nil || !h.HasFCS || !h.HasCheckSum ||
		h.FrameContentSize <= uint64(len(body)) || h.FrameContentSize > uint64(limit) {
		return nil, ErrInvalid
	}
	dec, err := storageDecoder()
	if err != nil {
		return nil, err
	}
	out, err := dec.DecodeAll(body, make([]byte, 0, int(h.FrameContentSize)))
	if err != nil || uint64(len(out)) != h.FrameContentSize {
		return nil, ErrInvalid
	}
	return out, nil
}

// ReadStorageBody is for the storage target route only, after admission.
func ReadStorageBody(w http.ResponseWriter, r *http.Request, limit int) ([]byte, error) {
	encoding := r.Header.Values("Content-Encoding")
	compressed := len(encoding) == 1 && strings.EqualFold(encoding[0], "zstd")
	if len(encoding) > 1 || len(encoding) == 1 && !compressed && !strings.EqualFold(encoding[0], "identity") {
		return nil, ErrInvalid
	}
	body, err := io.ReadAll(http.MaxBytesReader(w, r.Body, int64(min(limit, storageBodyLimit))))
	if err != nil || !compressed {
		return body, err
	}
	return DecodeStorage(body, limit)
}
