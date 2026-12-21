package sourceprotocol

import (
	"bufio"
	"bytes"
	"encoding/json"
	"fmt"
	"net"
	"net/http"
	"net/http/httptest"
	"sync/atomic"
	"testing"
	"time"

	"backend/internal/domain/sourcestream"
	"backend/internal/industrialread"
	"backend/internal/industrialread/wire"
	"github.com/stretchr/testify/require"
)

func sensorWatch(t *testing.T, protocol sourcestream.Protocol, endpoint string, fields ...string) map[string]any {
	t.Helper()
	var handler FieldbusHandler
	for _, h := range IndustrialReadHandlers() {
		if h.Protocol() == protocol {
			handler = h
			break
		}
	}
	require.NotNil(t, handler)
	req := wireRequest{SourceID: 1, Definition: sourcestream.SourceDefinition{Protocol: protocol, Endpoint: endpoint, Industrial: json.RawMessage(`{}`)}, PollOnce: true}
	ctx := t.Context()
	resources, err := handler.Discover(ctx, req)
	require.NoError(t, err)
	require.Empty(t, resources)
	_, err = handler.Invoke(ctx, req, string(protocol)+":p0", map[string]any{"operation": "read"})
	require.Error(t, err)
	_, err = handler.Invoke(ctx, req, string(protocol)+":p0", map[string]any{"operation": "write", "value": 1})
	require.Error(t, err)
	require.NoError(t, handler.Probe(ctx, req))
	req.Acquisition = &industrialread.Acquisition{PollIntervalMs: 1000}
	for i, f := range fields {
		req.Acquisition.Points = append(req.Acquisition.Points, wire.ScalarPoint{ID: fmt.Sprintf("p%d", i), Address: f, Count: 1})
	}
	raw, err := json.Marshal(req)
	require.NoError(t, err)
	w := httptest.NewRecorder()
	runtime := NewFieldbusRuntime(handler)
	defer runtime.Close()
	runtime.ServeHTTP(w, httptest.NewRequestWithContext(ctx, "POST", "/watch", bytes.NewReader(raw)))
	require.Equal(t, "1", w.Header().Get("X-Tier0-Watch-Ready"), w.Body.String())
	values := map[string]any{}
	dec := json.NewDecoder(w.Body)
	for range fields {
		var e fieldbusEvent
		require.NoError(t, dec.Decode(&e))
		var v any
		require.NoError(t, json.Unmarshal(e.Data, &v))
		values[e.ResourceRef] = v
	}
	var end map[string]bool
	require.NoError(t, dec.Decode(&end))
	require.True(t, end["roundComplete"])
	return values
}

func TestIOLinkWatch(t *testing.T) {
	var calls atomic.Int32
	master := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != "GET" || r.URL.RawQuery != "" {
			http.Error(w, "bad request", 400)
			return
		}
		switch r.URL.Path {
		case "/iolink/v1/masters/1/identification":
			fmt.Fprint(w, `{"vendorName":"Balluff"}`)
		case "/iolink/v1/devices/master1port1/processdata/value":
			calls.Add(1)
			fmt.Fprint(w, `{"getData":{"ioLink":{"valid":true,"value":[255,254,63,128,0,0]}}}`)
		case "/iolink/v1/devices/master1port2/processdata/value":
			calls.Add(1)
			fmt.Fprint(w, `{"getData":{"ioLink":{"valid":true,"value":[0,42]}}}`)
		default:
			http.NotFound(w, r)
		}
	}))
	defer master.Close()
	v := sensorWatch(t, sourcestream.IOLink, master.URL, "1:0:int16", "1:0:bit7", "1:2:float32", "2:0:uint16")
	require.Equal(t, map[string]any{"io-link:p0": float64(-2), "io-link:p1": true, "io-link:p2": float64(1), "io-link:p3": float64(42)}, v)
	require.Equal(t, int32(2), calls.Load())
}

func TestKeyenceIV2Watch(t *testing.T) {
	l, err := net.Listen("tcp", "127.0.0.1:0")
	require.NoError(t, err)
	defer l.Close()
	done := make(chan error, 1)
	go func() {
		done <- func() error {
			for _, requests := range [][]string{{"VI"}, {"RT", "PR"}} {
				c, err := l.Accept()
				if err != nil {
					return err
				}
				defer c.Close()
				c.SetDeadline(time.Now().Add(2 * time.Second))
				r := bufio.NewReader(c)
				for _, cmd := range requests {
					frame, err := r.ReadString('\r')
					if err != nil || frame != cmd+"\r" {
						return fmt.Errorf("unexpected IV2 command %q", frame)
					}
					reply := map[string]string{"VI": "VI,IV2-G500CA,R1.10.00", "RT": "RT,01234,NG,01,OK,0000080,02,NG,0021500", "PR": "PR,099"}[cmd]
					if _, err = fmt.Fprint(c, reply+"\r"); err != nil {
						return err
					}
				}
			}
			return nil
		}()
	}()
	v := sensorWatch(t, sourcestream.KeyenceIV2, "tcp://"+l.Addr().String(), "program", "result", "number", "tool:01:status", "tool:02:raw")
	require.NoError(t, <-done)
	require.Equal(t, map[string]any{"keyence-iv2:p0": float64(99), "keyence-iv2:p1": "NG", "keyence-iv2:p2": float64(1234), "keyence-iv2:p3": "OK", "keyence-iv2:p4": float64(21500)}, v)
}
