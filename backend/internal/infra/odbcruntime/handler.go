// Package odbcruntime is linked into Source Runtime only. Drivers are loaded
// lazily and never participate in aggregate readiness.
package odbcruntime

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"os"
	"runtime"
	"strings"
	"time"

	"backend/internal/infra/odbc"
	"backend/internal/infra/odbcdriver"
)

type Handler struct {
	read, write map[string]bool
	slots       chan struct{}
}

func New() *Handler {
	names := func(key string) map[string]bool {
		allowed := map[string]bool{}
		for _, raw := range strings.Split(os.Getenv(key), ",") {
			if name := strings.TrimSpace(raw); odbc.DSN.MatchString(name) {
				allowed[strings.ToLower(name)] = true
			}
		}
		return allowed
	}
	return &Handler{names("TIER0_ODBC_READ_DSNS"), names("TIER0_ODBC_WRITE_DSNS"), make(chan struct{}, 8)}
}

func (h *Handler) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost || r.URL.Path != "/execute" {
		http.NotFound(w, r)
		return
	}
	var req odbc.Request
	dec := json.NewDecoder(http.MaxBytesReader(w, r.Body, 2<<20))
	dec.DisallowUnknownFields()
	var trailing any
	if dec.Decode(&req) != nil || dec.Decode(&trailing) != io.EOF || !odbc.DSN.MatchString(req.DSN) || req.TimeoutMS < 1 || req.TimeoutMS > 45000 {
		w.WriteHeader(http.StatusBadRequest)
		return
	}
	name := strings.ToLower(req.DSN)
	if h.read[name] == h.write[name] || req.Write() != h.write[name] {
		w.WriteHeader(http.StatusForbidden)
		return
	}
	args, err := req.Arguments()
	if err != nil {
		w.WriteHeader(http.StatusBadRequest)
		return
	}
	ctx, cancel := context.WithTimeout(r.Context(), time.Duration(req.TimeoutMS)*time.Millisecond)
	defer cancel()
	// A native driver may ignore an ODBC timeout. Keep its slot until the
	// blocking call actually returns, even if the IPC client has gone away.
	select {
	case h.slots <- struct{}{}:
	default:
		w.WriteHeader(http.StatusServiceUnavailable)
		return
	}
	done := make(chan odbc.Response, 1)
	go func() {
		defer func() { <-h.slots }()
		runtime.LockOSThread()
		defer runtime.UnlockOSThread()
		defer func() {
			if recover() != nil {
				done <- odbc.Response{Error: "driver"}
			}
		}()
		result, err := run(ctx, req, args)
		if err != nil {
			code := "driver"
			switch {
			case errors.Is(err, odbcdriver.ErrUnknown):
				code = "unknown"
			case errors.Is(err, odbcdriver.ErrUnavailable):
				code = "unavailable"
			case errors.Is(err, odbcdriver.ErrRowCount):
				code = "row-count"
			case errors.Is(err, odbcdriver.ErrLimit):
				code = "limit"
			case errors.Is(err, odbcdriver.ErrReadOnly):
				code = "read-only"
			case errors.Is(err, odbcdriver.ErrInvalid):
				code = "invalid"
			case strings.HasPrefix(err.Error(), "ODBC SQLSTATE "):
				code = err.Error()
			}
			done <- odbc.Response{Error: code}
			return
		}
		done <- odbc.Response{Result: result}
	}()
	select {
	case <-ctx.Done():
		w.WriteHeader(http.StatusGatewayTimeout)
	case response := <-done:
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(response)
	}
}

func run(ctx context.Context, req odbc.Request, args [][]any) (map[string]any, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	conn, err := odbcdriver.Open(req.DSN, req.Username, req.Password, !req.Write(), (req.TimeoutMS+999)/1000)
	if err != nil {
		return nil, err
	}
	defer conn.Close()
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	switch req.Kind {
	case "probe", "probe-write":
		return map[string]any{"connected": true}, nil
	case "tables", "columns", "select":
		var cols []string
		var rows []map[string]any
		var truncated bool
		switch req.Kind {
		case "tables":
			cols, rows, truncated, err = conn.Tables(500)
		case "columns":
			cols, rows, truncated, err = conn.Columns(req.Name, 1000)
		case "select":
			cols, rows, truncated, err = conn.Query(req.Statement, args[0], req.Limit)
		}
		if err != nil {
			return nil, err
		}
		return map[string]any{"columns": cols, "items": rows, "returned": len(rows), "truncated": truncated}, nil
	}
	query, verify, err := statements(req.Operation, conn.Quote())
	if err != nil {
		return nil, err
	}
	result := map[string]any{"receipt": "operation-accepted", "operation": req.Kind}
	if req.Kind == "update" && len(args) == 1 {
		row, err := conn.Update(ctx, query, args[0], verify, args[0][len(req.Columns):])
		if err != nil {
			return nil, err
		}
		result["readback"], result["rowsAffected"] = row, 1
	} else {
		n, err := conn.ExecBatch(ctx, query, args, req.Kind != "call")
		if err != nil {
			return nil, err
		}
		if n >= 0 {
			result["rowsAffected"] = n
		}
	}
	return result, nil
}

func statements(o odbc.Operation, quote string) (string, string, error) {
	if !o.ValidTarget() {
		return "", "", odbc.ErrInvalid
	}
	end := quote
	switch quote {
	case "[":
		end = "]"
	case "\"", "`", "":
	default:
		return "", "", odbc.ErrInvalid
	}
	name := quote + strings.ReplaceAll(o.Name, ".", end+"."+quote) + end
	var cols, set, conditions, params []string
	for _, col := range o.Columns {
		q := quote + col + end
		cols = append(cols, q)
		set = append(set, q+" = ?")
		params = append(params, "?")
	}
	for _, key := range o.Keys {
		conditions = append(conditions, quote+key+end+" = ?")
	}
	p := "(" + strings.Join(params, ", ") + ")"
	switch o.Kind {
	case "insert":
		return "INSERT INTO " + name + " (" + strings.Join(cols, ", ") + ") VALUES " + p, "", nil
	case "update":
		where := " WHERE " + strings.Join(conditions, " AND ")
		return "UPDATE " + name + " SET " + strings.Join(set, ", ") + where, "SELECT " + strings.Join(cols, ", ") + " FROM " + name + where, nil
	default:
		if len(params) == 0 {
			p = ""
		}
		return "{CALL " + name + p + "}", "", nil
	}
}
