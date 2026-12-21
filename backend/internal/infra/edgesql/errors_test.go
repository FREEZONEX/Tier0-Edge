package edgesql

// 覆盖真实驱动类型、未知编号、原消息、超时与取消，执行分类保持兼容。
import (
	"context"
	"crypto/tls"
	"crypto/x509"
	"errors"
	"fmt"
	"net"
	"syscall"
	"testing"
	"time"

	"github.com/go-sql-driver/mysql"
	"github.com/jackc/pgx/v5/pgconn"
	"github.com/microsoft/go-mssqldb"
	"github.com/stretchr/testify/require"
)

func TestSQLSafeErrors(t *testing.T) {
	const secret = "private SQL password and vendor body"
	for _, tc := range []struct {
		err  error
		code string
	}{
		{&pgconn.PgError{Code: "42601", Message: secret}, SQLInvalidCode},
		{&pgconn.PgError{Code: "42703", Message: secret}, SQLObjectNotFoundCode},
		{&pgconn.PgError{Code: "42501", Message: secret}, SQLPermissionDeniedCode},
		{&pgconn.PgError{Code: "28P01", Message: secret}, SQLAuthFailedCode},
		{&mysql.MySQLError{Number: 1064, Message: secret}, SQLInvalidCode},
		{&mysql.MySQLError{Number: 1146, Message: secret}, SQLObjectNotFoundCode},
		{&mysql.MySQLError{Number: 1142, Message: secret}, SQLPermissionDeniedCode},
		{&mysql.MySQLError{Number: 1045, Message: secret}, SQLAuthFailedCode},
		{mssql.Error{Number: 102, Message: secret}, SQLInvalidCode},
		{mssql.Error{Number: 208, Message: secret}, SQLObjectNotFoundCode},
		{mssql.Error{Number: 229, Message: secret}, SQLPermissionDeniedCode},
		{mssql.Error{Number: 18456, Message: secret}, SQLAuthFailedCode},
		{&pgconn.PgError{Code: "57014", Message: secret}, SQLFailedCode},
		{errors.New("SOURCE_SQL_INVALID " + secret), SQLFailedCode},
		{context.DeadlineExceeded, "SOURCE_READ_TIMEOUT"},
		{syscall.ECONNREFUSED, "SOURCE_CONNECTION_REFUSED"},
		{ErrResultLimit, "SOURCE_RESOURCE_LIMIT"},
		{&net.DNSError{Name: secret, Server: secret, Err: secret}, "SOURCE_DNS_FAILED"},
		{&net.DNSError{Name: secret, Server: secret, Err: secret, IsTimeout: true}, "SOURCE_DNS_FAILED"},
		{&tls.CertificateVerificationError{Err: errors.New(secret)}, "SOURCE_TLS_FAILED"},
		{x509.UnknownAuthorityError{Cert: &x509.Certificate{}}, "SOURCE_TLS_FAILED"},
		{x509.HostnameError{Certificate: &x509.Certificate{}, Host: secret}, "SOURCE_TLS_FAILED"},
		{x509.CertificateInvalidError{Cert: &x509.Certificate{}, Detail: secret}, "SOURCE_TLS_FAILED"},
		{errors.New("SOURCE_DNS_FAILED SOURCE_TLS_FAILED " + secret), SQLFailedCode},
	} {
		original := fmt.Errorf("%s: %w", secret, tc.err)
		got := SafeError(context.Background(), original)
		require.Equal(t, tc.code, DiagnosticCode(got))
		require.Equal(t, original.Error(), got.Error())
		require.ErrorIs(t, got, original)
		var native interface{ SourceError() (string, string) }
		require.ErrorAs(t, got, &native)
		_, message := native.SourceError()
		require.Contains(t, message, original.Error())
	}
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	dnsTimeout := SafeError(context.Background(), &net.DNSError{Name: secret, IsTimeout: true})
	require.Equal(t, "SOURCE_DNS_FAILED", DiagnosticCode(dnsTimeout))
	require.ErrorIs(t, dnsTimeout, context.DeadlineExceeded)
	for _, original := range []error{errors.New(secret), &net.DNSError{Name: secret}, &tls.CertificateVerificationError{Err: context.DeadlineExceeded}, &pgconn.PgError{Code: "57014", Message: "query canceled by caller"}} {
		got := SafeError(ctx, original)
		require.ErrorIs(t, got, context.Canceled)
		require.ErrorIs(t, got, original)
		require.Empty(t, DiagnosticCode(got))
		require.Equal(t, original.Error(), got.Error())
		var native interface{ SourceError() (string, string) }
		require.ErrorAs(t, got, &native)
		_, message := native.SourceError()
		require.Equal(t, original.Error(), message)
	}
	originalCanceled := fmt.Errorf("driver canceled active query: %w", context.Canceled)
	gotCanceled := SafeError(context.Background(), originalCanceled)
	require.ErrorIs(t, gotCanceled, context.Canceled)
	require.ErrorIs(t, gotCanceled, originalCanceled)
	require.Equal(t, originalCanceled.Error(), gotCanceled.Error())
	deadline, stop := context.WithDeadline(context.Background(), time.Now().Add(-time.Second))
	defer stop()
	require.Equal(t, "SOURCE_READ_TIMEOUT", DiagnosticCode(SafeError(deadline, &net.DNSError{Name: secret})))
	require.Equal(t, "SOURCE_READ_TIMEOUT", DiagnosticCode(SafeError(context.Background(), errors.Join(context.DeadlineExceeded, &net.DNSError{Name: secret}))))
	require.Empty(t, DiagnosticCode(errors.New(SQLInvalidCode)))
}

func TestSQLNativeErrors(t *testing.T) {
	for _, tc := range []struct {
		err  error
		code string
	}{
		{&pgconn.PgError{Code: "P9001", Message: "custom database diagnostic", Detail: "row 42", Hint: "use orders", Position: 17}, "P9001"},
		{&mysql.MySQLError{Number: 4999, Message: "driver-specific failure"}, "4999"},
		{mssql.Error{Number: 59999, Message: "procedure failed", ProcName: "sync_orders", LineNo: 31}, "59999"},
	} {
		got := SafeError(context.Background(), tc.err)
		var native interface{ SourceError() (string, string) }
		require.ErrorAs(t, got, &native)
		code, message := native.SourceError()
		require.Equal(t, tc.code, code)
		require.Contains(t, message, tc.err.Error())
		require.Equal(t, tc.err, errors.Unwrap(got))
		if tc.code == "P9001" {
			require.Contains(t, message, "DETAIL: row 42")
			require.Contains(t, message, "HINT: use orders")
			require.Contains(t, message, "POSITION: 17")
		}
		if tc.code == "59999" {
			require.Contains(t, message, "PROCEDURE: sync_orders")
			require.Contains(t, message, "LINE: 31")
		}
	}
}
