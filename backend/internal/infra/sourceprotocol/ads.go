package sourceprotocol

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"sync"

	"backend/internal/domain/sourcestream"
	"backend/internal/industrialread/ads"
	"backend/internal/industrialread/wire"
)

// 浏览结果不授予读写权限。只有连接显式登记的写回目标可调用。
type adsHandler struct {
	industrialHandler
	mu       sync.Mutex
	sessions map[adsKey]*adsEntry
	closed   bool
}

type adsKey struct {
	id            int64
	addr, options string
}

type adsEntry struct {
	session *ads.Session
	users   int
}

// Pin the same connection for the lifetime of each watch, including concurrent
// probes and browsing. A changed endpoint or AMS configuration gets a new scope.
func (h *adsHandler) acquire(ctx context.Context, r wireRequest) (*ads.Session, func(), error) {
	d, addr, err := h.connect(ctx, r)
	if err != nil {
		return nil, nil, err
	}
	key := adsKey{r.SourceID, addr, string(r.Definition.Industrial)}
	h.mu.Lock()
	defer h.mu.Unlock()
	if h.closed {
		return nil, nil, ErrProtocol
	}
	if h.sessions == nil {
		h.sessions = make(map[adsKey]*adsEntry)
	}
	entry := h.sessions[key]
	if entry == nil {
		entry = &adsEntry{session: d.ADSDriver().Session(addr)}
		h.sessions[key] = entry
	}
	entry.users++
	return entry.session, func() {
		h.mu.Lock()
		entry.users--
		last := entry.users == 0 && h.sessions[key] == entry
		if last {
			delete(h.sessions, key)
		}
		h.mu.Unlock()
		if last {
			entry.session.Close()
		}
	}, nil
}

func (h *adsHandler) Release(id int64) {
	h.mu.Lock()
	var closing []*ads.Session
	for k, e := range h.sessions {
		if id == k.id || h.closed {
			closing = append(closing, e.session)
			delete(h.sessions, k)
		}
	}
	h.mu.Unlock()
	for _, s := range closing {
		s.Close()
	}
}
func (h *adsHandler) Close() {
	h.mu.Lock()
	h.closed = true
	h.mu.Unlock()
	h.Release(0)
}

func (h *adsHandler) Probe(ctx context.Context, r wireRequest) error {
	session, release, e := h.acquire(ctx, r)
	if e != nil {
		return e
	}
	defer release()
	_, e = session.Symbols(ctx, "", true)
	return e
}

func (h *adsHandler) Discover(ctx context.Context, r wireRequest) ([]sourcestream.NativeResource, error) {
	if r.Definition.WatchIndustrial != nil {
		return h.watchResources(r)
	}
	q, ok := strings.CutPrefix(r.Parent, ads.SymbolParent)
	if !ok {
		return h.industrialHandler.Discover(ctx, r)
	}
	session, release, e := h.acquire(ctx, r)
	if e != nil {
		return nil, e
	}
	defer release()
	symbols, e := session.Symbols(ctx, q, false)
	if e != nil {
		return nil, e
	}
	out := make([]sourcestream.NativeResource, 0, len(symbols))
	for _, p := range symbols {
		out = append(out, sourcestream.NativeResource{ID: "ads:symbol:" + p.Name, Name: p.Name, Models: []sourcestream.AccessModel{}, Metadata: map[string]any{"origin": "symbol", "plcType": p.PLCType, "dataType": p.DataType, "count": p.Size}})
	}
	return out, nil
}

func (h *adsHandler) Invoke(ctx context.Context, r wireRequest, ref string, input any) (any, error) {
	if r.Definition.WatchIndustrial != nil {
		return nil, ErrProtocol
	}
	args, _ := input.(map[string]any)
	var raw json.RawMessage
	if input != nil {
		switch args["operation"] {
		case "read":
			if len(args) != 1 {
				return nil, ErrProtocol
			}
		case "write":
			value, ok := args["value"]
			if !ok || len(args) != 2 {
				return nil, ErrProtocol
			}
			var err error
			raw, err = json.Marshal(value)
			if err != nil {
				return nil, err
			}
		default:
			return nil, ErrProtocol
		}
	}
	session, release, err := h.acquire(ctx, r)
	if err != nil {
		return nil, err
	}
	defer release()
	point, ok := session.WritePoint(ref)
	if !ok {
		return nil, fmt.Errorf("undeclared ADS target")
	}
	if raw == nil {
		values, err := session.Poll(ctx, []ads.Point{point})
		if err != nil {
			return nil, err
		}
		v := values["ads:"+point.ID]
		if bad, ok := v.(ads.Bad); ok {
			return nil, fmt.Errorf("ADS readback: %s", bad)
		}
		return v, nil
	}
	if err := session.Write(ctx, ref, raw); err != nil {
		if errors.Is(err, wire.ErrWriteUnconfirmed) {
			return nil, wireFailure(wireResultUnknown, err)
		}
		return nil, err
	}
	return map[string]any{"receipt": "operation-accepted", "operation": "write", "resourceRef": ref}, nil
}
