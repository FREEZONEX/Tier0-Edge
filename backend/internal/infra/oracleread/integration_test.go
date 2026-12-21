package oracleread

import (
	"context"
	"net/url"
	"os"
	"testing"
	"time"
)

func TestOracleRealReadOnlyTransaction(t *testing.T) {
	address := os.Getenv("TIER0_ORACLE_FIXTURE")
	if address == "" {
		t.Skip("set TIER0_ORACLE_FIXTURE to a disposable Oracle service URL")
	}
	u, e := url.Parse(address)
	if e != nil {
		t.Fatal(e)
	}
	db, e := Open(u, os.Getenv("TIER0_ORACLE_USER"), os.Getenv("TIER0_ORACLE_PASSWORD"), "disable", nil, nil)
	if e != nil {
		t.Fatal(e)
	}
	defer db.Close()
	ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
	defer cancel()
	start := time.Now()
	tx, e := db.BeginTx(ctx, nil)
	if e != nil {
		t.Fatal(e)
	}
	defer tx.Rollback()
	q, e := Select(ctx, tx, "SELECT '0007' AS CODE FROM DUAL CONNECT BY LEVEL <= 4", 1)
	if e != nil {
		t.Fatal(e)
	}
	rows, e := tx.QueryContext(ctx, q)
	if e != nil {
		t.Fatal(e)
	}
	count := 0
	for rows.Next() {
		var code string
		if e = rows.Scan(&code); e != nil || code != "0007" {
			t.Fatal(code, e)
		}
		count++
	}
	if e = rows.Err(); e != nil {
		t.Fatal(e)
	}
	rows.Close()
	if count != 2 {
		t.Fatalf("expected at most limit plus one, got %d", count)
	}
	t.Logf("Oracle transaction and %d rows: %s", count, time.Since(start))
	if _, e = tx.ExecContext(ctx, "DELETE FROM TIER0_SOURCE_FIXTURE WHERE 1=0"); e == nil {
		t.Fatal("read-only transaction accepted DML")
	}
}
