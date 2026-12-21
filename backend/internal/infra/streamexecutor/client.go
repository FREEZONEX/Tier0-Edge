package streamexecutor

import (
	"bytes"
	"context"
	"encoding/json"
	"io"
	"net"
	"net/http"
	"path/filepath"
	"strings"
	"sync"
	"time"

	"backend/internal/domain/sourcestream"
	"backend/internal/streamexec"
)

const maxExecutorSlots = 128

type Client struct {
	http        *http.Client
	slots       []*http.Client
	health      []*http.Client
	available   []uint64 // guarded by poolMu, one bit per free slot
	nextSlot    int      // guarded by poolMu, start of the next unscoped search
	admission   chan struct{}
	poolMu      sync.Mutex
	poolChanged chan struct{}
	routes      map[string]int
	routeOrder  []string
	initialized map[string]bool
}

var _ Executor = (*Client)(nil)

// ExecutionSlots reports prebuilt execution capacity to RAW fan-out admission.
func (c *Client) ExecutionSlots() int {
	return max(1, len(c.slots))
}

func (c *Client) scopeInitialized(scope string) bool {
	c.poolMu.Lock()
	initialized := c.initialized[scope]
	c.poolMu.Unlock()
	return initialized
}

func (c *Client) markScopeInitialized(scope string) {
	c.poolMu.Lock()
	if len(c.initialized) >= 256 {
		for existing := range c.initialized {
			delete(c.initialized, existing)
			break
		}
	}
	c.initialized[scope] = true
	c.poolMu.Unlock()
}

func New(socket string) *Client {
	paths := strings.Split(socket, ",")
	if len(paths) > maxExecutorSlots {
		paths = []string{""}
	}
	client := &Client{admission: make(chan struct{}, len(paths)*3), poolChanged: make(chan struct{}), routes: map[string]int{}, initialized: map[string]bool{}, available: make([]uint64, (len(paths)+63)/64)}
	seen := map[string]bool{}
	for _, path := range paths {
		path = strings.TrimSpace(path)
		if seen[path] || !filepath.IsAbs(path) {
			path = ""
		}
		seen[path] = true
		transport := &http.Transport{DialContext: func(ctx context.Context, _, _ string) (net.Conn, error) {
			if path == "" {
				return nil, sourcestream.ErrUnavailable
			}
			return (&net.Dialer{}).DialContext(ctx, "unix", path)
		}, MaxConnsPerHost: 1, IdleConnTimeout: 10 * time.Second}
		httpClient := &http.Client{Transport: transport, Timeout: streamexec.MaxExecutorTransportTimeout}
		client.slots = append(client.slots, httpClient)
		// A busy execution owns its slot's single connection. Health checks need
		// an independent, bounded pool to avoid mistaking admission for failure.
		client.health = append(client.health, &http.Client{Transport: transport.Clone(), Timeout: time.Second})
		index := len(client.slots) - 1
		client.available[index/64] |= 1 << (index % 64)
	}
	client.http = client.slots[0]
	return client
}

// acquire bounds both executing jobs and waiters; slots are prebuilt, never created per script.
func (c *Client) acquire(ctx context.Context) (*http.Client, func(), error) {
	return c.acquireScoped(ctx, "")
}

func (c *Client) acquireScoped(ctx context.Context, scope string) (*http.Client, func(), error) {
	if len(c.slots) == 0 {
		return c.http, func() {}, nil
	}
	select {
	case c.admission <- struct{}{}:
	default:
		return nil, nil, sourcestream.ErrUnavailable
	}
	c.poolMu.Lock()
	preferred := -1
	if scope != "" {
		var exists bool
		preferred, exists = c.routes[scope]
		if !exists {
			if len(c.routeOrder) == len(c.slots)*2 {
				delete(c.routes, c.routeOrder[0])
				c.routeOrder = c.routeOrder[1:]
			}
			counts := make([]int, len(c.slots))
			for _, slot := range c.routes {
				counts[slot]++
			}
			preferred = 0
			for i := range counts {
				if counts[i] < counts[preferred] {
					preferred = i
				}
			}
			c.routes[scope] = preferred
			c.routeOrder = append(c.routeOrder, scope)
		}
	}
	var fallback *time.Timer
	var fallbackC <-chan time.Time
	defer func() {
		if fallback != nil {
			fallback.Stop()
		}
	}()
	for {
		if ctx.Err() != nil {
			c.poolMu.Unlock()
			<-c.admission
			return nil, nil, ctx.Err()
		}
		index := c.availableSlot(preferred)
		if index >= 0 {
			if preferred < 0 {
				c.nextSlot = (index + 1) % len(c.slots)
			}
			c.available[index/64] &^= 1 << (index % 64)
			c.poolMu.Unlock()
			var once sync.Once
			return c.slots[index], func() {
				once.Do(func() {
					c.poolMu.Lock()
					c.available[index/64] |= 1 << (index % 64)
					close(c.poolChanged)
					c.poolChanged = make(chan struct{})
					c.poolMu.Unlock()
					<-c.admission
				})
			}, nil
		}
		// Affinity must not waste an otherwise free slot. When all slots are
		// busy, wait for their releases instead of expiring affinity in advance.
		if preferred >= 0 && c.hasAvailableSlot() && fallback == nil {
			fallback = time.NewTimer(2 * time.Millisecond)
			fallbackC = fallback.C
		} else if !c.hasAvailableSlot() && fallback != nil {
			fallback.Stop()
			fallback = nil
			fallbackC = nil
		}
		changed := c.poolChanged
		c.poolMu.Unlock()
		select {
		case <-ctx.Done():
			<-c.admission
			return nil, nil, ctx.Err()
		case <-changed:
		case <-fallbackC:
			preferred = -1
			fallbackC = nil
		}
		c.poolMu.Lock()
	}
}
func (c *Client) hasAvailableSlot() bool {
	for _, word := range c.available {
		if word != 0 {
			return true
		}
	}
	return false
}

