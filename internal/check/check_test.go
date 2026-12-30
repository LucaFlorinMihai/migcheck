package check

import (
	"fmt"
	"maps"
	"reflect"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/jackc/pgx/v5/pgconn"

	"github.com/LucaFlorinMihai/migcheck/internal/estimate"
	"github.com/LucaFlorinMihai/migcheck/internal/load"
	"github.com/LucaFlorinMihai/migcheck/internal/migration"
	"github.com/LucaFlorinMihai/migcheck/internal/observe"
	"github.com/LucaFlorinMihai/migcheck/internal/seed"
)

func TestWellSampled(t *testing.T) {
	const sample = 1_000_000
	tests := []struct {
		name               string
		small, large, prod int64
		want               bool
	}{
		{"both volumes of a big table", 250_000, 1_000_000, 50_000_000, true},
		{"production reached", 25, 100, 100, true},
		{"one row in production", 1, 1, 1, true},
		{"fixed table of its real size", 200, 200, 200, true},
		{"more rows than production", 200, 200, 100, true},
		{"empty in production", 0, 0, 0, true},
		{"rows where production has none", 5, 5, 0, true},
		{"a tenth of the sample", 50_000, 100_000, 50_000_000, true},
		{"less than a tenth of the sample", 49_999, 99_999, 50_000_000, false},
		{"rows / 1000", 250, 1000, 50_000_000, false},
		{"a tenth of a small table", 10, 40, 400, true},
		{"under a tenth of a small table", 10, 39, 400, false},
		{"small is over half of large", 500_001, 1_000_000, 50_000_000, false},
		{"barely grows", 999_999, 1_000_000, 50_000_000, false},
		{"does not grow", 200, 200, 10_000_000, false},
		{"left empty by the seed", 0, 0, 10_000_000, false},
	}
	for _, tt := range tests {
		if got := wellSampled(tt.small, tt.large, tt.prod, sample); got != tt.want {
			t.Errorf("%s: wellSampled(%d, %d, %d) = %t, want %t", tt.name, tt.small, tt.large, tt.prod, got, tt.want)
		}
	}
}

func TestUnsized(t *testing.T) {
	run := func(tables ...string) observe.Run {
		var s observe.Statement
		for _, table := range tables {
			s.Locks = append(s.Locks, observe.Lock{Table: table, Mode: "AccessExclusiveLock"})
		}
		return observe.Run{Units: []observe.Unit{{Statements: []observe.Statement{s}}}}
	}
	sizes := map[string]estimate.Sizes{"public.orders": {}}
	schema := map[string]string{"public.orders": "", "public.customers": "", "public.items": ""}

	// public.seeded is a table that the seed made, which the schema does not have.
	got := unsized([]observe.Run{run("public.orders", "public.items"), run("public.customers", "public.items", "public.seeded")}, sizes, schema)
	if want := []string{"public.customers", "public.items"}; !slices.Equal(got, want) {
		t.Errorf("unsized = %q, want %q", got, want)
	}
	if got := unsized([]observe.Run{run("public.orders")}, sizes, schema); len(got) != 0 {
		t.Errorf("unsized = %q, want none", got)
	}

	// A statement may name a table that no run saw locked.
	target := run()
	target.Units[0].Statements[0].Targets = [][]string{{"public.items", "public.orders"}, {"public.made"}}
	if got, want := unsized([]observe.Run{target}, sizes, schema), []string{"public.items"}; !slices.Equal(got, want) {
		t.Errorf("unsized = %q, want %q", got, want)
	}
}

// The tables that a DO block changed follow the rule of a plain UPDATE.
func TestShareOfRowsChangedByDO(t *testing.T) {
	const sql = "DO $$ BEGIN UPDATE orders SET status = 2 WHERE status = 1; END $$"
	held := map[string]int64{"public.customers": 1000, "public.orders": 1000}
	big := map[string]int64{"public.orders": 2000, "public.customers": 2000}
	tests := []struct {
		name      string
		changed   map[string]int64
		prod      map[string]int64
		status    estimate.Status
		warnings  int
		wantError string
	}{
		{"one row", map[string]int64{"public.orders": 1}, big, estimate.StatusOK, 0, "changed 1 of 1k generated rows in public.orders"},
		{"one table of two", map[string]int64{"public.customers": 1000, "public.orders": 99}, big, estimate.StatusOK,
			0, "changed 99 of 1k generated rows in public.orders"},
		{"a tenth", map[string]int64{"public.orders": 100}, big, estimate.StatusOK, 1, ""},
		{"all", map[string]int64{"public.orders": 1000}, big, estimate.StatusOK, 0, ""},
		{"one row, blocks", map[string]int64{"public.orders": 1}, big, estimate.StatusBlocks, 1, ""},
		{"one row, small in production", map[string]int64{"public.orders": 1},
			map[string]int64{"public.orders": 1000, "public.customers": 1000}, estimate.StatusOK, 1, ""},
	}
	for _, tt := range tests {
		runs := []observe.Run{{Units: []observe.Unit{{Tx: true, Statements: []observe.Statement{
			{SQL: sql, Changed: tt.changed},
		}}}}}

		warnings, err := checkChanges(runs, held, Config{Rows: tt.prod, SampleLarge: 1000}, tt.status)

		switch {
		case tt.wantError != "":
			if err == nil || !strings.Contains(err.Error(), tt.wantError) || !strings.Contains(err.Error(), "--seed") {
				t.Errorf("%s: warnings = %q, error = %v; want an error with %q", tt.name, warnings, err, tt.wantError)
			}
		case err != nil || len(warnings) != tt.warnings:
			t.Errorf("%s: warnings = %q, error = %v; want %d warnings", tt.name, warnings, err, tt.warnings)
		}
	}
}

