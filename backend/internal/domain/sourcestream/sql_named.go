package sourcestream

import (
	"backend/internal/contextx"
	"backend/internal/infra/edgesql"
	"backend/internal/infra/odbc"
	"backend/internal/infra/oracleread"
	"backend/internal/repo"
	"context"
	"crypto/tls"
	"crypto/x509"
	"database/sql"
	"net/url"
	"reflect"
	"sort"
	"strings"
	"time"
)

type sqlProgramExecutionKey struct{}

func potentiallyWritingSQL(def SourceDefinition) bool {
	u, err := url.Parse(def.Endpoint)
	return err == nil && def.Protocol == EdgeSQL && def.SQL != nil && def.SQL.Query == "" && u.Scheme == "sqlserver"
}

func openNamedSQL(def SourceDefinition, credential Credential) (*sql.DB, string, error) {
	endpoint, err := url.Parse(def.Endpoint)
	if err != nil || def.SQL == nil || credential.Kind != "basic" {
		return nil, "", ErrCredential
	}
	if !sqlEndpointTargetAllowed(context.Background(), endpoint.Hostname(), nil) {
		return nil, "", ErrForbidden
	}
	trust := &tls.Config{MinVersion: tls.VersionTLS12, ServerName: endpoint.Hostname()}
	if def.tlsConfig != nil {
		trust = def.tlsConfig.Clone()
	}
	if def.SQL.CACertificate != "" {
		if trust.RootCAs == nil {
			trust.RootCAs = x509.NewCertPool()
		} else {
			trust.RootCAs = trust.RootCAs.Clone()
		}
		if !trust.RootCAs.AppendCertsFromPEM([]byte(def.SQL.CACertificate)) {
			return nil, "", ErrCredential
		}
	}
	db, err := edgesql.OpenNamed(endpoint, credential.Username, credential.Secret, def.SQL.TLSMode, trust)
	if err != nil {
		return nil, "", safeSQLReadError(context.Background(), err)
	}
	db.SetMaxOpenConns(1)
	db.SetMaxIdleConns(0)
	return db, endpoint.Scheme, nil
}

func probeNamedSQL(ctx context.Context, def SourceDefinition, credential Credential) error {
	endpoint, err := url.Parse(def.Endpoint)
	if err != nil || def.SQL == nil || credential.Kind != "basic" {
		return ErrCredential
	}
	if !sqlEndpointTargetAllowed(ctx, endpoint.Hostname(), nil) {
		return ErrForbidden
	}
	db, _, err := openNamedSQL(def, credential)
	if err != nil {
		return err
	}
	defer db.Close()
	return safeSQLReadError(ctx, db.PingContext(ctx))
}

func (s *Service) namedSQLRead(ctx context.Context, row repo.Source, def SourceDefinition, ref string, limit int) (any, error) {
	name, ok := strings.CutPrefix(ref, "sql:")
	if !ok || def.SQL == nil {
		return nil, invalid("resourceRef", "undeclared")
	}
	statement := def.SQL.Queries[name]
	if def.streamQueries != nil {
		statement = def.streamQueries[name]
	}
	if statement == "" {
		return nil, invalid("resourceRef", "undeclared")
	}
	current, credential, _, err := s.connection(ctx, row.ID, nil)
	if err != nil {
		return nil, err
	}
	if current.Endpoint != def.Endpoint || current.CredentialRef != def.CredentialRef || !reflect.DeepEqual(current.SQL, def.SQL) {
		return nil, repo.ErrConflict
	}
	if credential.Kind != "basic" {
		return nil, ErrCredential
	}
	if def.IsODBC() {
		if s.runtime == nil {
			return nil, ErrUnavailable
		}
		if def.ODBCWritable() {
			return nil, ErrForbidden
		}
		op := odbc.Operation{Kind: "select", Statement: statement, Limit: limit, Input: def.odbcArguments}
		if _, err := op.Arguments(); err != nil {
			return nil, invalid("args", "invalid")
		}
		data, err := s.runtime.Invoke(ctx, row.ID, current, credential, ref, op)
		if err != nil {
			return nil, err
		}
		page, ok := data.(map[string]any)
		if !ok || page == nil {
			return nil, ErrUnavailable
		}
		page["resourceRef"], page["configRevision"], page["collectedAt"] = ref, row.ConfigRevision, time.Now().UnixMilli()
		return page, nil
	}
	if potentiallyWritingSQL(def) {
		subject, ok := contextx.SubjectFrom(ctx)
		if ctx.Value(sqlProgramExecutionKey{}) != true {
			return nil, invalid("resourceRef", "unsupportedCapability")
		}
		if !ok || !contextx.HasResource(subject, "uns.source.manage") || subject.AuthType == "apiKey" && subject.APIKeyPermission == "read_only" {
			return nil, ErrForbidden
		}
	}
	db, dialect, err := openNamedSQL(current, credential)
	if err != nil {
		return nil, safeSQLReadError(ctx, err)
	}
	defer db.Close()
	items, columns, truncated, err := edgesql.ReadNamed(ctx, db, statement, limit, dialect)
	if err != nil {
		return nil, safeSQLReadError(ctx, err)
	}
	return map[string]any{"resourceRef": ref, "configRevision": row.ConfigRevision, "items": items, "columns": columns, "returned": len(items), "truncated": truncated, "collectedAt": time.Now().UnixMilli()}, nil
}

