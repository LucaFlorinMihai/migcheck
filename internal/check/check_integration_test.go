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

	"github.com/LucaFlorinMihai/migcheck/internal/estimate"
	"github.com/LucaFlorinMihai/migcheck/internal/migration"
	"github.com/LucaFlorinMihai/migcheck/internal/pg"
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
	END $$;`, migration.TxSingle, 1_000_000, map[string]int64{"public.customers": 20_000_000})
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

// viewSchema has a view and a materialized view, the way pg_dump writes them.
const viewSchema = `
CREATE TABLE orders (id int PRIMARY KEY, customer_id int NOT NULL, amount numeric(10,2) NOT NULL);
CREATE VIEW recent AS SELECT id, amount FROM orders;
CREATE MATERIALIZED VIEW totals AS SELECT customer_id, sum(amount) AS total FROM orders GROUP BY 1 WITH NO DATA;`

// Nothing locks the tables against anyone here, only the views. They are not
// tables that could be filled, counted or sent queries.
func TestLockedViews(t *testing.T) {
	tests := []struct {
		name, sql, view   string
		prod, sampleLarge int64
		status            estimate.Status
	}{
		{"refresh", "REFRESH MATERIALIZED VIEW totals", "public.totals", 500_000_000, 100_000, estimate.StatusBlocks},
		{"recreate", "DROP MATERIALIZED VIEW totals; CREATE MATERIALIZED VIEW totals AS " +
			"SELECT customer_id, max(amount) AS highest FROM orders GROUP BY 1", "public.totals", 500_000_000, 100_000, estimate.StatusBlocks},
		// Near the volume, so that noise does not turn the verdict.
		{"replace", "CREATE OR REPLACE VIEW recent AS SELECT id, amount FROM orders WHERE id > 5", "public.recent",
			2000, 1000, estimate.StatusOK},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			result, err := Run(context.Background(), Config{
				Name: "migration.sql", Migration: tt.sql, Schema: viewSchema,
				Rows: map[string]int64{"public.orders": tt.prod}, Tx: migration.TxSingle,
				MaxBlock: time.Second, PGVersion: "17", SampleLarge: tt.sampleLarge,
			}, io.Discard)
			if err != nil {
				t.Fatalf("Run: %v", err)
			}
			logResult(t, result)

			if result.Status != tt.status {
				t.Errorf("status = %s, want %s", result.Status, tt.status)
			}
			if !slices.ContainsFunc(result.Statements[0].Locks, func(l estimate.LockReport) bool {
				return l.Table == tt.view && l.BlocksReads && l.BlocksWrites
			}) {
				t.Errorf("locks = %+v, want one that blocks %s", result.Statements[0].Locks, tt.view)
			}
			if last := result.Statements[len(result.Statements)-1]; last.SizeTable != "public.orders" {
				t.Errorf("statement = %+v, want it scaled by public.orders", last)
			}
			if load := result.Load; load == nil || load.Rows != tt.sampleLarge || load.Failed != 0 {
				t.Errorf("Load = %+v, want the queries of orders alone", load)
			}
			if slices.ContainsFunc(result.Warnings, func(w string) bool { return strings.Contains(w, "public.") }) {
				t.Errorf("warnings = %q, want none about a table", result.Warnings)
			}
		})
	}
}

// levelSchema has a materialized view that reads another one. Both have data in
// the sense of Postgres, although the table is empty.
const levelSchema = `
CREATE TABLE orders (id int PRIMARY KEY, amount int NOT NULL);
CREATE MATERIALIZED VIEW totals AS SELECT id, amount FROM orders;
CREATE UNIQUE INDEX totals_id ON totals (id);
CREATE MATERIALIZED VIEW top AS SELECT count(*) FROM totals;
CREATE VIEW recent AS SELECT id FROM totals;`

func TestRowsOfMaterializedViews(t *testing.T) {
	const seed = "INSERT INTO orders SELECT g, g FROM generate_series(1, :rows) g; REFRESH MATERIALIZED VIEW totals;"
	tests := []struct {
		name, sql, seed string
		tx              migration.TxMode
		status          estimate.Status // or "" for an error
	}{
		{"refresh from another view", "REFRESH MATERIALIZED VIEW top", "", migration.TxSingle, ""},
		{"with a seed", "REFRESH MATERIALIZED VIEW top", seed, migration.TxSingle, ""},
		{"cluster", "CLUSTER totals USING totals_id", "", migration.TxSingle, ""},
		{"vacuum full", "VACUUM FULL totals", "", migration.TxNone, ""},
		{"read after a drop", "DROP VIEW recent; CREATE TABLE kept AS SELECT id FROM totals", "", migration.TxSingle, ""},
		{"read of a recreated view", "DROP VIEW recent; CREATE VIEW recent AS SELECT amount FROM totals; " +
			"CREATE TABLE kept AS SELECT * FROM recent", "", migration.TxSingle, ""},
		{"read after a slow lock", "LOCK TABLE orders; SELECT pg_sleep(1.2); SELECT count(*) FROM totals", "",
			migration.TxSingle, estimate.StatusBlocks},
		{"read in its own transaction", "DROP VIEW recent; CREATE TABLE kept AS SELECT id FROM totals", "",
			migration.TxNone, estimate.StatusOK},
		{"refresh from a table", "REFRESH MATERIALIZED VIEW totals", "", migration.TxSingle, estimate.StatusOK},
		{"definitions", "ALTER MATERIALIZED VIEW totals RENAME TO sums; CREATE OR REPLACE VIEW recent AS SELECT id FROM sums WHERE id > 5; " +
			"DROP VIEW recent; CREATE VIEW recent AS SELECT amount FROM sums; DROP MATERIALIZED VIEW top", "", migration.TxSingle, estimate.StatusOK},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			result, err := Run(context.Background(), Config{
				Name: "migration.sql", Migration: tt.sql, Schema: levelSchema, Seed: tt.seed,
				Rows: map[string]int64{"public.orders": 2000}, Tx: tt.tx,
				MaxBlock: time.Second, PGVersion: "17", SampleLarge: 1000,
			}, io.Discard)
			if tt.status == "" {
				wantError(t, result, err, "works on the rows of public.totals", "no size")
				return
			}
			wantWarnings(t, result, err, tt.status)
		})
	}
}

// What the migration itself breaks fails in production too. What only the empty
// database breaks says nothing about it.
func TestFailsForItsOwnReasons(t *testing.T) {
	const (
		schema = "CREATE TABLE orders (id int PRIMARY KEY, amount int NOT NULL); " +
			"CREATE MATERIALIZED VIEW totals AS SELECT id FROM orders WITH NO DATA; CREATE UNIQUE INDEX ON totals (id);"
		create = "CREATE MATERIALIZED VIEW mine AS SELECT id FROM orders WITH NO DATA; CREATE UNIQUE INDEX ON mine (id); "
		commit = "DO $$ BEGIN UPDATE orders SET amount = 1; COMMIT; END $$;"
	)
	tests := []struct {
		name, sql string
		tx        migration.TxMode
		want      string // in the error, or "" for FAILS
	}{
		{"own view", create + "REFRESH MATERIALIZED VIEW CONCURRENTLY mine", migration.TxSingle, ""},
		{"read of an emptied view", "REFRESH MATERIALIZED VIEW totals WITH NO DATA; SELECT * FROM totals", migration.TxNone, ""},
		{"dumped view next to an own one", create + "REFRESH MATERIALIZED VIEW CONCURRENTLY totals", migration.TxNone,
			"add a REFRESH MATERIALIZED VIEW of it"},
		{"COMMIT in a block of the file", "BEGIN; " + commit + " COMMIT;", migration.TxNone, ""},
		{"COMMIT outside the blocks of the file", "BEGIN; ALTER TABLE orders ADD c int; COMMIT; " + commit, migration.TxSingle,
			"cannot be measured"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			result, err := Run(context.Background(), Config{
				Name: "migration.sql", Migration: tt.sql, Schema: schema,
				Tx: tt.tx, MaxBlock: time.Second, PGVersion: "17", SampleLarge: 1000,
			}, io.Discard)
			if tt.want != "" {
				wantError(t, result, err, tt.want)
				return
			}
			wantWarnings(t, result, err, estimate.StatusFails)
		})
	}
}

// ticketSchema has the columns that the filters of the tests need.
const ticketSchema = `
CREATE TABLE orders (id int PRIMARY KEY, status int NOT NULL, state text NOT NULL, created_at timestamptz NOT NULL);
CREATE TABLE archive (id int, state text);`

// runGenerated checks sql against ticketSchema without a seed, with volumes of
// at most 1000 rows. Unless rows says otherwise, the tables have 2000 rows in
// production: more than is measured, and so near that the noise of such small
// volumes does not turn the verdict.
func runGenerated(t *testing.T, sql string, tx migration.TxMode, rows map[string]int64) (estimate.Result, error) {
	t.Helper()
	if rows == nil {
		rows = map[string]int64{"public.orders": 2000, "public.archive": 2000}
	}
	return Run(context.Background(), Config{
		Name: "migration.sql", Migration: sql, Schema: ticketSchema,
		Rows: rows, Tx: tx, MaxBlock: time.Second, PGVersion: "17", SampleLarge: 1000,
	}, io.Discard)
}

// wantError checks that there is an error that contains the parts.
func wantError(t *testing.T, result estimate.Result, err error, parts ...string) {
	t.Helper()
	if err == nil {
		t.Fatalf("status = %s, warnings = %q; want an error", result.Status, result.Warnings)
	}
	for _, part := range parts {
		if !strings.Contains(err.Error(), part) {
			t.Errorf("error = %q, want it to contain %q", err, part)
		}
	}
}

// wantWarnings checks the status and that there is one warning for each of the
// parts, in order, with that part.
func wantWarnings(t *testing.T, result estimate.Result, err error, status estimate.Status, parts ...string) {
	t.Helper()
	if err != nil {
		t.Fatalf("Run: %v", err)
	}
	if result.Status != status || len(result.Warnings) != len(parts) {
		t.Fatalf("status = %s, warnings = %q; want %s and %d warnings", result.Status, result.Warnings, status, len(parts))
	}
	for i, part := range parts {
		if !strings.Contains(result.Warnings[i], part) {
			t.Errorf("warning = %q, want it to contain %q", result.Warnings[i], part)
		}
	}
}

const deleteCancelled = "DELETE FROM orders WHERE state = 'cancelled'"

// Too few generated rows match, so little was measured and the tool must not say
// OK.
func TestTooFewRowsChanged(t *testing.T) {
	tests := []struct {
		name, sql, count string
		tx               migration.TxMode
	}{
		{"one integer status", "UPDATE orders SET status = 2 WHERE status = 1", "1 of 1k", migration.TxSingle},
		{"delete", deleteCancelled, "0 of 1k", migration.TxSingle},
		{"delete in WITH", "WITH gone AS (DELETE FROM orders WHERE state = 'cancelled' RETURNING id, state) " +
			"INSERT INTO archive SELECT * FROM gone", "0 of 1k", migration.TxSingle},
		{"update in DO", "DO $$ BEGIN UPDATE orders SET state = 'x' WHERE state = 'pending'; END $$",
			"changed no generated row", migration.TxSingle},
		{"update outside a transaction", "UPDATE orders SET state = 'x' WHERE state = 'cancelled'", "0 of 1k", migration.TxNone},
		{"merge", "MERGE INTO orders o USING archive a ON o.id = a.id AND o.state = 'cancelled' WHEN MATCHED THEN DELETE", "0 of 1k", migration.TxSingle},
		// The table is the one that had the name when the statement ran.
		{"renamed table", "ALTER TABLE orders RENAME TO sales; DELETE FROM sales WHERE state = 'cancelled'",
			"0 of 1k", migration.TxSingle},
		{"view", "CREATE VIEW stated AS SELECT * FROM orders; DELETE FROM stated WHERE state = 'cancelled'",
			"0 of 1k", migration.TxSingle},
		{"after a statement that changes all", "UPDATE orders SET state = 'x'; " + deleteCancelled, "0 of 1k", migration.TxSingle},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			result, err := runGenerated(t, tt.sql, tt.tx, nil)
			parts := []string{tt.count, "--seed"}
			if !strings.Contains(tt.sql, "DO $$") {
				parts = append(parts, "public.orders")
			}
			wantError(t, result, err, parts...)
		})
	}
}

// One matching row in a DO block is as little as in a plain UPDATE.
func TestTooFewRowsChangedByDO(t *testing.T) {
	result, err := runGenerated(t, "DO $$ BEGIN UPDATE orders SET status = 2 WHERE status = 1; END $$", migration.TxSingle, nil)
	wantError(t, result, err, "changed 1 of 1k generated rows in public.orders", "--seed")
}

// A verdict that it blocks stands: more matching rows could only take longer.
func TestTooFewRowsChangedButBlocks(t *testing.T) {
	const slow = "LOCK TABLE orders; SELECT pg_sleep(1.2); "

	result, err := runGenerated(t, slow+"UPDATE orders SET status = 2 WHERE status = 1", migration.TxSingle, nil)
	wantWarnings(t, result, err, estimate.StatusBlocks, "changed 1 of 1k generated rows in public.orders")

	result, err = runGenerated(t, slow+"DO $$ BEGIN "+deleteCancelled+"; END $$", migration.TxSingle, nil)
	wantWarnings(t, result, err, estimate.StatusBlocks, "changed no generated row")
}

// Production is no larger than the volume measured, so the statement cannot
// take long there.
func TestTooFewRowsChangedInSmallTable(t *testing.T) {
	small := map[string]int64{"public.orders": 1000}

	result, err := runGenerated(t, "UPDATE orders SET status = 2 WHERE status = 1", migration.TxSingle, small)
	wantWarnings(t, result, err, estimate.StatusOK, "changed 1 of 1k generated rows in public.orders")

	result, err = runGenerated(t, "DO $$ BEGIN "+deleteCancelled+"; END $$", migration.TxSingle, small)
	wantWarnings(t, result, err, estimate.StatusOK, "changed no generated row")
}

// Enough rows change to measure, but not all, or not by name.
func TestSomeRowsChanged(t *testing.T) {
	tests := []struct {
		name, sql string
		warnings  []string
	}{
		// About a tenth of the dates are after this.
		{"date filter", "UPDATE orders SET state = 'x' WHERE created_at > '2024-12-01'",
			[]string{"of 1k generated rows in public.orders; the estimate assumes production matches the same share"}},
		{"DO", "DO $$ BEGIN UPDATE orders SET state = 'x' WHERE id <= 500; END $$",
			[]string{"changed 500 of 1k generated rows in public.orders"}},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			result, err := runGenerated(t, tt.sql, migration.TxSingle, nil)
			wantWarnings(t, result, err, estimate.StatusOK, tt.warnings...)
		})
	}
}

func TestNothingToSayAboutChanges(t *testing.T) {
	for _, sql := range []string{
		"UPDATE orders SET state = 'x'",
		// The second statement takes no lock that the first does not hold.
		"UPDATE orders SET state = 'x'; UPDATE orders SET state = 'y'",
		"DO $$ BEGIN PERFORM count(*) FROM orders; ALTER TABLE orders ADD c int; END $$",
		// A table of the migration's own says nothing about production.
		"CREATE TABLE audit (id int); DELETE FROM audit",
	} {
		result, err := runGenerated(t, sql, migration.TxSingle, nil)
		if err != nil {
			t.Fatalf("Run(%q): %v", sql, err)
		}
		if len(result.Warnings) != 0 {
			t.Errorf("Run(%q): warnings = %q, want none", sql, result.Warnings)
		}
	}
}

// A subquery that finds more than one row depends on the rows, like a broken
// constraint.
func TestCardinalityViolationOnGeneratedData(t *testing.T) {
	result, err := runGenerated(t, "UPDATE orders SET status = (SELECT status FROM orders)", migration.TxSingle, nil)
	wantError(t, result, err, "21000", "generated data", "--seed")
}

// What the seed holds is the user's answer.
func TestTooFewRowsChangedWithSeed(t *testing.T) {
	result, err := runShop(t, "DELETE FROM orders WHERE note = 'cancelled'", migration.TxSingle, 1000, nil)
	wantWarnings(t, result, err, estimate.StatusOK)
}

// loadSchema has a table with a primary key, one without and one that stays
// empty.
const (
	loadSchema = `
