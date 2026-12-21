// Package oracleread adapts the database/sql connector for service-name based Oracle reads.
package oracleread

import (
	"context"
	"crypto/tls"
	"database/sql"
	"errors"
	"net"
	"net/url"
	"strconv"
	"strings"

	goora "github.com/sijms/go-ora/v2"
)

type Dialer interface {
	DialContext(context.Context, string, string) (net.Conn, error)
}

func Open(endpoint *url.URL, username, password, mode string, trust *tls.Config, dialer Dialer) (*sql.DB, error) {
	if endpoint == nil || endpoint.Scheme != "oracle" || endpoint.Port() == "" || strings.Trim(endpoint.Path, "/") == "" || username == "" {
		return nil, errors.New("invalid Oracle service definition")
	}
	private := *endpoint
	private.User = url.UserPassword(username, password)
	q := url.Values{"CONNECTION TIMEOUT": {"5"}, "TIMEOUT": {"30"}}
	if mode != "disable" {
		if mode != "" && mode != "verify-full" || trust == nil || trust.InsecureSkipVerify || trust.ServerName != endpoint.Hostname() {
			return nil, errors.New("invalid Oracle TLS trust")
		}
		q.Set("SSL", "enable")
		q.Set("SSL VERIFY", "enable")
	}
	private.RawQuery = q.Encode()
	connector := goora.NewConnector(private.String()).(*goora.OracleConnector)
	if mode != "disable" {
		connector.WithTLSConfig(trust.Clone())
	}
	if dialer != nil {
		connector.Dialer(dialer)
	}
	return sql.OpenDB(connector), nil
}

// SET TRANSACTION must be the first statement. Wrapping the named query also
// confines it to an Oracle relational expression and bounds rows at the server.
func Select(ctx context.Context, tx *sql.Tx, statement string, limit int) (string, error) {
	if limit < 1 || limit > 1000 {
		return "", errors.New("invalid Oracle row limit")
	}
	s := strings.TrimSpace(statement)
	if s == "" || strings.ContainsAny(s, ";\x00") {
		return "", errors.New("expected one Oracle SELECT expression")
	}
	if _, err := tx.ExecContext(ctx, "SET TRANSACTION READ ONLY"); err != nil {
		return "", err
	}
	return "SELECT * FROM (\n" + s + "\n) WHERE ROWNUM <= " + strconv.Itoa(limit+1), nil
}
