package odbcdriver

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"strings"
	"testing"
	"time"
)

// Set TIER0_TEST_ODBC_DSN only for an isolated test database. The test uses
// a unique table and drops it before returning.
func TestDriverIntegration(t *testing.T) {
	dsn := os.Getenv("TIER0_TEST_ODBC_DSN")
	if dsn == "" {
		t.Skip("no isolated ODBC DSN")
	}
	user, password := os.Getenv("TIER0_TEST_ODBC_USER"), os.Getenv("TIER0_TEST_ODBC_PASSWORD")
	open := func(ro bool) *Conn {
		c, err := Open(dsn, user, password, ro, 5)
		if err != nil {
			t.Fatal("open", err)
		}
		t.Cleanup(c.Close)
		return c
	}
	ctx := context.Background()
	w := open(false)
	if w.Quote() == "" {
		t.Fatal("expected identifier quoting")
	}
	table := fmt.Sprintf("test_odbc_%x", time.Now().UnixNano())
	ddl := func(q string) {
		if _, err := w.ExecBatch(ctx, q, [][]any{{}}, false); err != nil {
			t.Fatal("DDL", err)
		}
	}
	labelType := "VARCHAR(20000)"
	if os.Getenv("TIER0_TEST_ODBC_DIALECT") == "sqlserver" {
		labelType = "NVARCHAR(MAX)"
	}
	ddl("CREATE TABLE " + table + " (id INTEGER PRIMARY KEY, label " + labelType + ", amount DECIMAL(12,2), counter BIGINT)")
	defer ddl("DROP TABLE " + table)
	text := "測試' – Ü 🏭"
	large := strings.Repeat("äB", 3000)
	insert := "INSERT INTO " + table + " (id,label,amount,counter) VALUES (?,?,?,?)"
	rows := [][]any{{int64(1), text, json.Number("42.25"), int64(9007199254740992)}, {int64(2), large, nil, int64(0)}}
	if n, err := w.ExecBatch(ctx, insert, rows, true); err != nil || n != 2 {
		t.Fatalf("insert %d: %v", n, err)
	}
	if _, err := w.ExecBatch(ctx, insert, [][]any{{int64(3), "0001", nil, int64(1)}, rows[0]}, true); err == nil {
		t.Fatal("expected duplicate key")
	}
	read := func() {
		r := open(true)
		defer r.Close()
		if _, err := r.ExecBatch(ctx, insert, rows, true); !errors.Is(err, ErrReadOnly) {
			t.Fatal("read-only write")
		}
		_, tables, _, err := r.Tables(100)
		if err != nil || len(tables) == 0 {
			t.Fatalf("tables %d: %v", len(tables), err)
		}
		_, cols, _, err := r.Columns(table, 10)
		if err != nil || len(cols) != 4 {
			t.Fatalf("columns %d: %v", len(cols), err)
		}
		query := "SELECT id,label,amount,counter FROM " + table + " WHERE id>=? ORDER BY id"
		_, values, more, err := r.Query(query, []any{int64(1)}, 2)
		if err != nil || len(values) != 2 || more {
			t.Fatalf("query %d, more %v: %v", len(values), more, err)
		}
		if values[0]["label"] != text || fmt.Sprint(values[0]["amount"]) != "42.25" || values[1]["amount"] != nil || values[1]["label"] != large || values[0]["counter"] != "9007199254740992" {
			t.Fatalf("row mismatch %#v, label size %d, amount %#v", values[0], len(fmt.Sprint(values[1]["label"])), values[1]["amount"])
		}
		if _, items, more, err := r.Query(query, []any{int64(1)}, 1); err != nil || len(items) != 1 || !more {
			t.Fatal("truncation", err)
		}
	}
	read()
	update := "UPDATE " + table + " SET label=? WHERE id=?"
	readback := "SELECT label FROM " + table + " WHERE id=?"
	if _, err := w.Update(ctx, update, []any{"discard", int64(1)}, readback, []any{int64(10)}); !errors.Is(err, ErrRowCount) {
		t.Fatal("readback conflict", err)
	}
	if _, err := w.ExecBatch(ctx, "UPDATE "+table+" SET label=?", [][]any{{"discard"}}, true); !errors.Is(err, ErrRowCount) {
		t.Fatal("multirow update", err)
	}
	read()
	got, err := w.Update(ctx, update, []any{"0001", int64(1)}, readback, []any{int64(1)})
	if err != nil || got["label"] != "0001" {
		t.Fatalf("readback=%v err=%v", got, err)
	}
	// Exercise the same ODBC call escape used by declared procedure targets.
	procedure := table + "_set"
	switch os.Getenv("TIER0_TEST_ODBC_DIALECT") {
	case "sqlserver":
		ddl("CREATE PROCEDURE " + procedure + " @v NVARCHAR(20) AS UPDATE " + table + " SET label=@v WHERE id=1")
		defer ddl("DROP PROCEDURE " + procedure)
	case "postgresql":
		ddl("CREATE FUNCTION " + procedure + "(v VARCHAR) RETURNS void LANGUAGE SQL AS 'UPDATE " + table + " SET label=v WHERE id=1'")
		defer ddl("DROP FUNCTION " + procedure + "(VARCHAR)")
	default:
		return
	}
	q := w.Quote()
	if _, err := w.ExecBatch(ctx, "{CALL "+q+procedure+q+"(?)}", [][]any{{"procedure"}}, false); err != nil {
		t.Fatal("procedure", err)
	}
	r := open(true)
	defer r.Close()
	_, gotRows, _, err := r.Query(readback, []any{int64(1)}, 1)
	if err != nil || len(gotRows) != 1 || gotRows[0]["label"] != "procedure" {
		t.Fatalf("procedure readback=%v err=%v", gotRows, err)
	}
}
