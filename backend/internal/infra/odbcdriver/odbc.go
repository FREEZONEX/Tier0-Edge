// Package odbcdriver calls the host ODBC 3 driver manager from Source Runtime.
// A Conn belongs to one operation. The caller bounds concurrent operations.
package odbcdriver

import (
	"errors"
	"strings"
	"sync"
	"unicode"
	"unicode/utf16"
	"unicode/utf8"
	"unsafe"
)

var (
	ErrUnavailable = errors.New("ODBC driver manager unavailable")
	ErrInvalid     = errors.New("invalid ODBC input or driver response")
	ErrLimit       = errors.New("ODBC size limit exceeded")
	ErrReadOnly    = errors.New("ODBC connection is read only")
	ErrRowCount    = errors.New("ODBC write did not affect exactly one row")
	ErrUnknown     = errors.New("ODBC transaction outcome unknown")
	getManager     = sync.OnceValues(loadManager)
)

// ODBC 3.8 sql.h, sqlext.h and sqlucode.h. Both supported ABIs have 64-bit
// SQLLEN/SQLULEN, 32-bit SQLINTEGER, and 16-bit SQLRETURN and SQLWCHAR.
type manager struct {
	SQLAllocHandle     func(int16, uintptr, *uintptr) int16
	SQLFreeHandle      func(int16, uintptr) int16
	SQLSetEnvAttr      func(uintptr, int32, uintptr, int32) int16
	SQLSetConnectAttrW func(uintptr, int32, uintptr, int32) int16
	SQLSetStmtAttrW    func(uintptr, int32, uintptr, int32) int16
	SQLGetInfoW        func(uintptr, uint16, *uint16, int16, *int16) int16
	SQLGetDiagRecW     func(int16, uintptr, int16, *uint16, *int32, *uint16, int16, *int16) int16
	SQLConnectW        func(uintptr, *uint16, int16, *uint16, int16, *uint16, int16) int16
	SQLDisconnect      func(uintptr) int16
	SQLEndTran         func(int16, uintptr, int16) int16
	SQLTablesW         func(uintptr, *uint16, int16, *uint16, int16, *uint16, int16, *uint16, int16) int16
	SQLColumnsW        func(uintptr, *uint16, int16, *uint16, int16, *uint16, int16, *uint16, int16) int16
	SQLPrepareW        func(uintptr, *uint16, int32) int16
	SQLBindParameter   func(uintptr, uint16, int16, int16, int16, uint64, int16, unsafe.Pointer, int64, *int64) int16
	SQLExecute         func(uintptr) int16
	SQLMoreResults     func(uintptr) int16
	SQLRowCount        func(uintptr, *int64) int16
	SQLNumResultCols   func(uintptr, *int16) int16
	SQLDescribeColW    func(uintptr, uint16, *uint16, int16, *int16, *int16, *uint64, *int16, *int16) int16
	SQLFetch           func(uintptr) int16
	SQLGetData         func(uintptr, uint16, int16, *uint16, int64, *int64) int16
	SQLFreeStmt        func(uintptr, uint16) int16
}

const (
	handleEnv        = 1
	handleDBC        = 2
	handleStmt       = 3
	sqlSuccess       = 0
	sqlInfo          = 1
	sqlNoData        = 100
	sqlNull          = -1
	sqlNoTotal       = -4
	sqlCommit        = 0
	sqlRollback      = 1
	attrODBCVersion  = 200
	odbcVersion3     = 3
	attrAccessMode   = 101
	attrAutocommit   = 102
	attrLoginTimeout = 103
	attrQueryTimeout = 0
	modeReadOnly     = 1
	identifierQuote  = 29
	searchEscape     = 14
	maxResultBytes   = 1 << 20
)

func success(rc int16) bool { return rc == sqlSuccess || rc == sqlInfo }

// Never return driver-specific messages. They can contain credentials, data,
// complete statements or connection strings.
func (m *manager) diagnostic(kind int16, h uintptr) error {
	var state [6]uint16
	var native int32
	var message [2]uint16
	var length int16
	if success(m.SQLGetDiagRecW(kind, h, 1, &state[0], &native, &message[0], int16(len(message)), &length)) {
		for _, ch := range state[:5] {
			if !(ch >= '0' && ch <= '9' || ch >= 'A' && ch <= 'Z') {
				return errors.New("ODBC operation failed")
			}
		}
		return errors.New("ODBC SQLSTATE " + string(utf16.Decode(state[:5])))
	}
	return errors.New("ODBC operation failed")
}

