package odbcdriver

import (
	"context"
	"encoding/json"
	"math"
	"runtime"
	"strings"
	"unsafe"
)

const (
	sqlParamInput      = 1
	sqlResetParams     = 3
	sqlClose           = 0
	sqlBit             = -7
	sqlBigint          = -5
	sqlDecimal         = 3
	sqlWideLongVarchar = -10
	sqlWideVarchar     = -9
	sqlWideChar        = -8
	cSignedBigint      = -25
)

func (c *Conn) prepare(query string) (uintptr, error) {
	if strings.TrimSpace(query) == "" || !validText(query, 32768) {
		return 0, ErrInvalid
	}
	h, err := c.statement()
	if err != nil {
		return 0, err
	}
	sql := wide(query)
	if !success(c.SQLPrepareW(h, &sql[0], int32(len(sql)-1))) {
		err := c.diagnostic(handleStmt, h)
		c.SQLFreeHandle(handleStmt, h)
		return 0, err
	}
	return h, nil
}

// SQLBindParameter retains both the data pointer and the SQLLEN indicator
// until SQL_RESET_PARAMS or statement destruction. Keep each buffer pinned.
func (c *Conn) bind(h uintptr, args []any, pins *runtime.Pinner) error {
	if len(args) > 1024 {
		return ErrLimit
	}
	for i, value := range args {
		var (
			cType, sqlType int16  = sqlWideChar, sqlWideVarchar
			precision      uint64 = 1
			scale          int16
			size, length   int64
			data           unsafe.Pointer
		)
		if n, ok := value.(json.Number); ok {
			if n64, err := n.Int64(); err == nil {
				value = n64
			}
		}
		switch v := value.(type) {
		case nil:
			length = sqlNull
		case int64:
			cType, sqlType, precision = cSignedBigint, sqlBigint, 19
			data, size = unsafe.Pointer(&v), 8
		case bool:
			cType, sqlType = sqlBit, sqlBit
			var bit byte
			if v {
				bit = 1
			}
			data, size = unsafe.Pointer(&bit), 1
		case string, json.Number:
			s, ok := v.(string)
			if !ok {
				s = v.(json.Number).String()
			}
			if !validText(s, maxResultBytes) {
				return ErrInvalid
			}
			buf := wide(s)
			length = int64(2 * (len(buf) - 1))
			size = length + 2
			precision = uint64(max(1, len(buf)-1))
			data = unsafe.Pointer(&buf[0])
			if ok && precision > 4000 {
				sqlType = sqlWideLongVarchar
			}
			if !ok {
				if len(s) > 128 || !json.Valid([]byte(s)) || strings.ContainsAny(s, "Ee") {
					return ErrInvalid
				}
				number := strings.TrimPrefix(s, "-")
				whole, fraction, _ := strings.Cut(number, ".")
				precision = uint64(len(whole) + len(fraction))
				scale = int16(len(fraction))
				sqlType = sqlDecimal
			}
		default:
			return ErrInvalid
		}
		if data != nil {
			pins.Pin(data)
		}
		pins.Pin(&length)
		if c.SQLBindParameter(h, uint16(i+1), sqlParamInput, cType, sqlType, precision, scale, data, size, &length) != sqlSuccess {
			return c.diagnostic(handleStmt, h)
		}
	}
	return nil
}

// ExecBatch sends one prepared operation in a transaction. An unavailable
// affected-row count is not evidence of success for a targeted update.
func (c *Conn) ExecBatch(ctx context.Context, query string, rows [][]any, exactOne bool) (int64, error) {
	return c.write(ctx, query, rows, exactOne, nil)
}

// Update reads the targeted row back inside the same transaction. If the key
// no longer uniquely identifies a row, the write is rolled back.
func (c *Conn) Update(ctx context.Context, update string, args []any, readback string, keyArgs []any) (map[string]any, error) {
	var result map[string]any
	_, err := c.write(ctx, update, [][]any{args}, true, func() error {
		_, items, truncated, err := c.Query(readback, keyArgs, 1)
		if err != nil {
			return err
		}
		if len(items) != 1 || truncated {
			return ErrRowCount
		}
		result = items[0]
		return nil
	})
	if err != nil {
		return nil, err
	}
	return result, nil
}