// The time of work on the rows of a materialized view is unknown, which matters
// while a lock that blocks is held.
func TestCheckViewRows(t *testing.T) {
	statement := func(sql, table, mode string, views ...string) observe.Statement {
		s := observe.Statement{SQL: sql, ViewRows: views}
		if mode != "" {
			s.Locks = []observe.Lock{{Table: table, Mode: mode, View: table != "public.orders", Materialized: table == "public.totals"}}
		}
		return s
	}
	tx := func(statements ...observe.Statement) observe.Unit {
		return observe.Unit{Tx: true, Statements: statements}
	}
	outside := func(s observe.Statement) observe.Unit { return observe.Unit{Statements: []observe.Statement{s}} }
	const totals = "public.totals"
	drop := statement("DROP VIEW recent", "public.recent", "AccessExclusiveLock")
	read := statement("CREATE TABLE x AS TABLE totals", totals, "AccessShareLock", totals)
	tests := []struct {
		name  string
		units []observe.Unit
		sql   string // of the statement in the error, or "" for none
	}{
		{"locked by the statement", []observe.Unit{tx(statement("REFRESH MATERIALIZED VIEW top", "public.top", "AccessExclusiveLock", totals))},
			"REFRESH MATERIALIZED VIEW top"},
		{"locked by an earlier statement", []observe.Unit{tx(drop, statement("SELECT 1", "", ""), read)}, read.SQL},
		{"rows locked", []observe.Unit{tx(statement("DELETE FROM orders", "public.orders", observe.RowLocks), read)}, read.SQL},
		{"locked in a later transaction", []observe.Unit{tx(drop), tx(statement("SELECT 1", "", "")), tx(drop, read)}, read.SQL},
		{"locked in an earlier transaction", []observe.Unit{tx(drop), tx(read)}, ""},
		{"locked by an earlier statement outside", []observe.Unit{outside(drop), outside(read)}, ""},
		{"locked afterwards", []observe.Unit{tx(read, drop)}, ""},
		{"nothing locked", []observe.Unit{tx(read)}, ""},
		{"rows not used", []observe.Unit{tx(drop, statement("CREATE VIEW recent AS TABLE totals", totals, "AccessShareLock"))}, ""},
		{"index", []observe.Unit{tx(statement("CREATE INDEX ON totals (id)", totals, "ShareLock", totals))}, ""},
		// The lock that stops the readers is on the index.
		{"rebuilt index", []observe.Unit{tx(statement("REINDEX TABLE totals", totals, "ShareLock", totals))}, "REINDEX TABLE totals"},
		{"lock missed by the sampler", []observe.Unit{outside(statement("VACUUM FULL totals", "", "", totals))}, "VACUUM FULL totals"},
	}
	for _, tt := range tests {
		run := observe.Run{Units: tt.units}
		// The runs can differ in what the statement read.
		other := observe.Run{}
		for _, unit := range tt.units {
			unit.Statements = slices.Clone(unit.Statements)
			for i := range unit.Statements {
				unit.Statements[i].ViewRows = nil
			}
			other.Units = append(other.Units, unit)
		}
		result := estimate.Evaluate(estimate.Input{Small: []observe.Run{other}, Large: []observe.Run{run}, MaxBlock: time.Second})
		if result.Status != estimate.StatusOK {
			t.Fatalf("%s: status = %s, want OK", tt.name, result.Status)
		}

		err := checkViewRows(result, []observe.Run{other, run})

		if tt.sql == "" {
			if err != nil {
				t.Errorf("%s: error = %v, want none", tt.name, err)
			}
			continue
		}
		if err == nil || !strings.HasPrefix(err.Error(), fmt.Sprintf("%q works on the rows of %s ", tt.sql, totals)) ||
			!strings.Contains(err.Error(), "materialized views have no size here") {
			t.Errorf("%s: error = %v, want one about %q and %s", tt.name, err, tt.sql, totals)
		}
	}
}

