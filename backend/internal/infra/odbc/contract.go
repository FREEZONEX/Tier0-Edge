// Package odbc contains the private Source Runtime contract. The backend never
// imports the native driver manager or loads a library supplied by a Source.
package odbc

import (
	"bytes"
	"encoding/json"
	"errors"
	"io"
	"regexp"
	"strings"
	"unicode/utf8"
)

var (
	DSN        = regexp.MustCompile(`^[A-Za-z0-9_][A-Za-z0-9_.-]{0,31}$`)
	Identifier = regexp.MustCompile(`^[A-Za-z_][A-Za-z0-9_]{0,62}$`)
	ErrInvalid = errors.New("invalid ODBC operation")
)

const (
	UpdatePrefix = "sql-update:"
	CallPrefix   = "sql-call:"
	MaxBatch     = 100
)

type UpdateTarget struct {
	Table   string   `json:"table"`
	Columns []string `json:"columns"`
	Keys    []string `json:"keys"`
}
type Procedure struct {
	Procedure  string   `json:"procedure"`
	Parameters []string `json:"parameters"`
}

// Only the read path carries a statement. Mutation SQL is assembled at the
// driver from pre-authorized identifiers, never from script-provided text.
type Operation struct {
	Kind      string          `json:"kind"`
	Name      string          `json:"name,omitempty"`
	Columns   []string        `json:"columns,omitempty"`
	Keys      []string        `json:"keys,omitempty"`
	Statement string          `json:"statement,omitempty"`
	Limit     int             `json:"limit,omitempty"`
	Input     json.RawMessage `json:"input,omitempty"`
}
type Request struct {
	Operation
	DSN       string `json:"dsn"`
	Username  string `json:"username"`
	Password  string `json:"password"`
	TimeoutMS int    `json:"timeoutMs"`
}
type Response struct {
	Error  string         `json:"error,omitempty"`
	Result map[string]any `json:"result,omitempty"`
}

func (o Operation) Write() bool {
	return o.Kind == "insert" || o.Kind == "update" || o.Kind == "call" || o.Kind == "probe-write"
}

func (o Operation) ValidTarget() bool {
	parts := strings.Split(o.Name, ".")
	if len(parts) > 2 {
		return false
	}
	for _, s := range parts {
		if !Identifier.MatchString(s) {
			return false
		}
	}
	if o.Kind != "insert" && o.Kind != "update" && o.Kind != "call" {
		return false
	}
	if (o.Kind != "call" && len(o.Columns) == 0) || (o.Kind == "update") != (len(o.Keys) > 0) || len(o.Columns)+len(o.Keys) > 64 {
		return false
	}
	seen := map[string]bool{}
	for _, list := range [][]string{o.Columns, o.Keys} {
		for _, s := range list {
			key := strings.ToUpper(s)
			if !Identifier.MatchString(s) || seen[key] {
				return false
			}
			seen[key] = true
		}
	}
	return true
}

func scalar(value any) bool {
	switch v := value.(type) {
	case nil, bool, json.Number:
		return true
	case string:
		return !strings.ContainsRune(v, 0)
	default:
		return false
	}
}