CREATE TABLE orders (id int PRIMARY KEY, note text);
CREATE TABLE log (note text);
CREATE TABLE empty (id int PRIMARY KEY);`
	loadSeed = `
INSERT INTO orders SELECT g, 'n' FROM generate_series(1, :rows) g;
INSERT INTO log SELECT 'n' FROM generate_series(1, :rows) g;`
)

func runLoaded(t *testing.T, sql string) estimate.Result {
	t.Helper()
	result, err := Run(context.Background(), Config{
		Name: "migration.sql", Migration: sql, Schema: loadSchema, Seed: loadSeed,
		Rows: map[string]int64{"public.orders": 2000, "public.log": 2000, "public.empty": 0},
		Tx:   migration.TxSingle, MaxBlock: time.Second, PGVersion: "17", SampleLarge: 1000,
	}, io.Discard)
	if err != nil {
		t.Fatalf("Run: %v", err)
	}
	return result
}

func TestQueriesDelayedUnderLoad(t *testing.T) {
	result := runLoaded(t, "LOCK TABLE orders; SELECT pg_sleep(1.2); ALTER TABLE log ADD c int; ALTER TABLE empty ADD c int")

	load := result.Load
	if load == nil || load.Rows != 1000 || load.Total == 0 || load.Delayed == 0 || load.Failed != 0 {
		t.Errorf("Load = %+v, want delayed queries at 1000 rows", load)
	}
	want := []string{"no queries were sent to public.log, which has no primary key"}
	if result.Status != estimate.StatusBlocks || !slices.Equal(result.Warnings, want) {
		t.Errorf("status = %s, warnings = %q; want BLOCKS and %q", result.Status, result.Warnings, want)
	}
}

func TestNoQueriesSent(t *testing.T) {
	result := runLoaded(t, "ALTER TABLE empty ADD c int")

	if result.Load != nil || len(result.Warnings) != 0 {
		t.Errorf("Load = %+v, warnings = %q; want neither", result.Load, result.Warnings)
	}
}

// The traffic is stopped although the migration fails under it.
func TestFailsUnderLoad(t *testing.T) {
	result := runLoaded(t, "DO $$ BEGIN IF EXISTS (SELECT FROM orders) THEN RAISE 'no'; END IF; END $$")

	if result.Status != estimate.StatusFails || result.Load != nil {
		t.Errorf("status = %s, Load = %+v; want FAILS without a load", result.Status, result.Load)
	}
}

// Postgres breaks the deadlock of this migration and the traffic on either side.
// Whichever it is, and if none occurs, the report says that it can.
func TestDeadlockWithTrafficIsNotSilent(t *testing.T) {
	result, err := runShop(t, "UPDATE customers SET email = lower(email); ALTER TABLE customers ADD COLUMN x int;",
		migration.TxSingle, 1000, map[string]int64{"public.orders": 1000, "public.customers": 1000})
	if err != nil {
		t.Fatalf("Run: %v", err)
	}
	const warning = "public.customers is changed and then locked in the same transaction: " +
		"queries that change the same rows can deadlock with it"
	if result.Status != estimate.StatusFails && !slices.Contains(result.Warnings, warning) {
		t.Errorf("status = %s, warnings = %q; want FAILS or the warning", result.Status, result.Warnings)
	}
}