func TestNamesOutsideTx(t *testing.T) {
	tests := []struct {
		sql   string
		names []string
		all   bool
	}{
		{"VACUUM FULL", nil, true},
		{"REINDEX SCHEMA CONCURRENTLY public", nil, true},
		{"REINDEX SCHEMA public", nil, true},
		{"CLUSTER", nil, true},
		{"VACUUM FULL orders", []string{"orders"}, false},
		{"VACUUM FULL orders; VACUUM", []string{"orders"}, true},
		{"ALTER TABLE orders ADD c int", nil, false},
	}
	for _, tt := range tests {
		units, err := migration.Parse(tt.sql, migration.TxNone)
		if err != nil {
			t.Fatalf("Parse(%q): %v", tt.sql, err)
		}
		names, all, err := namesOutsideTx(units)
		if err != nil {
			t.Fatalf("namesOutsideTx(%q): %v", tt.sql, err)
		}
		if !slices.Equal(names, tt.names) || all != tt.all {
			t.Errorf("namesOutsideTx(%q) = %q, %t; want %q, %t", tt.sql, names, all, tt.names, tt.all)
		}
	}
}

// Every table that is filled gets the volumes of its own production size,
// whether the migration touches it or not.
func TestGeneratedRows(t *testing.T) {
	tables := []seed.Table{{Name: "public.customers"}, {Name: "public.regions"}, {Name: "public.empty"}, {Name: "public.orders"}}

	small, large := generatedRows(tables, map[string]int64{"public.regions": 40, "public.empty": 0}, 1_000_000)

	wantSmall := map[string]int64{"public.customers": 250_000, "public.regions": 10, "public.empty": 0, "public.orders": 250_000}
	wantLarge := map[string]int64{"public.customers": 1_000_000, "public.regions": 40, "public.empty": 0, "public.orders": 1_000_000}
	if !maps.Equal(small, wantSmall) || !maps.Equal(large, wantLarge) {
		t.Errorf("generatedRows = %v, %v; want %v, %v", small, large, wantSmall, wantLarge)
	}
}

// A migration that only lacks what the throwaway server cannot have, or that
// only the measuring breaks, says nothing about production.
func TestFailedOrNotMeasured(t *testing.T) {
	const (
		concurrently = "CONCURRENTLY cannot be used when the materialized view is not populated"
		refresh      = "REFRESH MATERIALIZED VIEW CONCURRENTLY "
		addRefresh   = "add a REFRESH MATERIALIZED VIEW of it, named with its schema, to the end of the --schema file"
	)
	// totals comes from the schema file. A view that the migration made or emptied
	// is not in the list.
	unfilled := []string{"other", "totals"}
	tests := []struct {
		name, sql, code, message string
		alone                    bool
		want                     string // in the error, or "" for FAILS
	}{
		{"role", "SELECT 1", "42704", `role "reporting" does not exist`, false,
			`add CREATE ROLE "reporting"; to the end of the --schema file`},
		{"SET ROLE", "SELECT 1", "22023", `role "reporting" does not exist`, false, `add CREATE ROLE "reporting";`},
		{"role with quotes", "SELECT 1", "42704", `role "My "odd" role" does not exist`, true,
			`add CREATE ROLE "My ""odd"" role";`},
		{"extension", "SELECT 1", "0A000", `extension "vector" is not available`, false,
			`the postgres image does not have the extension "vector"`},
		{"refresh of a dumped view", refresh + "totals", "0A000", concurrently, false, addRefresh},
		{"refresh with a schema", refresh + `public."totals"`, "0A000", concurrently, false, addRefresh},
		{"hidden refresh", "SELECT refresh_all()", "0A000", concurrently, false, addRefresh},
		{"read of a dumped view", "SELECT 1", "55000", `materialized view "totals" has not been populated`, false,
			"to the end of the --schema file. That does not help if a lock that blocks is held"},
		{"database", "SELECT 1", "3D000", `database "shop" does not exist`, false, "the database has another name here"},
		{"REINDEX DATABASE", "SELECT 1", "0A000", "can only reindex the currently open database", true,
			"the database has another name here"},
		{"COMMIT inside a statement", "SELECT 1", "2D000", "invalid transaction termination", true,
			"a DO block or procedure with its own COMMIT cannot be measured"},

		{"COMMIT inside a transaction", "SELECT 1", "2D000", "invalid transaction termination", false, ""},
		{"refresh of an own view", refresh + "per_order", "0A000", concurrently, false, ""},
		{"refresh of an own view with a like name", refresh + "public.my_totals", "0A000", concurrently, false, ""},
		{"read of an own view", "SELECT 1", "55000", `materialized view "per_order" has not been populated`, false, ""},
		{"other missing extension", "SELECT 1", "42704", `extension "vector" does not exist`, false, ""},
		{"type", "SELECT 1", "42704", `type "mood" does not exist`, false, ""},
		{"value", "SELECT 1", "22023", "0 is outside the valid range for parameter \"port\" (1 .. 65535)", false, ""},
		{"column of a view", "SELECT 1", "0A000", "cannot alter type of a column used by a view or rule", false, ""},
		{"view without a unique index", refresh + "totals", "55000", `cannot refresh materialized view "public.totals" concurrently`,
			false, ""},
		{"message of the migration", "SELECT 1", "P0001", `role "reporting" does not exist`, false, ""},
	}
	for _, tt := range tests {
		failure := &observe.MigrationError{SQL: tt.sql, Alone: tt.alone, Unfilled: unfilled,
			Err: &pgconn.PgError{Severity: "ERROR", Code: tt.code, Message: tt.message}}

		result, err := failed(Config{Tx: migration.TxSingle}, fmt.Errorf("run: %w", failure))

		switch {
		case tt.want == "":
			if err != nil || result.Status != estimate.StatusFails || result.FailedCode != tt.code {
				t.Errorf("%s: result = %+v, error = %v; want FAILS", tt.name, result, err)
			}
		case err == nil || !strings.Contains(err.Error(), tt.want) || !strings.Contains(err.Error(), tt.message) ||
			!strings.Contains(err.Error(), "statement: "+tt.sql):
			t.Errorf("%s: result = %+v, error = %v; want an error with %q, the message and the statement", tt.name, result, err, tt.want)
		}
	}

	// Without such a view in the schema, a hidden refresh is of one that the
	// migration made.
	failure := &observe.MigrationError{SQL: "SELECT refresh_all()", Err: &pgconn.PgError{Code: "0A000", Message: concurrently}}
	if result, err := failed(Config{}, failure); err != nil || result.Status != estimate.StatusFails {
		t.Errorf("hidden refresh of an own view: result = %+v, error = %v; want FAILS", result, err)
	}
}

