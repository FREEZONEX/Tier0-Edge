package odbcdriver

import (
	"context"
	"errors"
	"math"
	"os"
	"strings"
	"testing"
)

func TestInvalidConnectionInput(t *testing.T) {
	for _, dsn := range []string{"", "Driver=SQLServer;Server=localhost", "a\x00b", "./test.dsn", "../DSN", strings.Repeat("界", 33)} {
		if _, err := Open(dsn, "", "", true, 5); !errors.Is(err, ErrInvalid) {
			t.Errorf("bad DSN accepted: %q", dsn)
		}
	}
	for _, timeout := range []int{-1, 0, 301} {
		if _, err := Open("test", "", "", true, timeout); !errors.Is(err, ErrInvalid) {
			t.Errorf("timeout %d", timeout)
		}
	}
}

func TestMissingManager(t *testing.T) {
	if os.Getenv("TIER0_TEST_NO_ODBC_MANAGER") != "1" {
		t.Skip("requires an image without a driver manager")
	}
	if _, err := Open("missing", "", "", true, 5); !errors.Is(err, ErrUnavailable) {
		t.Fatalf("got %v", err)
	}
}

func TestODBCScalars(t *testing.T) {
	for _, tc := range []struct {
		src      string
		typ      int16
		expected any
	}{
		{"000123", sqlWideVarchar, "000123"},
		{"9.9900", sqlDecimal, "9.9900"},
		{"9007199254740991", sqlBigint, int64(9007199254740991)},
		{"-9007199254740992", sqlBigint, "-9007199254740992"},
		{"18446744073709551615", sqlBigint, "18446744073709551615"},
		{"123.125", 8, 123.125},
		{"1", sqlBit, true},
	} {
		if got, err := convert(tc.src, tc.typ); err != nil || got != tc.expected {
			t.Errorf("conversion %q: %v (%v)", tc.src, got, err)
		}
	}
	for _, input := range []string{"NaN", "-Inf", "not a number"} {
		if _, err := convert(input, 8); !errors.Is(err, ErrInvalid) {
			t.Fatalf("accepted %q", input)
		}
	}
}

func TestDriverLengthValidation(t *testing.T) {
	c := &Conn{manager: &manager{}}
	for _, n := range []int64{-2, sqlNoTotal, 3, 128, math.MaxInt64 - 1} {
		c.SQLGetData = func(_ uintptr, _ uint16, _ int16, _ *uint16, _ int64, length *int64) int16 {
			*length = n
			return sqlSuccess
		}
		if _, err := c.read(1, 1, sqlWideVarchar, make([]uint16, 64), 1024); err == nil {
			t.Errorf("invalid driver length %d", n)
		}
	}
}

func TestDiagnosticsDiscardSensitiveText(t *testing.T) {
	m := manager{SQLGetDiagRecW: func(_ int16, _ uintptr, _ int16, state *uint16, _ *int32, msg *uint16, _ int16, _ *int16) int16 {
		*state = '?'
		*msg = 'X'
		return sqlInfo
	}}
	if err := m.diagnostic(handleDBC, 1); err.Error() != "ODBC operation failed" {
		t.Fatal(err)
	}
}

func TestWriteOutcome(t *testing.T) {
	for _, tc := range []struct {
		name         string
		count        int64
		cancel       bool
		failCommit   bool
		failRollback bool
		wantErr      error
	}{
		{"single row", 1, false, false, false, nil},
		{"missing row", 0, false, false, false, ErrRowCount},
		{"too many rows", 2, false, false, false, ErrRowCount},
		{"unknown count", -1, false, false, false, ErrRowCount},
		{"deadline before commit", 1, true, false, false, context.Canceled},
		{"unconfirmed commit", 1, false, true, false, ErrUnknown},
		{"unconfirmed rollback", 2, false, false, true, ErrUnknown},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ctx, cancel := context.WithCancel(context.Background())
			defer cancel()
			executions, commits, rollbacks := 0, 0, 0
			m := manager{
				SQLAllocHandle:  func(_ int16, _ uintptr, h *uintptr) int16 { *h = 1; return sqlSuccess },
				SQLFreeHandle:   func(int16, uintptr) int16 { return sqlSuccess },
				SQLSetStmtAttrW: func(uintptr, int32, uintptr, int32) int16 { return sqlSuccess },
				SQLPrepareW:     func(uintptr, *uint16, int32) int16 { return sqlSuccess },
				SQLExecute: func(uintptr) int16 {
					executions++
					if tc.cancel {
						cancel()
					}
					return sqlSuccess
				},
				SQLRowCount:    func(_ uintptr, n *int64) int16 { *n = tc.count; return sqlSuccess },
				SQLMoreResults: func(uintptr) int16 { return sqlNoData },
				SQLFreeStmt:    func(uintptr, uint16) int16 { return sqlSuccess },
				SQLEndTran: func(_ int16, _ uintptr, action int16) int16 {
					if action == sqlCommit {
						commits++
						if tc.failCommit {
							return -1
						}
					} else {
						rollbacks++
						if tc.failRollback {
							return -1
						}
					}
					return sqlSuccess
				},
			}
			c := Conn{manager: &m, connected: true}
			_, err := c.ExecBatch(ctx, "INSERT INTO t VALUES (1)", [][]any{{}}, true)
			if !errors.Is(err, tc.wantErr) || executions != 1 || commits > 1 || (commits == 1) != (tc.failCommit || tc.wantErr == nil) || (rollbacks == 1) != (tc.wantErr != nil) {
				t.Fatalf("result=%v, executions=%d, commits=%d, rollbacks=%d", err, executions, commits, rollbacks)
			}
		})
	}
}