func (c *Client) availableSlot(preferred int) int {
	if preferred >= 0 {
		if word := c.available[preferred/64]; word&(1<<(preferred%64)) != 0 {
			return preferred
		}
		return -1
	}
	for offset := range c.slots {
		index := (c.nextSlot + offset) % len(c.slots)
		if c.available[index/64]&(1<<(index%64)) != 0 {
			return index
		}
	}
	return -1
}

func (c *Client) Ready(ctx context.Context) error {
	if len(c.health) > 0 {
		for _, client := range c.health {
			if err := executorReady(ctx, client); err != nil {
				return err
			}
		}
		return nil
	}
	return executorReady(ctx, c.http)
}
func executorReady(ctx context.Context, client *http.Client) error {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, "http://executor/readyz", nil)
	if err != nil {
		return err
	}
	resp, err := client.Do(req)
	if err != nil {
		return sourcestream.ErrUnavailable
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return sourcestream.ErrUnavailable
	}
	return nil
}
func (c *Client) execute(ctx context.Context, request streamexec.Request) (streamexec.Result, error) {
	client, release, err := c.acquire(ctx)
	if err != nil {
		return streamexec.Result{}, err
	}
	defer release()
	input, err := json.Marshal(request)
	if err != nil {
		return streamexec.Result{}, streamexec.ErrInput
	}
	if len(input) > 3*streamexec.MaxJSONBytes {
		return streamexec.Result{}, streamexec.ErrInput
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, "http://executor/execute", bytes.NewReader(input))
	if err != nil {
		return streamexec.Result{}, err
	}
	req.Header.Set("Content-Type", "application/json")
	resp, err := client.Do(req)
	if err != nil {
		return streamexec.Result{}, sourcestream.ErrUnavailable
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return streamexec.Result{}, sourcestream.ErrUnavailable
	}
	raw, err := io.ReadAll(io.LimitReader(resp.Body, streamexec.MaxJSONBytes+16*1024+1))
	if err != nil || len(raw) > streamexec.MaxJSONBytes+16*1024 {
		return streamexec.Result{}, streamexec.ErrOutput
	}
	var result streamexec.Result
	if err = json.Unmarshal(raw, &result); err != nil {
		return result, streamexec.ErrOutput
	}
	if result.Error != "" {
		return result, streamexec.WithScriptFailure(executionResultError(result.Error), result.ScriptFailure)
	}
	return result, nil
}
func (c *Client) Check(ctx context.Context, script sourcestream.ScriptDefinition) error {
	_, err := c.execute(ctx, streamexec.Request{Code: script.Code, TimeoutMs: script.TimeoutMs, CheckOnly: true})
	return err
}
func (c *Client) Transform(ctx context.Context, script sourcestream.ScriptDefinition, input any, runContext map[string]any) (sourcestream.ScriptResult, error) {
	return c.TransformWithSources(ctx, script, input, runContext, nil, nil)
}
func (c *Client) TransformWithLegacySources(ctx context.Context, script sourcestream.ScriptDefinition, input any, runContext map[string]any, aliases []string, read sourcestream.SourceReader) (sourcestream.ScriptResult, error) {
	data, err := json.Marshal(input)
	if err != nil || len(data) > streamexec.MaxJSONBytes {
		return sourcestream.ScriptResult{}, streamexec.ErrInput
	}
	contextJSON, err := json.Marshal(runContext)
	if err != nil || len(contextJSON) > streamexec.MaxJSONBytes {
		return sourcestream.ScriptResult{}, streamexec.ErrInput
	}
	result, err := c.executeLegacy(ctx, streamexec.Request{Code: script.Code, TimeoutMs: script.TimeoutMs, Input: data, Context: contextJSON, LegacySources: aliases}, read)
	if err != nil {
		return sourcestream.ScriptResult{}, err
	}
	encoded, err := json.Marshal(result)
	if err != nil || len(encoded) > streamexec.MaxJSONBytes+16*1024 {
		return sourcestream.ScriptResult{}, streamexec.ErrOutput
	}
	var output sourcestream.ScriptResult
	err = json.Unmarshal(encoded, &output)
	return output, err
}
func (c *Client) executeLegacy(ctx context.Context, request streamexec.Request, read sourcestream.SourceReader) (streamexec.Result, error) {
	if len(request.Code) == 0 || len(request.Code) > streamexec.MaxCodeBytes || request.TimeoutMs < 1 || request.TimeoutMs > streamexec.MaxTimeoutMs || len(request.LegacySources) > streamexec.MaxLegacySourceCalls {
		return streamexec.Result{}, streamexec.ErrInput
	}
	allowed := map[string]bool{}
	for _, alias := range request.LegacySources {
		if len(alias) > 1024 {
			return streamexec.Result{}, streamexec.ErrInput
		}
		allowed[alias] = true
	}
	client, release, err := c.acquire(ctx)
	if err != nil {
		return streamexec.Result{}, err
	}
	defer release()
	ctx, cancel := context.WithTimeout(ctx, time.Duration(request.TimeoutMs)*time.Millisecond)
	defer cancel()
	if request.LegacySources == nil {
		request.LegacySources = []string{}
	}
	body, writer, closePipe := controlledPipe(ctx)
	defer closePipe()
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, "http://executor/execute-sources", body)
	if err != nil {
		return streamexec.Result{}, err
	}
	req.Header.Set("Content-Type", "application/x-ndjson")
	written := make(chan error, 1)
	go func() {
		err := json.NewEncoder(writer).Encode(request)
		written <- err
		if err != nil {
			_ = writer.CloseWithError(err)
		}
	}()
	response, err := client.Do(req)
	if err != nil {
		if ctx.Err() != nil {
			return streamexec.Result{}, streamexec.ErrTimeout
		}
		return streamexec.Result{}, sourcestream.ErrUnavailable
	}
	defer response.Body.Close()
	if response.StatusCode != http.StatusOK {
		return streamexec.Result{}, sourcestream.ErrUnavailable
	}
	if err = <-written; err != nil {
		return streamexec.Result{}, streamexec.ErrExecution
	}
	frames := streamexec.NewFrameReader(response.Body)
	for calls := 0; calls <= streamexec.MaxLegacySourceCalls; calls++ {
		var frame streamexec.Frame
		if frames.Decode(&frame) != nil {
			if ctx.Err() != nil {
				return streamexec.Result{}, streamexec.ErrTimeout
			}
			return streamexec.Result{}, streamexec.ErrExecution
		}
		if frame.Type == "result" && frame.Result != nil {
			if err := completeDuplex(writer, response.Body, func() error {
				var extra streamexec.Frame
				return frames.Decode(&extra)
			}); err != nil {
				if ctx.Err() != nil {
					return streamexec.Result{}, streamexec.ErrTimeout
				}
				return streamexec.Result{}, err
			}
			if frame.Result.Error != "" {
				return streamexec.Result{}, streamexec.WithScriptFailure(executionResultError(frame.Result.Error), frame.Result.ScriptFailure)
			}
			return *frame.Result, nil
		}
		if frame.Type != "source" || frame.Call == nil || read == nil || !allowed[frame.Call.Alias] || calls == streamexec.MaxLegacySourceCalls || len(frame.Call.Options) > streamexec.MaxJSONBytes || frame.Call.TimeoutMs < 1 || frame.Call.TimeoutMs > int(streamexec.MaxSourceCallTimeout/time.Millisecond) {
			return streamexec.Result{}, streamexec.ErrSourceAccess
		}
		callCtx, callCancel := context.WithTimeout(ctx, time.Duration(frame.Call.TimeoutMs)*time.Millisecond)
		data, callErr := read(callCtx, frame.Call.Alias, frame.Call.Options)
		reply := streamexec.LegacySourceReply{Data: data}
		if callCtx.Err() != nil {
			reply = streamexec.LegacySourceReply{Error: streamexec.ErrSourceReadTimeout.Error()}
		} else if callErr != nil {
			reply = streamexec.LegacySourceReply{Error: streamexec.ErrSourceRead.Error()}
		}
		callCancel()
		if len(reply.Data) > streamexec.MaxJSONBytes {
			return streamexec.Result{}, streamexec.ErrOutput
		}
		if json.NewEncoder(writer).Encode(reply) != nil {
			return streamexec.Result{}, streamexec.ErrExecution
		}
	}
	return streamexec.Result{}, streamexec.ErrExecution
}
