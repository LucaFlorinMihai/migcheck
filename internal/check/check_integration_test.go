//go:build integration

package check

import (
	"context"
	"io"
	"maps"
	"os"
	"slices"
	"strings"
	"testing"
	"time"

	"migcheck/internal/estimate"
	"migcheck/internal/migration"
	"migcheck/internal/pg"
)

// runShop checks sql against the shop fixture with volumes of at most
// sampleLarge rows.
func runShop(t *testing.T, sql string, tx migration.TxMode, sampleLarge int64, rows map[string]int64) (estimate.Result, error) {
	t.Helper()
	read := func(name string) string {
		text, err := os.ReadFile("../../testdata/shop/" + name)
		if err != nil {
			t.Fatal(err)
		}
		return string(text)
	}
	return Run(context.Background(), Config{
		Name: "migration.sql", Migration: sql, Schema: read("schema.sql"), Seed: read("seed.sql"),
		Rows: rows, Tx: tx, MaxBlock: time.Second, PGVersion: "17", SampleLarge: sampleLarge,
	}, io.Discard)
}

// The sampler sees the locks of VACUUM FULL in the trial run only by chance, and
// the statement names no table.
func TestVacuumFullTouchesEveryTable(t *testing.T) {
	// Several times, because a miss is random.
	for range 3 {
		result, err := runShop(t, "VACUUM FULL;", migration.TxNone, 100_000,
			map[string]int64{"public.orders": 500_000_000, "public.customers": 1000})
		if err != nil {
			t.Fatalf("Run: %v", err)
		}
		if result.Status != estimate.StatusBlocks {
			t.Errorf("status = %s, want BLOCKS; statements: %+v", result.Status, result.Statements)
		}
	}
}

// Roles belong to the server, so they survive the database of a run.
func TestNewRoleIsDroppedBetweenRuns(t *testing.T) {
	result, err := runShop(t, `CREATE ROLE reporting; CREATE ROLE auditor;
		GRANT reporting TO auditor; ALTER ROLE auditor SET work_mem = '8MB';
		GRANT SELECT ON orders TO reporting;`, migration.TxSingle, 1000, nil)
	if err != nil {
		t.Fatalf("Run: %v", err)
	}
	if result.Status != estimate.StatusOK {
		t.Errorf("result = %s %s, want OK", result.Status, result.Error)
	}
}

func TestServerWideChange(t *testing.T) {
	for _, sql := range []string{
		"ALTER ROLE postgres SET work_mem = '8MB'",
		"ALTER ROLE ALL SET work_mem = '8MB'",
		"GRANT pg_read_all_data TO pg_monitor",
	} {
		t.Run(sql, func(t *testing.T) {
			result, err := runShop(t, sql, migration.TxSingle, 1000, nil)
			if err == nil || !strings.Contains(err.Error(), "server-wide objects (roles, tablespaces)") {
				t.Errorf("result = %s %s, error = %v; want an error about server-wide objects", result.Status, result.Error, err)
			}
		})
	}
}

// The sampler of package observe usually sees these tables too, so only a direct
// test shows that names lead to them.
func TestInspectResolvesNames(t *testing.T) {
	ctx := context.Background()
	server, err := pg.Start(ctx, "17")
	if err != nil {
		t.Fatalf("Start: %v", err)
	}
	t.Cleanup(func() {
		if err := server.Stop(); err != nil {
			t.Errorf("Stop: %v", err)
		}
	})
	err = server.Psql(ctx, "postgres", `
		CREATE TABLE orders (id int PRIMARY KEY);
		CREATE SCHEMA audit;
		CREATE TABLE audit."Events" (at int);
		CREATE INDEX "Events_at" ON audit."Events" (at);
		CREATE VIEW recent AS SELECT * FROM orders;`, nil)
	if err != nil {
		t.Fatalf("Psql: %v", err)
	}

	tables, named, err := inspect(ctx, server.DSN("postgres"),
		[]string{"orders_pkey", `audit."Events_at"`, "orders", "recent", "missing", "nowhere.missing", "pg_class"})
	if err != nil {
		t.Fatalf("inspect: %v", err)
	}

	want := map[string]string{"public.orders": "public.orders", "audit.Events": `audit."Events"`}
	if !maps.Equal(tables, want) {
		t.Errorf("tables = %v, want %v", tables, want)
	}
	if want := []string{"public.orders", "audit.Events", "public.orders"}; !slices.Equal(named, want) {
		t.Errorf("named = %q, want %q", named, want)
	}
}