func insertSQLRow(ctx context.Context, def SourceDefinition, cred Credential, target oracleread.InsertTarget, input []byte) (any, error) {
	db, dialect, err := openNamedSQL(def, cred)
	if err != nil {
		return nil, err
	}
	defer db.Close()
	query, args, err := target.Query(dialect, input)
	if err != nil {
		return nil, err
	}
	conn, err := db.Conn(ctx)
	if err != nil {
		return nil, safeSQLReadError(ctx, err)
	}
	defer conn.Close()
	result, err := oracleread.Insert(ctx, conn, dialect, query, args)
	if err != nil {
		return nil, safeSQLReadError(ctx, err)
	}
	return result, nil
}

// sqlConfiguredResource resolves Source-owned operations from the frozen document.
func sqlConfiguredResource(d SourceDefinition, ref string) *NativeResource {
	if d.Protocol != EdgeSQL || d.SQL == nil {
		return nil
	}
	if op, ok := d.odbcTarget(ref); ok {
		_, name, _ := strings.Cut(ref, ":")
		return &NativeResource{ID: ref, Name: name, Models: []AccessModel{Subscribe}, Metadata: map[string]any{"operation": op.Kind, "target": op.Name, "columns": op.Columns, "keys": op.Keys, "writable": true, "effect": "write"}}
	}
	if name, ok := strings.CutPrefix(ref, oracleread.InsertPrefix); ok {
		if t, declared := d.SQL.InsertTargets[name]; declared {
			return &NativeResource{ID: ref, Name: name, Models: []AccessModel{Subscribe}, Metadata: map[string]any{"table": t.Table, "columns": t.Columns, "writable": true, "effect": "write"}}
		}
	}
	if name, ok := strings.CutPrefix(ref, "sql:"); ok && d.SQL.Queries[name] != "" {
		metadata := map[string]any{"queryKind": "named", "effect": "readOnly"}
		if potentiallyWritingSQL(d) {
			metadata["transactionReadOnly"] = false
			metadata["effect"] = "potentialWrite"
			metadata["previewSupported"] = false
			metadata["streamReadSupported"] = true
		}
		return &NativeResource{ID: ref, Name: name, Models: []AccessModel{Subscribe}, Metadata: metadata}
	}
	return nil
}

func sqlInsertResources(d SourceDefinition) []NativeResource {
	if d.SQL == nil {
		return nil
	}
	var out []NativeResource
	for name := range d.SQL.InsertTargets {
		out = append(out, *sqlConfiguredResource(d, oracleread.InsertPrefix+name))
	}
	if d.IsODBC() {
		for name := range d.SQL.UpdateTargets {
			out = append(out, *sqlConfiguredResource(d, odbc.UpdatePrefix+name))
		}
		for name := range d.SQL.Procedures {
			out = append(out, *sqlConfiguredResource(d, odbc.CallPrefix+name))
		}
	}
	sort.Slice(out, func(i, j int) bool { return out[i].ID < out[j].ID })
	return out
}