// A deadlock with the traffic is one that production would have too.
func TestDeadlockHint(t *testing.T) {
	err := &observe.MigrationError{SQL: "ALTER TABLE orders ADD c int", Err: &pgconn.PgError{Code: "40P01"}}

	result, got := failed(Config{Tx: migration.TxSingle}, err)

	const hint = "queries that change the same rows can deadlock with this migration: change the data in a separate transaction"
	if got != nil || result.Status != estimate.StatusFails || result.Hint != hint {
		t.Errorf("status = %s, hint = %q, error = %v; want FAILS with the hint", result.Status, result.Hint, got)
	}
}

// Postgres may break a deadlock by cancelling a query of the traffic, and then
// the migration succeeds.
func TestDeadlockedTraffic(t *testing.T) {
	const alter = "ALTER TABLE orders ADD c int"
	run := observe.Run{Units: []observe.Unit{{Tx: true, Statements: []observe.Statement{
		{SQL: "UPDATE orders SET id = id", Locks: []observe.Lock{{Table: "public.orders", Mode: observe.RowLocks}}},
		{SQL: alter, Locks: []observe.Lock{{Table: "public.orders", Mode: "AccessExclusiveLock"}}},
	}}}}
	cfg := Config{Name: "m.sql", MaxBlock: time.Second}

	result, deadlocked := deadlockedTraffic(cfg, run, load.Stats{Total: 10, Failed: 1, Deadlocks: 1})

	want := estimate.Result{
		Migration: "m.sql", Status: estimate.StatusFails, MaxBlock: time.Second,
		FailedSQL: alter, FailedCode: "40P01", Hint: deadlockHint,
		Error: "deadlock detected: Postgres cancelled a query that changes the same rows",
	}
	if !deadlocked || !reflect.DeepEqual(result, want) {
		t.Errorf("result = %+v, %t; want %+v", result, deadlocked, want)
	}
	// A deadlock with no statement to blame is a failure all the same.
	if result, deadlocked := deadlockedTraffic(cfg, observe.Run{}, load.Stats{Deadlocks: 1}); !deadlocked || result.FailedSQL != "" {
		t.Errorf("result = %+v, %t; want FAILS without a statement", result, deadlocked)
	}
	if result, deadlocked := deadlockedTraffic(cfg, run, load.Stats{Total: 10, Failed: 1}); deadlocked {
		t.Errorf("result = %+v without a deadlock, want none", result)
	}
}
