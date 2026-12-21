package oracleread

import (
	"bytes"
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"regexp"
	"strconv"
	"strings"
)

type InsertTarget struct {
	Table   string   `json:"table"`
	Columns []string `json:"columns"`
}

var identifier = regexp.MustCompile(`^[A-Za-z_][A-Za-z0-9_]{0,62}$`)

const InsertPrefix = "sql-insert:"

func ValidateTargets(targets map[string]InsertTarget) error {
	if len(targets) > 64 {
		return errors.New("too many SQL insert targets")
	}
	for name, t := range targets {
		parts := strings.Split(t.Table, ".")
		if !identifier.MatchString(name) || len(parts) > 2 || len(t.Columns) == 0 || len(t.Columns) > 64 {
			return errors.New("invalid SQL insert target")
		}
		for _, p := range parts {
			if !identifier.MatchString(p) {
				return errors.New("invalid SQL table")
			}
		}
		seen := map[string]bool{}
		for _, col := range t.Columns {
			k := strings.ToUpper(col)
			if !identifier.MatchString(col) || seen[k] {
				return errors.New("invalid or duplicate SQL column")
			}
			seen[k] = true
		}
	}
	return nil
}

// Values are carried separately from the statement. The destination and its
// ordered columns are fixed in the saved Source, including on replay.
func (t InsertTarget) Query(dialect string, input []byte) (string, []any, error) {
	if err := ValidateTargets(map[string]InsertTarget{"destination": t}); err != nil {
		return "", nil, err
	}
	var in struct {
		Row map[string]any `json:"row"`
	}
	d := json.NewDecoder(bytes.NewReader(input))
	d.UseNumber()
	d.DisallowUnknownFields()
	if len(input) > 1<<20 || d.Decode(&in) != nil || d.Decode(new(any)) != io.EOF || len(in.Row) != len(t.Columns) {
		return "", nil, errors.New("expected one row with the configured columns")
	}
	quote := func(id string) string { return `"` + id + `"` }
	bind := func(i int) string { return fmt.Sprintf(":p%d", i) }
	switch dialect {
	case "oracle":
	case "postgres", "postgresql":
		bind = func(i int) string { return "$" + strconv.Itoa(i) }
	case "mysql":
		quote = func(id string) string { return string(byte(96)) + id + string(byte(96)) }
		bind = func(int) string { return "?" }
	case "sqlserver":
		quote = func(id string) string { return "[" + id + "]" }
		bind = func(i int) string { return "@p" + strconv.Itoa(i) }
	default:
		return "", nil, errors.New("unsupported SQL insert dialect")
	}
	tables := strings.Split(t.Table, ".")
	for i, n := range tables {
		tables[i] = quote(n)
	}
	var cols, params []string
	var args []any
	for i, col := range t.Columns {
		v, ok := in.Row[col]
		if !ok {
			return "", nil, errors.New("missing configured SQL column")
		}
		switch n := v.(type) {
		case nil, bool, string:
		case json.Number:
			if i, err := n.Int64(); err == nil {
				v = i
			} else {
				v = n.String()
			}
		default:
			return "", nil, errors.New("SQL row must contain scalar values")
		}
		cols = append(cols, quote(col))
		params = append(params, bind(i+1))
		args = append(args, v)
	}
	return "INSERT INTO " + strings.Join(tables, ".") + " (" + strings.Join(cols, ",") + ") VALUES (" + strings.Join(params, ",") + ")", args, nil
}
func Insert(ctx context.Context, c *sql.Conn, dialect, query string, args []any) (map[string]any, error) {
	tx, err := c.BeginTx(ctx, nil)
	if err != nil {
		return nil, err
	}
	defer tx.Rollback()
	// Named PostgreSQL reads default to read-only on this connection. Limit the
	// override to this declared INSERT and let the server enforce privileges.
	if dialect == "postgres" || dialect == "postgresql" {
		if _, err = tx.ExecContext(ctx, "SET TRANSACTION READ WRITE"); err != nil {
			return nil, err
		}
	}
	if _, err = tx.ExecContext(ctx, query, args...); err != nil {
		return nil, err
	}
	if err = tx.Commit(); err != nil {
		return nil, err
	}
	return map[string]any{"rowsInserted": 1}, nil
}