func (c *Conn) write(ctx context.Context, query string, rows [][]any, exactOne bool, beforeCommit func() error) (affected int64, err error) {
	if c.readOnly {
		return 0, ErrReadOnly
	}
	if len(rows) == 0 || len(rows) > 1000 {
		return 0, ErrLimit
	}
	if err = ctx.Err(); err != nil {
		return 0, err
	}
	defer func() {
		if err != nil && c.connected && !success(c.SQLEndTran(handleDBC, c.dbc, sqlRollback)) {
			err = ErrUnknown
		}
	}()
	affected, err = c.execute(ctx, query, rows, exactOne)
	if err != nil {
		return 0, err
	}
	if err = ctx.Err(); err != nil {
		return 0, err
	}
	if beforeCommit != nil {
		if err = beforeCommit(); err != nil {
			return 0, err
		}
	}
	if err = ctx.Err(); err != nil {
		return 0, err
	}
	if !success(c.SQLEndTran(handleDBC, c.dbc, sqlCommit)) {
		return 0, ErrUnknown
	}
	return affected, nil
}

func (c *Conn) execute(ctx context.Context, query string, rows [][]any, exactOne bool) (affected int64, err error) {
	h, err := c.prepare(query)
	if err != nil {
		return 0, err
	}
	var pins runtime.Pinner
	defer pins.Unpin()
	defer c.SQLFreeHandle(handleStmt, h)
	for _, args := range rows {
		if err = ctx.Err(); err != nil {
			return 0, err
		}
		if len(args) != len(rows[0]) {
			return 0, ErrInvalid
		}
		if err = c.bind(h, args, &pins); err != nil {
			return 0, err
		}
		if err = ctx.Err(); err != nil {
			return 0, err
		}
		// Do not accept SQL_SUCCESS_WITH_INFO here: it can signal truncation.
		rc := c.SQLExecute(h)
		if rc != sqlSuccess && rc != sqlNoData {
			return 0, c.diagnostic(handleStmt, h)
		}
		var count int64
		if rc != sqlNoData && !success(c.SQLRowCount(h, &count)) {
			return 0, c.diagnostic(handleStmt, h)
		}
		if exactOne && count != 1 {
			return 0, ErrRowCount
		}
		if count < 0 || affected < 0 || count > math.MaxInt64-affected {
			affected = -1
		} else {
			affected += count
		}
		// A procedure can report errors after its first result set.
		for {
			rc = c.SQLMoreResults(h)
			if rc == sqlNoData {
				break
			}
			if rc != sqlSuccess {
				return 0, c.diagnostic(handleStmt, h)
			}
			if exactOne {
				return 0, ErrRowCount
			}
			affected = -1
			if err = ctx.Err(); err != nil {
				return 0, err
			}
		}
		if !success(c.SQLFreeStmt(h, sqlClose)) || !success(c.SQLFreeStmt(h, sqlResetParams)) {
			return 0, c.diagnostic(handleStmt, h)
		}
		pins.Unpin()
	}
	return affected, nil
}

func (c *Conn) Query(query string, args []any, limit int) ([]string, []map[string]any, bool, error) {
	if !validLimit(limit) {
		return nil, nil, false, ErrLimit
	}
	h, err := c.prepare(query)
	if err != nil {
		return nil, nil, false, err
	}
	var pins runtime.Pinner
	defer pins.Unpin()
	defer c.SQLFreeHandle(handleStmt, h)
	if err := c.bind(h, args, &pins); err != nil {
		return nil, nil, false, err
	}
	if !success(c.SQLExecute(h)) {
		return nil, nil, false, c.diagnostic(handleStmt, h)
	}
	return c.result(h, limit)
}
