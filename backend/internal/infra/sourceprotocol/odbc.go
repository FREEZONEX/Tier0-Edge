package sourceprotocol

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net"
	"net/http"
	"strings"
	"time"

	"backend/internal/domain/sourcestream"
	"backend/internal/infra/localipc"
	"backend/internal/infra/odbc"
)

type ODBC struct{ client *http.Client }

func NewODBC(socket string) *ODBC {
	return &ODBC{&http.Client{
		Transport:     &http.Transport{DialContext: func(ctx context.Context, _, _ string) (net.Conn, error) { return localipc.Dial(ctx, socket) }, MaxConnsPerHost: 8, IdleConnTimeout: 10 * time.Second},
		CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse },
	}}
}

func (d *ODBC) Probe(ctx context.Context, id int64, def sourcestream.RuntimeSource, c sourcestream.Credential) error {
	op := odbc.Operation{Kind: "probe"}
	if def.ODBCWritable() {
		op.Kind = "probe-write"
	}
	_, err := d.execute(ctx, def, c, op)
	return err
}

func (d *ODBC) Discover(ctx context.Context, id int64, def sourcestream.RuntimeSource, c sourcestream.Credential, parent string) ([]sourcestream.NativeResource, error) {
	op := odbc.Operation{Kind: "tables"}
	key := "TABLE_NAME"
	if table, ok := strings.CutPrefix(parent, "odbc:columns."); ok {
		op.Kind, op.Name, key = "columns", table, "COLUMN_NAME"
	} else if parent != "odbc:tables" {
		return nil, ErrProtocol
	}
	result, err := d.execute(ctx, def, c, op)
	if err != nil {
		return nil, err
	}
	items, ok := result["items"].([]any)
	if !ok {
		return nil, ErrProtocol
	}
	resources := make([]sourcestream.NativeResource, 0, len(items))
	for i, item := range items {
		row, ok := item.(map[string]any)
		if !ok {
			return nil, ErrProtocol
		}
		metadata := map[string]any{}
		for k, v := range row {
			metadata[strings.ToUpper(k)] = v
		}
		name, ok := metadata[key].(string)
		if !ok || name == "" {
			continue
		}
		if op.Kind == "columns" && metadata["TABLE_NAME"] != op.Name {
			continue
		}
		metadata["truncated"] = result["truncated"]
		resources = append(resources, sourcestream.NativeResource{ID: fmt.Sprintf("%s:%d", parent, i), Name: name, Metadata: metadata})
	}
	return resources, nil
}

func (d *ODBC) Invoke(ctx context.Context, id int64, def sourcestream.RuntimeSource, c sourcestream.Credential, ref string, input any) (any, error) {
	op, ok := input.(odbc.Operation)
	if !ok {
		return nil, ErrProtocol
	}
	return d.execute(ctx, def, c, op)
}

func (d *ODBC) execute(ctx context.Context, def sourcestream.RuntimeSource, c sourcestream.Credential, op odbc.Operation) (map[string]any, error) {
	if !def.IsODBC() || def.ODBCWritable() != op.Write() || c.Kind != "basic" {
		return nil, ErrProtocol
	}
	timeout := def.SQL.QueryTimeoutMs
	if timeout == 0 {
		timeout = 10000
	}
	ctx, cancel := context.WithTimeout(ctx, time.Duration(timeout)*time.Millisecond)
	defer cancel()
	deadline, _ := ctx.Deadline()
	body, err := json.Marshal(odbc.Request{Operation: op, DSN: strings.TrimPrefix(def.Endpoint, "odbc://"), Username: c.Username, Password: c.Secret, TimeoutMS: max(1, int(time.Until(deadline).Milliseconds()))})
	if err != nil {
		return nil, ErrProtocol
	}
	// A stream body without a replay function prevents transport-level retries.
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, "http://source-runtime/odbc/execute", io.NopCloser(bytes.NewReader(body)))
	if err != nil {
		return nil, err
	}
	req.ContentLength = int64(len(body))
	req.Header.Set("Content-Type", "application/json")
	res, err := d.client.Do(req)
	if err != nil {
		if ctx.Err() != nil {
			return nil, ctx.Err()
		}
		return nil, sourcestream.ErrUnavailable
	}
	defer res.Body.Close()
	switch res.StatusCode {
	case http.StatusForbidden:
		return nil, fmt.Errorf("ODBC DSN not enabled for this access mode: %w", sourcestream.ErrForbidden)
	case http.StatusGatewayTimeout:
		return nil, context.DeadlineExceeded
	case http.StatusOK:
	default:
		return nil, sourcestream.ErrUnavailable
	}
	dec := json.NewDecoder(io.LimitReader(res.Body, 2<<20))
	dec.UseNumber()
	var response odbc.Response
	if dec.Decode(&response) != nil {
		return nil, ErrProtocol
	}
	if response.Error != "" {
		if response.Error == "unknown" {
			return nil, sourcestream.ErrUnknownResult
		}
		return nil, fmt.Errorf("ODBC: %s", response.Error)
	}
	if response.Result == nil {
		return nil, ErrProtocol
	}
	return response.Result, nil
}
