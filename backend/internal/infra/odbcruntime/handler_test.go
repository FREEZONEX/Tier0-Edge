package odbcruntime

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"strings"
	"testing"
	"time"

	"backend/internal/infra/odbc"
	"backend/internal/infra/odbcdriver"
)

func post(t *testing.T, h *Handler, req odbc.Request, status int) odbc.Response {
	t.Helper()
	raw, err := json.Marshal(req)
	if err != nil {
		t.Fatal(err)
	}
	rr := httptest.NewRecorder()
	h.ServeHTTP(rr, httptest.NewRequest("POST", "/execute", bytes.NewReader(raw)))
	if rr.Code != status {
		t.Fatalf("%s: got %d, want %d", req.Kind, rr.Code, status)
	}
	var response odbc.Response
	if status == http.StatusOK && json.Unmarshal(rr.Body.Bytes(), &response) != nil {
		t.Fatal("invalid response")
	}
	return response
}

func TestGuardBeforeDriver(t *testing.T) {
	t.Setenv("TIER0_ODBC_READ_DSNS", "reads,both")
	t.Setenv("TIER0_ODBC_WRITE_DSNS", "writes,Both")
	h := New()
	req := odbc.Request{DSN: "reads", TimeoutMS: 1000, Operation: odbc.Operation{Kind: "insert"}}
	post(t, h, req, 403)
	req.Kind = "select"
	req.Statement = "SELECT 1"
	req.Limit = 1
	for _, name := range []string{"both", "writes", "unspecified"} {
		req.DSN = name
		post(t, h, req, 403)
	}
	req.DSN = "reads;uid=user"
	post(t, h, req, 400)
	req.DSN = "reads"
	req.Statement = "SELECT 1; DELETE FROM t"
	post(t, h, req, 400)
	req.DSN = "writes"
	req.Kind = "update"
	post(t, h, req, 400)
	for i := 0; i < cap(h.slots); i++ {
		h.slots <- struct{}{}
	}
	req.Kind = "probe-write"
	post(t, h, req, 503)
}

func TestODBCStatements(t *testing.T) {
	op := odbc.Operation{Kind: "update", Name: "qa.line", Columns: []string{"value"}, Keys: []string{"plant", "id"}}
	q, s, err := statements(op, "[")
	if err != nil || q != "UPDATE [qa].[line] SET [value] = ? WHERE [plant] = ? AND [id] = ?" || s != "SELECT [value] FROM [qa].[line] WHERE [plant] = ? AND [id] = ?" {
		t.Fatal(q, s, err)
	}
	op = odbc.Operation{Kind: "call", Name: "publish", Columns: []string{"id"}}
	if q, _, err = statements(op, "\""); err != nil || q != "{CALL \"publish\"(?)}" {
		t.Fatal(q, err)
	}
	op.Name = "unsafe;DROP"
	if _, _, err = statements(op, "\""); err == nil {
		t.Fatal("unsafe target")
	}
}

// Use only an isolated test database. Switch the DSN policy between phases so
// the same fixture is never authorized for both modes by one Handler.
func TestODBCHandlerIntegration(t *testing.T) {
	dsn := os.Getenv("TIER0_TEST_ODBC_DSN")
	if dsn == "" {
		t.Skip("no isolated ODBC DSN")
	}
	req := odbc.Request{DSN: dsn, Username: os.Getenv("TIER0_TEST_ODBC_USER"), Password: os.Getenv("TIER0_TEST_ODBC_PASSWORD"), TimeoutMS: 5000}
	c, err := odbcdriver.Open(req.DSN, req.Username, req.Password, false, 5)
	if err != nil {
		t.Fatal(err)
	}
	defer c.Close()
	table := fmt.Sprintf("tier0_odbc_%x", time.Now().UnixNano())
	exec := func(q string) {
		if _, err := c.ExecBatch(context.Background(), q, [][]any{{}}, false); err != nil {
			t.Fatal(err)
		}
	}
	exec("CREATE TABLE " + table + " (id INTEGER PRIMARY KEY, label VARCHAR(64))")
	defer exec("DROP TABLE " + table)
	t.Setenv("TIER0_ODBC_READ_DSNS", "")
	t.Setenv("TIER0_ODBC_WRITE_DSNS", dsn)
	write := New()
	req.Operation = odbc.Operation{Kind: "insert", Name: table, Columns: []string{"id", "label"}, Input: json.RawMessage(`{"rows":[{"id":1,"label":"0001"},{"id":2,"label":"x' --"}]}`)}
	res := post(t, write, req, 200)
	if res.Error != "" || res.Result["rowsAffected"] != float64(2) {
		t.Fatal(res)
	}
	req.Operation = odbc.Operation{Kind: "update", Name: table, Columns: []string{"label"}, Keys: []string{"id"}, Input: json.RawMessage(`{"row":{"id":1,"label":"patched"}}`)}
	res = post(t, write, req, 200)
	if res.Error != "" || res.Result["readback"].(map[string]any)["label"] != "patched" {
		t.Fatal(res)
	}
	req.Input = json.RawMessage(`{"row":{"id":999,"label":"missing"}}`)
	if res = post(t, write, req, 200); res.Error != "row-count" {
		t.Fatal(res)
	}
	t.Setenv("TIER0_ODBC_READ_DSNS", dsn)
	t.Setenv("TIER0_ODBC_WRITE_DSNS", "")
	read := New()
	post(t, read, req, 403)
	req.Operation = odbc.Operation{Kind: "select", Statement: "SELECT id,label FROM " + table + " WHERE id > ? ORDER BY id", Input: json.RawMessage("[0]"), Limit: 1}
	res = post(t, read, req, 200)
	if res.Error != "" || res.Result["truncated"] != true || !strings.Contains(fmt.Sprint(res.Result["items"]), "patched") {
		t.Fatal(res)
	}
	req.Operation = odbc.Operation{Kind: "columns", Name: table}
	res = post(t, read, req, 200)
	if res.Error != "" || res.Result["returned"] != float64(2) {
		t.Fatal(res)
	}
}