// customers is only locked when orders has rows, so the trial run on empty
// tables cannot see it.
func TestTableLockedOnlyWithData(t *testing.T) {
	result, err := runShop(t, `DO $$ BEGIN
		IF EXISTS (SELECT 1 FROM orders) THEN LOCK TABLE customers; END IF;
	END $$;`, migration.TxSingle, 1000, map[string]int64{"public.customers": 20_000_000})
	if err != nil {
		t.Fatalf("Run: %v", err)
	}
	if len(result.Warnings) != 0 {
		t.Errorf("warnings = %q, want none", result.Warnings)
	}
	if len(result.Statements) != 1 || result.Statements[0].SizeTable != "public.customers" ||
		result.Statements[0].Sizes.Prod != 20_000_000 {
		t.Errorf("statements = %+v, want one sized by public.customers", result.Statements)
	}
}

// runGeneratedShop is runShop without the seed, with volumes of at most 1000 rows.
func runGeneratedShop(t *testing.T, sql string, tx migration.TxMode, rows map[string]int64) (estimate.Result, error) {
	t.Helper()
	schema, err := os.ReadFile("../../testdata/shop/schema.sql")
	if err != nil {
		t.Fatal(err)
	}
	return Run(context.Background(), Config{
		Name: "migration.sql", Migration: sql, Schema: string(schema),
		Rows: rows, Tx: tx, MaxBlock: time.Second, PGVersion: "17", SampleLarge: 1000,
	}, io.Discard)
}

const deleteCancelled = "DELETE FROM orders WHERE note = 'cancelled'"

// No generated row matches, so nothing was measured and the tool must not say OK.
func TestUnmatchedStatement(t *testing.T) {
	tests := []struct {
		name, sql string
		tx        migration.TxMode
	}{
		{"delete", deleteCancelled, migration.TxSingle},
		{"update outside a transaction", "UPDATE orders SET note = 'x' WHERE note = 'cancelled'", migration.TxNone},
		{"merge", "MERGE INTO orders o USING customers c ON o.id = c.id AND o.note = 'cancelled' WHEN MATCHED THEN DELETE",
			migration.TxSingle},
		// The table is the one that had the name when the statement ran.
		{"renamed table", "ALTER TABLE orders RENAME TO sales; DELETE FROM sales WHERE note = 'cancelled'", migration.TxSingle},
		{"view", "CREATE VIEW noted AS SELECT * FROM orders; DELETE FROM noted WHERE note = 'cancelled'", migration.TxSingle},
		{"after a statement that matches", "UPDATE orders SET note = 'x'; " + deleteCancelled, migration.TxSingle},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			result, err := runGeneratedShop(t, tt.sql, tt.tx, nil)
			if err == nil {
				t.Fatalf("status = %s, warnings = %q; want an error", result.Status, result.Warnings)
			}
			for _, part := range []string{"cancelled", "public.orders", "no generated row matched", "--seed"} {
				if !strings.Contains(err.Error(), part) {
					t.Errorf("error = %q, want it to contain %q", err, part)
				}
			}
		})
	}
}

// Production is no larger than the volume measured, so the statement cannot
// take long there.
func TestUnmatchedStatementOfSmallTable(t *testing.T) {
	result, err := runGeneratedShop(t, deleteCancelled, migration.TxSingle, map[string]int64{"public.orders": 1000})
	if err != nil {
		t.Fatalf("Run: %v", err)
	}
	if result.Status != estimate.StatusOK || len(result.Warnings) != 1 {
		t.Fatalf("status = %s, warnings = %q; want OK and one warning", result.Status, result.Warnings)
	}
	for _, part := range []string{deleteCancelled, "public.orders", "no generated row matched", "--seed"} {
		if !strings.Contains(result.Warnings[0], part) {
			t.Errorf("warning = %q, want it to contain %q", result.Warnings[0], part)
		}
	}
}

func TestMatchedStatements(t *testing.T) {
	for _, sql := range []string{
		// The second statement takes no lock that the first does not hold.
		"UPDATE orders SET note = 'x'; UPDATE orders SET note = 'y' WHERE created_at > '2025-01-01'",
		// A table of the migration's own says nothing about production.
		"CREATE TABLE audit (id int); DELETE FROM audit",
	} {
		result, err := runGeneratedShop(t, sql, migration.TxSingle, nil)
		if err != nil {
			t.Fatalf("Run(%q): %v", sql, err)
		}
		if len(result.Warnings) != 0 {
			t.Errorf("Run(%q): warnings = %q, want none", sql, result.Warnings)
		}
	}
}

// What the seed holds is the user's answer.
func TestUnmatchedStatementWithSeed(t *testing.T) {
	result, err := runShop(t, deleteCancelled, migration.TxSingle, 1000, nil)
	if err != nil {
		t.Fatalf("Run: %v", err)
	}
	if len(result.Warnings) != 0 {
		t.Errorf("warnings = %q, want none", result.Warnings)
	}
}
