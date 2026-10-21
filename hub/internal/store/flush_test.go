package store

import (
	"context"
	"io"
	"log/slog"
	"os"
	"strings"
	"testing"
	"time"

	"github.com/mike-at-base/equipment_monitor/hub/internal/model"
)

// A batch is one implicit transaction: one bad statement rolls back every good
// row beside it. flush must retry them one by one so only the bad one is lost.
// Needs a real database: EMHUB_TEST_DSN=postgres://... (skipped otherwise).
func TestFlushIsolatesABadRow(t *testing.T) {
	dsn := os.Getenv("EMHUB_TEST_DSN")
	if dsn == "" {
		t.Skip("EMHUB_TEST_DSN not set")
	}
	ctx := context.Background()
	p, err := Open(ctx, dsn, slog.New(slog.NewTextHandler(io.Discard, nil)))
	if err != nil {
		t.Fatal(err)
	}
	defer p.Close()
	if err := p.InitSchema(ctx); err != nil {
		t.Fatal(err)
	}
	const emID = -424242 // no real EM has a negative id
	defer p.pool.Exec(ctx, `DELETE FROM state_interval WHERE em_id=$1`, emID)
	now := time.Now().UTC()

	good := row{kind: 's', si: model.StateInterval{EMID: emID, StartTs: now.Add(-time.Minute),
		EndTs: now, State: "productive"}}
	bad := row{kind: 'q', q: func() (string, []any) {
		return `INSERT INTO no_such_table (x) VALUES ($1)`, []any{1}
	}}
	err = p.flush([]row{good, bad})
	if err == nil || !strings.Contains(err.Error(), "1 of 2 rows failed") {
		t.Fatalf("flush error = %v, want one failed row reported", err)
	}
	var n int
	if err := p.pool.QueryRow(ctx, `SELECT count(*) FROM state_interval WHERE em_id=$1`, emID).
		Scan(&n); err != nil {
		t.Fatal(err)
	}
	if n != 1 {
		t.Fatalf("good row stored %d times, want 1 (not lost, not doubled)", n)
	}
}
