//go:build integration

package check

import (
	"context"
	"io"
	"os"
	"slices"
	"testing"
	"time"

	"github.com/LucaFlorinMihai/migcheck/internal/estimate"
	"github.com/LucaFlorinMihai/migcheck/internal/migration"
	"github.com/LucaFlorinMihai/migcheck/internal/observe"
)

// growth says what a corpus test expects of how the duration of a statement
// depends on the rows.
type growth int

const (
	unchecked growth = iota // not part of what the file shows
	constant
	grows
)

// TestCorpus pins the results for migrations whose behaviour on Postgres is
// known. It runs them at the real volumes, without a seed, on the shop schema
// with 50 million orders in production.
func TestCorpus(t *testing.T) {
	const orders = "public.orders"
	tests := []struct {
		file     string
		tx       migration.TxMode
		locks    []string // on orders, one for each statement
		rewrites bool
		growth   growth
		status   estimate.Status
	}{
		{"add_column.sql", migration.TxSingle, []string{"AccessExclusiveLock"}, false, constant, estimate.StatusOK},
		{"alter_type.sql", migration.TxSingle, []string{"AccessExclusiveLock"}, true, grows, estimate.StatusBlocks},
		{"set_not_null.sql", migration.TxSingle, []string{"AccessExclusiveLock"}, false, grows, estimate.StatusBlocks},
		{"create_index.sql", migration.TxSingle, []string{"ShareLock"}, false, grows, estimate.StatusBlocks},
		{"create_index_concurrently.sql", migration.TxNone, []string{"ShareUpdateExclusiveLock"}, false, unchecked, estimate.StatusOK},
		{"check_not_valid.sql", migration.TxNone, []string{"AccessExclusiveLock", "ShareUpdateExclusiveLock"}, false, unchecked, estimate.StatusOK},
		{"update_all.sql", migration.TxSingle, []string{observe.RowLocks}, false, grows, estimate.StatusBlocks},
	}
	read := func(t *testing.T, name string) string {
		t.Helper()
		text, err := os.ReadFile("../../testdata/" + name)
		if err != nil {
			t.Fatal(err)
		}
		return string(text)
	}
	for _, tt := range tests {
		t.Run(tt.file, func(t *testing.T) {
			result, err := Run(context.Background(), Config{
				Name: tt.file, Migration: read(t, "corpus/"+tt.file), Schema: read(t, "shop/schema.sql"),
				Rows: map[string]int64{orders: 50_000_000}, Tx: tt.tx, MaxBlock: time.Second, PGVersion: "17",
			}, io.Discard)
			if err != nil {
				t.Fatalf("Run: %v", err)
			}
			logResult(t, result)

			if result.Status != tt.status {
				t.Errorf("status = %s %s, want %s", result.Status, result.Error, tt.status)
			}
			if len(result.Statements) != len(tt.locks) {
				t.Fatalf("%d statements, want %d", len(result.Statements), len(tt.locks))
			}
			var rewritten []string
			for i, s := range result.Statements {
				if !slices.ContainsFunc(s.Locks, func(l estimate.LockReport) bool {
					return l.Table == orders && l.Mode == tt.locks[i]
				}) {
					t.Errorf("statement %d: locks = %+v, want %s on %s", i+1, s.Locks, tt.locks[i], orders)
				}
				if tt.growth != unchecked && s.Grows != (tt.growth == grows) {
					t.Errorf("statement %d: Grows = %t, want %t", i+1, s.Grows, tt.growth == grows)
				}
				rewritten = append(rewritten, s.Rewritten...)
			}
			if tt.rewrites && !slices.Contains(rewritten, orders) {
				t.Errorf("rewritten = %q, want %s", rewritten, orders)
			}
			if !tt.rewrites && len(rewritten) != 0 {
				t.Errorf("rewritten = %q, want nothing", rewritten)
			}
		})
	}
}

// logResult logs what was measured, so that a failure can be understood.
func logResult(t *testing.T, result estimate.Result) {
	t.Helper()
	t.Logf("status = %s %s", result.Status, result.Error)
	for _, s := range result.Statements {
		t.Logf("%s: small = %v, large = %v, estimate = %v, grows = %t, rows = %+v, locks = %+v",
			s.SQL, s.Small, s.Large, s.Estimate, s.Grows, s.Sizes, s.Locks)
	}
	if result.Load != nil {
		t.Logf("load = %+v", *result.Load)
	}
	t.Logf("warnings = %q", result.Warnings)
}
