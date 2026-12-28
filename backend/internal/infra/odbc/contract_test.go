package odbc

import (
	"encoding/json"
	"strings"
	"testing"
)

func TestODBCQueryScope(t *testing.T) {
	for _, query := range []string{"SELECT count(*) FROM [table] WHERE a > ?", "select '?' AS name, x from t where a = ? order by x", "SELECT * FROM QA WHERE brand IN ('BLUE','O''Neil') AND id=?"} {
		if n, ok := Select(query); !ok || n != 1 {
			t.Fatal(query, n, ok)
		}
	}
	for _, q := range []string{"", "DELETE FROM t", "SELECT x INTO t FROM t2", "SELECT 1; UPDATE t SET x=1", "SELECT side_effect (1)", "select \"func\"()", "select x from a -- tail", "SELECT /*driver*/ 1", "select ? from t FOR UPDATE", "SELECT 1\x00", "select 'unclosed"} {
		if _, ok := Select(q); ok {
			t.Error("accepted", q)
		}
	}
}

func TestODBCArguments(t *testing.T) {
	op := Operation{Kind: "update", Name: "test", Keys: []string{"id"}, Columns: []string{"sample", "label"}}
	for _, raw := range []string{`{"row":{"id":null,"sample":1,"label":""}}`, `{"row":{"id":1,"label":"x"}}`, `{"row":{"id":1,"sample":[],"label":""}}`, `{"row":{"id":1,"sample":1,"label":""},"where":"1=1"}`, `{"rows":[]}`, `{"rows":[` + strings.Repeat(`{"id":1,"label":"x","sample":2},`, 100) + `{}]}`} {
		op.Input = json.RawMessage(raw)
		if _, err := op.Arguments(); err == nil {
			t.Fatal("accepted invalid input")
		}
	}
	op.Input = json.RawMessage(`{"row":{"id":9007199254740993,"label":"0001","sample":null}}`)
	args, err := op.Arguments()
	if err != nil || len(args) != 1 || args[0][0] != nil || args[0][1] != "0001" || args[0][2] != json.Number("9007199254740993") {
		t.Fatal(args, err)
	}
	op.Keys = []string{"LABEL"}
	if op.ValidTarget() {
		t.Fatal("duplicate key")
	}
}