func (o Operation) Arguments() ([][]any, error) {
	if len(o.Input) > 1<<20 || !utf8.Valid(o.Input) {
		return nil, ErrInvalid
	}
	dec := json.NewDecoder(bytes.NewReader(o.Input))
	dec.UseNumber()
	var extra any
	switch o.Kind {
	case "probe", "probe-write", "tables", "columns":
		if len(o.Input) != 0 || o.Kind == "columns" && !Identifier.MatchString(o.Name) {
			return nil, ErrInvalid
		}
		return nil, nil
	case "select":
		n, ok := Select(o.Statement)
		if !ok || o.Limit < 1 || o.Limit > 100 {
			return nil, ErrInvalid
		}
		var args []any
		if len(o.Input) > 0 && (dec.Decode(&args) != nil || dec.Decode(&extra) != io.EOF) {
			return nil, ErrInvalid
		}
		if len(args) != n {
			return nil, ErrInvalid
		}
		for _, v := range args {
			if !scalar(v) {
				return nil, ErrInvalid
			}
		}
		return [][]any{args}, nil
	}
	if !o.ValidTarget() {
		return nil, ErrInvalid
	}
	var payload map[string]any
	if dec.Decode(&payload) != nil || dec.Decode(&extra) != io.EOF || len(payload) != 1 {
		return nil, ErrInvalid
	}
	var rows []any
	if o.Kind == "call" {
		rows = []any{payload["parameters"]}
	} else if v, ok := payload["row"]; ok {
		rows = []any{v}
	} else {
		rows, _ = payload["rows"].([]any)
	}
	if len(rows) < 1 || len(rows) > MaxBatch {
		return nil, ErrInvalid
	}
	args := make([][]any, len(rows))
	for i, v := range rows {
		row, ok := v.(map[string]any)
		if !ok || len(row) != len(o.Columns)+len(o.Keys) {
			return nil, ErrInvalid
		}
		for j, names := range [][]string{o.Columns, o.Keys} {
			for _, name := range names {
				val, ok := row[name]
				if !ok || !scalar(val) || j == 1 && val == nil {
					return nil, ErrInvalid
				}
				args[i] = append(args[i], val)
			}
		}
	}
	return args, nil
}

// Select admits one conservative SELECT with positional parameters. A DSN
// restricted to a database-enforced read-only principal is still required:
// driver read-only hints and lexical checks cannot establish SQL semantics.
func Select(query string) (int, bool) {
	if len(query) > 32768 || !utf8.ValidString(query) || strings.ContainsAny(query, "\x00;#{}\\@$") || strings.Contains(query, "--") || strings.Contains(query, "/*") {
		return 0, false
	}
	query = strings.TrimSpace(query)
	n := 0
	first := true
	for i := 0; i < len(query); {
		c := query[i]
		if c == ' ' || c == '\t' || c == '\n' || c == '\r' {
			i++
			continue
		}
		if c >= 'A' && c <= 'Z' || c >= 'a' && c <= 'z' || c == '_' {
			begin := i
			for i < len(query) && word(query[i]) {
				i++
			}
			token := strings.ToUpper(query[begin:i])
			if first && token != "SELECT" {
				return 0, false
			}
			first = false
			switch token {
			case "INTO", "INSERT", "UPDATE", "DELETE", "MERGE", "CALL", "EXEC", "EXECUTE", "DROP", "CREATE", "TRUNCATE", "ALTER", "ATTACH", "DETACH", "SET", "GRANT", "REVOKE", "BACKUP", "RESTORE", "OPENQUERY", "OPENROWSET", "OPENDATASOURCE", "COPY", "LOAD", "LOCK", "PRAGMA", "NEXT", "OUTFILE", "DUMPFILE", "COMMIT", "ROLLBACK", "BEGIN", "END":
				return 0, false
			case "COUNT", "AVG", "SUM", "MIN", "MAX", "IN", "AS", "AND", "OR", "WHERE", "NOT", "SELECT", "DISTINCT", "COALESCE", "ROUND", "LOWER", "UPPER":
			default:
				if strings.HasPrefix(strings.TrimLeft(query[i:], " \t\n\r"), "(") {
					return 0, false
				}
			}
			continue
		}
		if first {
			return 0, false
		}
		switch c {
		case '\'', '"', '[', 96:
			end := c
			if c == '[' {
				end = ']'
			}
			i++
			for {
				if i == len(query) {
					return 0, false
				}
				i++
				if query[i-1] != end {
					continue
				}
				if i < len(query) && query[i] == end {
					i++
					continue
				}
				break
			}
			if strings.HasPrefix(strings.TrimLeft(query[i:], " \t\n\r"), "(") {
				return 0, false
			}
			continue
		case '?':
			n++
		default:
			if !strings.ContainsRune("0123456789.,=<>!+-*/%()|", rune(c)) {
				return 0, false
			}
		}
		i++
	}
	return n, !first && n <= 64
}
func word(c byte) bool {
	return c == '_' || c >= 'a' && c <= 'z' || c >= 'A' && c <= 'Z' || c >= '0' && c <= '9'
}
