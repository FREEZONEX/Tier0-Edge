package odbcdriver

import (
	"encoding/json"
	"math"
	"slices"
	"strconv"
	"strings"
	"unicode/utf16"
)

func validLimit(limit int) bool { return limit > 0 && limit <= 1000 }

func (c *Conn) Tables(limit int) ([]string, []map[string]any, bool, error) {
	if !validLimit(limit) {
		return nil, nil, false, ErrLimit
	}
	h, err := c.statement()
	if err != nil {
		return nil, nil, false, err
	}
	defer c.SQLFreeHandle(handleStmt, h)
	types := wide("TABLE,VIEW")
	if !success(c.SQLTablesW(h, nil, 0, nil, 0, nil, 0, &types[0], int16(len(types)-1))) {
		return nil, nil, false, c.diagnostic(handleStmt, h)
	}
	return c.result(h, limit)
}

// SQLColumns accepts search patterns. Escape wildcard characters so a name
// such as line_1 does not accidentally enumerate several tables.
func (c *Conn) Columns(table string, limit int) ([]string, []map[string]any, bool, error) {
	if !validLimit(limit) {
		return nil, nil, false, ErrLimit
	}
	if table == "" || !validText(table, 512) || strings.Count(table, ".") > 1 {
		return nil, nil, false, ErrInvalid
	}
	if esc := c.infoChar(searchEscape); esc != "" {
		table = strings.NewReplacer(esc, esc+esc, "_", esc+"_", "%", esc+"%").Replace(table)
	} else if strings.ContainsAny(table, "_%") {
		return nil, nil, false, ErrInvalid
	}
	var schema *uint16
	var schemaLen int16
	if prefix, name, ok := strings.Cut(table, "."); ok {
		if prefix == "" || name == "" {
			return nil, nil, false, ErrInvalid
		}
		parts := wide(prefix)
		schema, schemaLen = &parts[0], int16(len(parts)-1)
		table = name
	}
	h, err := c.statement()
	if err != nil {
		return nil, nil, false, err
	}
	defer c.SQLFreeHandle(handleStmt, h)
	name := wide(table)
	if !success(c.SQLColumnsW(h, nil, 0, schema, schemaLen, &name[0], int16(len(name)-1), nil, 0)) {
		return nil, nil, false, c.diagnostic(handleStmt, h)
	}
	return c.result(h, limit)
}

func (c *Conn) result(h uintptr, limit int) ([]string, []map[string]any, bool, error) {
	var count int16
	if !success(c.SQLNumResultCols(h, &count)) {
		return nil, nil, false, c.diagnostic(handleStmt, h)
	}
	if count < 1 || count > 1024 {
		return nil, nil, false, ErrLimit
	}
	columns := make([]string, count)
	types := make([]int16, count)
	seen := map[string]bool{}
	for i := range columns {
		var name [513]uint16
		var size uint64
		var n, digits, nullable int16
		if !success(c.SQLDescribeColW(h, uint16(i+1), &name[0], int16(len(name)), &n, &types[i], &size, &digits, &nullable)) {
			return nil, nil, false, c.diagnostic(handleStmt, h)
		}
		if n < 1 || int(n) >= len(name) {
			return nil, nil, false, ErrInvalid
		}
		columns[i] = string(utf16.Decode(name[:n]))
		if seen[columns[i]] {
			return nil, nil, false, ErrInvalid
		}
		seen[columns[i]] = true
	}
	// Count the column names even when the result is empty. The same
	// serialized names are repeated as keys in each row.
	header, _ := json.Marshal(columns)
	remaining := maxResultBytes - len(header) - 2
	if remaining < 0 {
		return nil, nil, false, ErrLimit
	}
	items := make([]map[string]any, 0)
	scratch := make([]uint16, 2049)
	for {
		rc := c.SQLFetch(h)
		if rc == sqlNoData {
			return columns, items, false, nil
		}
		if !success(rc) {
			return nil, nil, false, c.diagnostic(handleStmt, h)
		}
		if len(items) == limit {
			return columns, items, true, nil
		}
		remaining -= len(header) + len(columns) + 1
		if remaining < 0 {
			return nil, nil, false, ErrLimit
		}
		row := make(map[string]any, len(columns))
		for i, key := range columns {
			value, err := c.read(h, uint16(i+1), types[i], scratch, remaining)
			if err != nil {
				return nil, nil, false, err
			}
			row[key] = value
			raw, err := json.Marshal(value)
			if err != nil {
				return nil, nil, false, ErrInvalid
			}
			remaining -= len(raw)
			if remaining < 0 {
				return nil, nil, false, ErrLimit
			}
		}
		items = append(items, row)
	}
}

func (c *Conn) read(h uintptr, column uint16, typ int16, scratch []uint16, remaining int) (any, error) {
	var collected []uint16
	for {
		var n int64
		rc := c.SQLGetData(h, column, sqlWideChar, &scratch[0], int64(len(scratch)*2), &n)
		if !success(rc) {
			return nil, c.diagnostic(handleStmt, h)
		}
		if n == sqlNull && len(collected) == 0 {
			return nil, nil
		}
		// SQLGetData reports bytes, not characters, and excludes the NUL.
		// SQL_SUCCESS_WITH_INFO + 01004 means more chunks are available.
		if n != sqlNoTotal && (n < 0 || n%2 != 0) {
			return nil, ErrInvalid
		}
		if n > int64(remaining-len(collected))*2 {
			return nil, ErrLimit
		}
		if rc == sqlSuccess {
			if n < 0 || n/2 >= int64(len(scratch)) {
				return nil, ErrInvalid
			}
			body := scratch[:n/2]
			if collected != nil {
				body = append(collected, body...)
			}
			return convert(string(utf16.Decode(body)), typ)
		}
		if err := c.diagnostic(handleStmt, h); err.Error() != "ODBC SQLSTATE 01004" {
			return nil, err
		}
		// A truncated wide chunk can be shorter than the buffer at a
		// surrogate pair boundary. Bytes after the first NUL are stale.
		end := slices.Index(scratch, uint16(0))
		if end <= 0 {
			return nil, ErrInvalid
		}
		if len(collected)+end > remaining {
			return nil, ErrLimit
		}
		collected = append(collected, scratch[:end]...)
	}
}

func convert(text string, typ int16) (any, error) {
	switch typ {
	case sqlBit:
		if value, err := strconv.ParseBool(text); err == nil {
			return value, nil
		}
		return nil, ErrInvalid
	case sqlBigint, -6, 4, 5: // BIGINT, TINYINT, INTEGER, SMALLINT
		n, err := strconv.ParseInt(text, 10, 64)
		if err != nil {
			if _, err := strconv.ParseUint(text, 10, 64); err != nil {
				return nil, ErrInvalid
			}
			return text, nil
		}
		if n < -(1<<53-1) || n > 1<<53-1 {
			return text, nil
		}
		return n, nil
	case 6, 7, 8: // FLOAT, REAL, DOUBLE
		n, err := strconv.ParseFloat(text, 64)
		if err != nil || math.IsNaN(n) || math.IsInf(n, 0) {
			return nil, ErrInvalid
		}
		return n, nil
	default:
		// Character data and exact NUMERIC/DECIMAL retain leading zeros
		// and fractional precision across the JSON boundary.
		return text, nil
	}
}
