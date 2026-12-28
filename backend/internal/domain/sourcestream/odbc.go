package sourcestream

import (
	"context"
	"strings"

	"backend/internal/infra/odbc"
	"backend/internal/infra/oracleread"
)

func (d SourceDefinition) IsODBC() bool {
	return d.Protocol == EdgeSQL && d.SQL != nil && strings.HasPrefix(d.Endpoint, "odbc://")
}
func (d SourceDefinition) ODBCWritable() bool {
	return d.IsODBC() && len(d.SQL.InsertTargets)+len(d.SQL.UpdateTargets)+len(d.SQL.Procedures) > 0
}

func validODBCQueries(queries map[string]string) bool {
	for _, q := range queries {
		if _, ok := odbc.Select(q); !ok {
			return false
		}
	}
	return true
}

func validateODBC(d SourceDefinition) error {
	cfg := d.SQL
	if !d.IsODBC() || !odbc.DSN.MatchString(strings.TrimPrefix(d.Endpoint, "odbc://")) {
		return invalid("endpoint", "invalid")
	}
	if cfg.Query != "" || cfg.WMS != nil || cfg.TLSMode != "" || cfg.CACertificate != "" || d.ODBCWritable() && len(cfg.Queries) != 0 {
		return invalid("sql", "invalidOrConflicting")
	}
	if !validSQLQueries(cfg.Queries) || !validODBCQueries(cfg.Queries) {
		return invalid("sql.queries", "invalid")
	}
	if len(cfg.InsertTargets)+len(cfg.UpdateTargets)+len(cfg.Procedures) > 64 || oracleread.ValidateTargets(cfg.InsertTargets) != nil {
		return invalid("sql.insertTargets", "invalid")
	}
	for name := range cfg.UpdateTargets {
		op, _ := d.odbcTarget(odbc.UpdatePrefix + name)
		if !odbc.Identifier.MatchString(name) || !op.ValidTarget() {
			return invalid("sql.updateTargets", "invalid")
		}
	}
	for name := range cfg.Procedures {
		op, _ := d.odbcTarget(odbc.CallPrefix + name)
		if !odbc.Identifier.MatchString(name) || !op.ValidTarget() {
			return invalid("sql.procedures", "invalid")
		}
	}
	return nil
}

// Resolve only published, Source-owned mutation targets. Stream acquisition
// SQL is never used for a write, including on replay.
func (d SourceDefinition) odbcTarget(ref string) (odbc.Operation, bool) {
	if d.IsODBC() {
		prefix, name, _ := strings.Cut(ref, ":")
		switch prefix + ":" {
		case oracleread.InsertPrefix:
			t, ok := d.SQL.InsertTargets[name]
			return odbc.Operation{Kind: "insert", Name: t.Table, Columns: t.Columns}, ok
		case odbc.UpdatePrefix:
			t, ok := d.SQL.UpdateTargets[name]
			return odbc.Operation{Kind: "update", Name: t.Table, Columns: t.Columns, Keys: t.Keys}, ok
		case odbc.CallPrefix:
			t, ok := d.SQL.Procedures[name]
			return odbc.Operation{Kind: "call", Name: t.Procedure, Columns: t.Parameters}, ok
		}
	}
	return odbc.Operation{}, false
}

func (s *Service) testSQLConnection(ctx context.Context, id int64, d SourceDefinition, c Credential) error {
	if d.IsODBC() {
		if s.runtime == nil {
			return ErrUnavailable
		}
		if c.Kind != "basic" {
			return ErrCredential
		}
		return s.runtime.Probe(ctx, id, d, c)
	}
	return probeNamedSQL(ctx, d, c)
}