type Conn struct {
	*manager
	env, dbc  uintptr
	timeout   uintptr
	readOnly  bool
	connected bool
}

func wide(s string) []uint16 {
	return append(utf16.Encode([]rune(s)), 0)
}

func validText(s string, size int) bool {
	return len(s) <= size && utf8.ValidString(s) && !strings.ContainsRune(s, 0)
}

func Open(dsn, user, password string, readOnly bool, timeoutSeconds int) (*Conn, error) {
	if dsn == "" || !validText(dsn, 128) || len(wide(dsn)) > 33 ||
		strings.ContainsAny(dsn, ";=[]/\\") || strings.IndexFunc(dsn, unicode.IsControl) >= 0 ||
		!validText(user, 4096) || !validText(password, 16384) || timeoutSeconds < 1 || timeoutSeconds > 300 {
		return nil, ErrInvalid
	}
	m, err := getManager()
	if err != nil {
		return nil, err
	}
	c := &Conn{manager: m, timeout: uintptr(timeoutSeconds), readOnly: readOnly}
	if err := c.connect(dsn, user, password); err != nil {
		c.Close()
		return nil, err
	}
	return c, nil
}

func (c *Conn) connect(dsn, user, password string) error {
	if !success(c.SQLAllocHandle(handleEnv, 0, &c.env)) {
		return ErrUnavailable
	}
	if !success(c.SQLSetEnvAttr(c.env, attrODBCVersion, odbcVersion3, 0)) || !success(c.SQLAllocHandle(handleDBC, c.env, &c.dbc)) {
		return c.diagnostic(handleEnv, c.env)
	}
	if !success(c.SQLSetConnectAttrW(c.dbc, attrLoginTimeout, c.timeout, 0)) {
		return c.diagnostic(handleDBC, c.dbc)
	}
	if c.readOnly && !success(c.SQLSetConnectAttrW(c.dbc, attrAccessMode, modeReadOnly, 0)) {
		return c.diagnostic(handleDBC, c.dbc)
	}
	d, u, p := wide(dsn), wide(user), wide(password)
	defer clear(p)
	if !success(c.SQLConnectW(c.dbc, &d[0], int16(len(d)-1), &u[0], int16(len(u)-1), &p[0], int16(len(p)-1))) {
		return c.diagnostic(handleDBC, c.dbc)
	}
	c.connected = true
	// Require a transaction even for queries. Some drivers treat read-only
	// mode as a hint, so the DSN's database role must enforce read access.
	if c.SQLSetConnectAttrW(c.dbc, attrAutocommit, 0, 0) != sqlSuccess {
		return c.diagnostic(handleDBC, c.dbc)
	}
	return nil
}

func (c *Conn) Close() {
	if c.connected {
		c.SQLEndTran(handleDBC, c.dbc, sqlRollback)
		c.SQLDisconnect(c.dbc)
		c.connected = false
	}
	if c.dbc != 0 {
		c.SQLFreeHandle(handleDBC, c.dbc)
		c.dbc = 0
	}
	if c.env != 0 {
		c.SQLFreeHandle(handleEnv, c.env)
		c.env = 0
	}
}

func (c *Conn) infoChar(id uint16) string {
	var value [8]uint16
	var n int16
	if c.connected && c.SQLGetInfoW(c.dbc, id, &value[0], int16(2*len(value)), &n) == sqlSuccess && n == 2 && value[0] > 32 {
		return string(rune(value[0]))
	}
	return ""
}

func (c *Conn) Quote() string { return c.infoChar(identifierQuote) }

func (c *Conn) statement() (uintptr, error) {
	var stmt uintptr
	if !c.connected {
		return 0, ErrUnavailable
	}
	if !success(c.SQLAllocHandle(handleStmt, c.dbc, &stmt)) {
		return 0, c.diagnostic(handleDBC, c.dbc)
	}
	if !success(c.SQLSetStmtAttrW(stmt, attrQueryTimeout, c.timeout, 0)) {
		err := c.diagnostic(handleStmt, stmt)
		c.SQLFreeHandle(handleStmt, stmt)
		return 0, err
	}
	return stmt, nil
}
