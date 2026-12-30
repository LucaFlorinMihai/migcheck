//go:build integration

package observe

import (
	"context"
	"errors"
	"fmt"
	"log"
	"os"
	"slices"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"

	"github.com/LucaFlorinMihai/migcheck/internal/migration"
	"github.com/LucaFlorinMihai/migcheck/internal/pg"
)

const template = "base"

const schema = `
CREATE TABLE t (id int PRIMARY KEY, v text);
INSERT INTO t SELECT g, 'v' FROM generate_series(1, 250000) g;
CREATE TABLE other (id int UNIQUE DEFERRABLE INITIALLY DEFERRED);
INSERT INTO other VALUES (1);
CREATE TABLE parent (id int PRIMARY KEY);
CREATE TABLE child (parent int REFERENCES parent ON DELETE CASCADE);
INSERT INTO parent VALUES (1);
INSERT INTO child VALUES (1);
CREATE VIEW parents AS SELECT id FROM parent;
CREATE MATERIALIZED VIEW parent_ids AS SELECT id FROM parent;
CREATE UNIQUE INDEX ON parent_ids (id);
CREATE MATERIALIZED VIEW dry AS SELECT id FROM parent WITH NO DATA;
CREATE INDEX dry_id ON dry (id);
`

var (
	server    *pg.Server
	databases atomic.Int64
)

func TestMain(m *testing.M) {
	os.Exit(runTests(m))
}

// runTests shares one server between the tests of the package.
func runTests(m *testing.M) int {
	ctx := context.Background()
	s, err := pg.Start(ctx, "17")
	if err != nil {
		log.Printf("Start: %v", err)
		return 1
	}
	defer func() {
		if err := s.Stop(); err != nil {
			log.Printf("Stop: %v", err)
		}
	}()
	if err := s.CreateDB(ctx, template, ""); err != nil {
		log.Print(err)
		return 1
	}
	if err := s.Psql(ctx, template, schema, nil); err != nil {
		log.Print(err)
		return 1
	}
	server = s
	return m.Run()
}

// newDB returns the DSN of a fresh copy of the template.
func newDB(t *testing.T) string {
	t.Helper()
	ctx := context.Background()
	name := fmt.Sprintf("test%d", databases.Add(1))
	if err := server.CreateDB(ctx, name, template); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		if err := server.DropDB(ctx, name); err != nil {
			t.Error(err)
		}
	})
	return server.DSN(name)
}

func inTx(statements ...string) migration.Unit {
	return migration.Unit{Statements: statements, Tx: true}
}

func outsideTx(statement string) migration.Unit {
	return migration.Unit{Statements: []string{statement}}
}

func migrate(t *testing.T, units ...migration.Unit) Run {
	t.Helper()
	run, err := Migrate(context.Background(), newDB(t), units)
	if err != nil {
		t.Fatalf("Migrate: %v", err)
	}
	return run
}

// locks lists the locks of s as "table mode".
func locks(s Statement) []string {
	var list []string
	for _, l := range s.Locks {
		list = append(list, l.Table+" "+l.Mode)
	}
	return list
}

func wantLocks(t *testing.T, s Statement, want ...string) {
	t.Helper()
	if got := locks(s); !slices.Equal(got, want) {
		t.Errorf("locks of %q = %q, want %q", s.SQL, got, want)
	}
}

func wantLock(t *testing.T, s Statement, want string) {
	t.Helper()
	if got := locks(s); !slices.Contains(got, want) {
		t.Errorf("locks of %q = %q, want them to include %q", s.SQL, got, want)
	}
}

func TestAddColumn(t *testing.T) {
	run := migrate(t, inTx("ALTER TABLE t ADD c int"))

	s := run.Units[0].Statements[0]
	wantLocks(t, s, "public.t AccessExclusiveLock")
	if len(s.Rewritten) != 0 {
		t.Errorf("Rewritten = %q, want none", s.Rewritten)
	}
	if !run.Units[0].Tx || s.SQL != "ALTER TABLE t ADD c int" || s.Duration <= 0 {
		t.Errorf("unit = %+v, want the statement, its duration and Tx", run.Units[0])
	}
	if s.Locks[0].Held != 0 {
		t.Errorf("Held = %v, want 0 inside a transaction", s.Locks[0].Held)
	}
}

func TestRewrite(t *testing.T) {
	run := migrate(t, inTx("ALTER TABLE t ALTER id TYPE bigint", "ALTER TABLE t ADD c int"))

	first, second := run.Units[0].Statements[0], run.Units[0].Statements[1]
	if !slices.Equal(first.Rewritten, []string{"public.t"}) {
		t.Errorf("Rewritten = %q, want public.t", first.Rewritten)
	}
	if len(second.Rewritten) != 0 {
		t.Errorf("Rewritten of the next statement = %q, want none", second.Rewritten)
	}
}

func TestDropTable(t *testing.T) {
	run := migrate(t, inTx("DROP TABLE t"))

	s := run.Units[0].Statements[0]
	wantLock(t, s, "public.t AccessExclusiveLock")
	if len(s.Rewritten) != 0 {
		t.Errorf("Rewritten = %q, want none", s.Rewritten)
	}
}

func TestCreatedTableIgnored(t *testing.T) {
	run := migrate(t, inTx("CREATE TABLE n(id int)", "ALTER TABLE n ADD c int"))

	for _, s := range run.Units[0].Statements {
		wantLocks(t, s)
	}
}

func TestNewLocksPerTransaction(t *testing.T) {
	run := migrate(t,
		inTx("SELECT count(*) FROM t", "ALTER TABLE t ADD a int", "ALTER TABLE t ADD b int"),
		inTx("ALTER TABLE t ADD c int"),
	)

	first := run.Units[0].Statements
	wantLocks(t, first[0], "public.t AccessShareLock")
	wantLocks(t, first[1], "public.t AccessExclusiveLock")
	wantLocks(t, first[2])
	wantLocks(t, run.Units[1].Statements[0], "public.t AccessExclusiveLock")
}

func TestTables(t *testing.T) {
	run := migrate(t, inTx("ALTER TABLE t ADD c int"), inTx("SELECT * FROM other"))

	if got, want := run.Tables(), []string{"public.other", "public.t"}; !slices.Equal(got, want) {
		t.Errorf("Tables() = %q, want %q", got, want)
	}
}

// Queries can use a view as they use a table, but it is not one that can be
// filled or that has a size.
func TestViews(t *testing.T) {
	run := migrate(t,
		inTx("CREATE OR REPLACE VIEW parents AS SELECT id FROM parent WHERE id > 0"),
		inTx("REFRESH MATERIALIZED VIEW parent_ids"),
		inTx("DROP MATERIALIZED VIEW parent_ids", "CREATE MATERIALIZED VIEW parent_ids AS SELECT id FROM parent"),
	)

	for i, want := range []string{"public.parents", "public.parent_ids", "public.parent_ids"} {
		s := run.Units[i].Statements[0]
		wantLock(t, s, want+" AccessExclusiveLock")
		for _, l := range s.Locks {
			if l.View != (l.Table != "public.parent") || l.Materialized != (l.Table == "public.parent_ids") {
				t.Errorf("%q: View or Materialized of %+v is wrong", s.SQL, l)
			}
		}
		if len(s.Rewritten) != 0 {
			t.Errorf("%q: Rewritten = %q, want none", s.SQL, s.Rewritten)
		}
	}
	// The new view of that name is not the old one.
	wantLocks(t, run.Units[2].Statements[1], "public.parent AccessShareLock")
	if got, want := run.Tables(), []string{"public.parent"}; !slices.Equal(got, want) {
		t.Errorf("Tables() = %q, want %q", got, want)
	}
}

// A concurrent refresh lets the readers of the view in.
func TestRefreshConcurrently(t *testing.T) {
	run := migrate(t, inTx("REFRESH MATERIALIZED VIEW CONCURRENTLY parent_ids"))

	s := run.Units[0].Statements[0]
	wantLock(t, s, "public.parent_ids ExclusiveLock")
	if got := locks(s); slices.Contains(got, "public.parent_ids AccessExclusiveLock") {
		t.Errorf("locks of %q = %q, want none that blocks reads", s.SQL, got)
	}
}

// A statement works on the rows of a materialized view whether or not it is the
// first to lock it, and a view or index that is only defined reads nothing.
func TestViewRows(t *testing.T) {
	type step struct {
		sql  string
		want []string
	}
	ids, dry := []string{"public.parent_ids"}, []string{"public.dry"}
	both := []string{"public.dry", "public.parent_ids"}
	var units []migration.Unit
	var want [][]string // of all statements
	for _, s := range []step{{"VACUUM FULL dry", dry}, {"VACUUM FULL", both}, {"REINDEX SCHEMA public", both}, {"VACUUM FULL t", nil}} {
		units, want = append(units, outsideTx(s.sql)), append(want, s.want)
	}
	for _, steps := range [][]step{
		// Nothing is read here, because the condition is false.
		{{"SELECT id FROM parent_ids WHERE (SELECT false)", ids}},
		{{"CREATE TABLE made AS SELECT id FROM parent_ids WITH NO DATA", nil}},
		// A refresh indexes the view that it fills, and compares with it if
		// concurrent.
		{{"REFRESH MATERIALIZED VIEW parent_ids", nil}},
		{{"REFRESH MATERIALIZED VIEW CONCURRENTLY parent_ids", nil}},
		{{"DO $$ BEGIN REFRESH MATERIALIZED VIEW parent_ids; END $$", nil}},
		{{"DO $$ BEGIN REFRESH MATERIALIZED VIEW parent_ids; PERFORM count(*) FROM parent_ids; END $$", ids}},
		{
			{"CREATE MATERIALIZED VIEW second AS SELECT id FROM parent_ids", ids},
			{"SELECT count(*) FROM second", nil}, // made by the migration
			{"REFRESH MATERIALIZED VIEW second", ids},
		},
		{
			{"CREATE VIEW ids AS SELECT id FROM parent_ids", nil},
			{"SELECT count(*) FROM ids", ids},
			{"SELECT count(*) FROM parent", nil},
			{"DO $$ BEGIN PERFORM count(*) FROM ids; END $$", ids},
			{"CREATE INDEX ON parent_ids (id)", ids},
			{"REINDEX TABLE parent_ids", ids},
			{"ANALYZE parent_ids", ids},
			{"ANALYZE", both},
			// Postgres skips it here, because dry has no data.
			{"CLUSTER dry USING dry_id", dry},
			{"ALTER MATERIALIZED VIEW parent_ids RENAME TO renamed", nil},
			{"SELECT count(*) FROM renamed", ids},
			{"DROP MATERIALIZED VIEW renamed CASCADE", nil},
		},
	} {
		var statements []string
		for _, s := range steps {
			statements, want = append(statements, s.sql), append(want, s.want)
		}
		units = append(units, inTx(statements...))
	}

	for _, unit := range migrate(t, units...).Units {
		for _, s := range unit.Statements {
			if !slices.Equal(s.ViewRows, want[0]) {
				t.Errorf("ViewRows of %q = %q, want %q", s.SQL, s.ViewRows, want[0])
			}
			want = want[1:]
		}
	}
}

// The scans of parallel workers can show only after the COMMIT, and are not those
// of the next transaction.
func TestViewRowsOfNextUnit(t *testing.T) {
	run := migrate(t,
		inTx("ALTER MATERIALIZED VIEW parent_ids SET (parallel_workers = 2)"),
		// Not the first statement: Postgres reads its counters once per transaction.
		inTx("CREATE TABLE refresh_log (at int)", "REFRESH MATERIALIZED VIEW parent_ids"),
		inTx("ALTER TABLE t ADD c int"),
		inTx("CREATE TABLE other_log (at int)", "REFRESH MATERIALIZED VIEW parent_ids"),
		outsideTx("VACUUM t"),
	)

	for _, unit := range run.Units {
		for _, s := range unit.Statements {
			if len(s.ViewRows) != 0 {
				t.Errorf("ViewRows of %q = %q, want none", s.SQL, s.ViewRows)
			}
		}
	}
}

// Only a view that has had no data since before the migration can have some in
// production.
func TestUnfilledViews(t *testing.T) {
	const create = "CREATE MATERIALIZED VIEW made AS SELECT id FROM parent WITH NO DATA"
	alone := func(sql string) migration.Unit {
		return migration.Unit{Statements: []string{sql}, Tx: true, Alone: true}
	}
	tests := []struct {
		units []migration.Unit
		want  []string
	}{
		{[]migration.Unit{alone("SELECT * FROM dry")}, []string{"dry"}},
		{[]migration.Unit{inTx("ALTER MATERIALIZED VIEW dry RENAME TO wet", "REINDEX TABLE wet", "SELECT * FROM wet")}, []string{"wet"}},
		{[]migration.Unit{inTx(create, "SELECT * FROM made")}, []string{"dry"}},
		{[]migration.Unit{inTx("REFRESH MATERIALIZED VIEW dry WITH NO DATA"), alone("SELECT * FROM dry")}, nil},
		{[]migration.Unit{inTx("DROP MATERIALIZED VIEW dry", "CREATE MATERIALIZED VIEW dry AS SELECT 1 WITH NO DATA", "SELECT * FROM dry")}, nil},
		{[]migration.Unit{inTx("REFRESH MATERIALIZED VIEW parent_ids WITH NO DATA", "SELECT * FROM parent_ids")}, []string{"dry"}},
	}
	for _, tt := range tests {
		_, err := Migrate(context.Background(), newDB(t), tt.units)

		var failed *MigrationError
		if !errors.As(err, &failed) {
			t.Fatalf("%+v: error = %v, want a *MigrationError", tt.units, err)
		}
		last := tt.units[len(tt.units)-1]
		if !slices.Equal(failed.Unfilled, tt.want) || failed.Alone != last.Alone {
			t.Errorf("%+v: Unfilled = %q, Alone = %t; want %q, %t", tt.units, failed.Unfilled, failed.Alone, tt.want, last.Alone)
		}
	}
}

func TestConcurrently(t *testing.T) {
	run := migrate(t, outsideTx("CREATE INDEX CONCURRENTLY i ON t(v)"))

	s := run.Units[0].Statements[0]
	wantLocks(t, s, "public.t ShareUpdateExclusiveLock")
	if run.Units[0].Tx || s.Duration <= 0 {
		t.Errorf("unit = %+v, want a duration and no Tx", run.Units[0])
	}
	if len(s.Locks) == 1 && s.Locks[0].Held <= 0 {
		t.Errorf("Held = %v, want more than 0", s.Locks[0].Held)
	}
}

func TestRewriteOutsideTransaction(t *testing.T) {
	run := migrate(t, outsideTx("VACUUM FULL t"))

	s := run.Units[0].Statements[0]
	wantLock(t, s, "public.t AccessExclusiveLock")
	if !slices.Equal(s.Rewritten, []string{"public.t"}) {
		t.Errorf("Rewritten = %q, want public.t", s.Rewritten)
	}
}

func TestUpdate(t *testing.T) {
	run := migrate(t, inTx("UPDATE t SET v = 'x'"))

	wantLocks(t, run.Units[0].Statements[0], "public.t RowExclusiveLock", "public.t RowLocks")
}

func TestRowLocks(t *testing.T) {
	run := migrate(t,
		inTx(
			"UPDATE t SET v = 'x' WHERE id < 0",
			"INSERT INTO other VALUES (2)",
			"DELETE FROM t WHERE id = 1",
			"UPDATE t SET v = 'x' WHERE id = 2",
		),
		inTx("MERGE INTO t USING (VALUES (3)) s(id) ON t.id = s.id WHEN MATCHED THEN UPDATE SET v = 'x'"),
	)

	s := run.Units[0].Statements
	wantLocks(t, s[0], "public.t RowExclusiveLock")
	wantLocks(t, s[1], "public.other RowExclusiveLock")
	// Only t had rows changed: other was only inserted into.
	wantLocks(t, s[2], "public.t RowLocks")
	wantLocks(t, s[3])
	wantLock(t, run.Units[1].Statements[0], "public.t RowLocks")
}

// rowLocks lists the tables that got RowLocks in s.
func rowLocks(s Statement) []string {
	var tables []string
	for _, l := range s.Locks {
		if l.Mode == RowLocks {
			tables = append(tables, l.Table)
		}
	}
	return tables
}

func TestRowLocksWhateverTheStatement(t *testing.T) {
	for name, test := range map[string]struct {
		sql  string
		want []string
	}{
		"DO block":            {"DO $$ BEGIN UPDATE t SET v = 'x'; END $$", []string{"public.t"}},
		"data-modifying CTE":  {"WITH u AS (UPDATE t SET v = 'x' RETURNING id) SELECT count(*) FROM u", []string{"public.t"}},
		"upsert that updates": {"INSERT INTO t VALUES (1, 'x') ON CONFLICT (id) DO UPDATE SET v = 'x'", []string{"public.t"}},
		"upsert that inserts": {"INSERT INTO t VALUES (0, 'x') ON CONFLICT (id) DO UPDATE SET v = 'x'", nil},
		"plain insert":        {"INSERT INTO t VALUES (0, 'x')", nil},
		"cascading delete":    {"DELETE FROM parent", []string{"public.child", "public.parent"}},
	} {
		t.Run(name, func(t *testing.T) {
			run := migrate(t, inTx(test.sql))

			if got := rowLocks(run.Units[0].Statements[0]); !slices.Equal(got, test.want) {
				t.Errorf("RowLocks on %q, want %q", got, test.want)
			}
		})
	}
}

// Postgres may still count the rows that an earlier transaction of the same
// connection changed. It does so for about a second, so the first one is small.
func TestRowLocksPerTransaction(t *testing.T) {
	run := migrate(t,
		inTx("UPDATE t SET v = 'x' WHERE id = 2"),
		inTx("INSERT INTO t VALUES (0, 'x')"),
		inTx("UPDATE t SET v = 'y' WHERE id = 1"),
	)

	for i, want := range [][]string{{"public.t"}, nil, {"public.t"}} {
		if got := rowLocks(run.Units[i].Statements[0]); !slices.Equal(got, want) {
			t.Errorf("RowLocks of transaction %d on %q, want %q", i+1, got, want)
		}
	}
}

// Postgres refuses SET TRANSACTION ISOLATION LEVEL after a query, so nothing
// may be read before it.
func TestSetTransactionFirst(t *testing.T) {
	run := migrate(t, inTx("SET TRANSACTION ISOLATION LEVEL SERIALIZABLE", "UPDATE t SET v = 'x'"))

	if got := rowLocks(run.Units[0].Statements[1]); !slices.Equal(got, []string{"public.t"}) {
		t.Errorf("RowLocks on %q, want public.t", got)
	}
}

// SET takes no snapshot, so SET TRANSACTION may still follow it.
func TestSetTransactionAfterSet(t *testing.T) {
	run := migrate(t, inTx(
		"SET lock_timeout = '5s'",
		"SET TRANSACTION ISOLATION LEVEL SERIALIZABLE",
		"UPDATE t SET v = 'x'",
	))

	s := run.Units[0].Statements
	if len(s) != 3 {
		t.Fatalf("statements = %d, want 3", len(s))
	}
	if got := rowLocks(s[2]); !slices.Equal(got, []string{"public.t"}) {
		t.Errorf("RowLocks on %q, want public.t", got)
	}
}

func TestSessionSettingsPersist(t *testing.T) {
	run := migrate(t,
		inTx("CREATE SCHEMA s", "SET search_path = s, public"),
		inTx("CREATE TABLE made (id int)"),
		outsideTx("CREATE INDEX CONCURRENTLY i ON made(id)"),
		inTx("ALTER TABLE t ADD c int"),
	)

	wantLocks(t, run.Units[3].Statements[0], "public.t AccessExclusiveLock")
}

// A trailing comment must not swallow anything sent with the statement.
func TestTrailingComment(t *testing.T) {
	run := migrate(t, inTx("ALTER TABLE t ADD c int -- why"))

	wantLocks(t, run.Units[0].Statements[0], "public.t AccessExclusiveLock")
}

func TestDurationIncludesCommit(t *testing.T) {
	const setup = `CREATE FUNCTION slow() RETURNS trigger LANGUAGE plpgsql AS
		'BEGIN PERFORM pg_sleep(0.3); RETURN NULL; END'`
	const trigger = `CREATE CONSTRAINT TRIGGER slow AFTER INSERT ON other
		DEFERRABLE INITIALLY DEFERRED FOR EACH ROW EXECUTE FUNCTION slow()`

	run := migrate(t, inTx(setup, trigger), inTx("INSERT INTO other VALUES (2)", "SELECT 1"))

	s := run.Units[1].Statements
	if s[0].Duration >= 300*time.Millisecond || s[1].Duration < 300*time.Millisecond {
		t.Errorf("durations = %v and %v, want the commit counted in the last one", s[0].Duration, s[1].Duration)
	}
}

func wantMigrationError(t *testing.T, err error, sql, code string) {
	t.Helper()
	var failed *MigrationError
	if !errors.As(err, &failed) {
		t.Fatalf("error = %v, want a *MigrationError", err)
	}
	if failed.SQL != sql {
		t.Errorf("SQL = %q, want %q", failed.SQL, sql)
	}
	var pgErr *pgconn.PgError
	if !errors.As(err, &pgErr) || pgErr.Code != code {
		t.Errorf("error = %v, want SQLSTATE %s", err, code)
	}
}

func TestFailure(t *testing.T) {
	_, err := Migrate(context.Background(), newDB(t), []migration.Unit{inTx("ALTER TABLE nope ADD c int")})

	wantMigrationError(t, err, "ALTER TABLE nope ADD c int", "42P01")
}

func TestFailureOutsideTransaction(t *testing.T) {
	const sql = "CREATE INDEX CONCURRENTLY i ON nope(v)"

	_, err := Migrate(context.Background(), newDB(t), []migration.Unit{outsideTx(sql)})

	wantMigrationError(t, err, sql, "42P01")
}

func TestCommitFails(t *testing.T) {
	_, err := Migrate(context.Background(), newDB(t), []migration.Unit{inTx("INSERT INTO other VALUES (1)")})

	wantMigrationError(t, err, "COMMIT", "23505")
}

func wantPlainError(t *testing.T, err error) {
	t.Helper()
	var failed *MigrationError
	if err == nil || errors.As(err, &failed) {
		t.Fatalf("error = %v, want an error that is not a *MigrationError", err)
	}
}

func TestCancelledContext(t *testing.T) {
	for name, unit := range map[string]migration.Unit{
		"in a transaction":    inTx("SELECT pg_sleep(30)"),
		"outside transaction": outsideTx("SELECT pg_sleep(30)"),
	} {
		t.Run(name, func(t *testing.T) {
			dsn := newDB(t)
			ctx, cancel := context.WithTimeout(context.Background(), time.Second)
			defer cancel()

			_, err := Migrate(ctx, dsn, []migration.Unit{unit})

			wantPlainError(t, err)
			if !errors.Is(err, context.DeadlineExceeded) {
				t.Errorf("error = %v, want context.DeadlineExceeded", err)
			}
		})
	}
}

func TestLostConnection(t *testing.T) {
	_, err := Migrate(context.Background(), newDB(t),
		[]migration.Unit{inTx("SELECT pg_terminate_backend(pg_backend_pid())")})

	wantPlainError(t, err)
}

func TestSamplerFailure(t *testing.T) {
	const killOthers = `DO $$ BEGIN
		PERFORM pg_terminate_backend(pid) FROM pg_stat_activity
			WHERE datname = current_database() AND pid <> pg_backend_pid();
		PERFORM pg_sleep(0.5);
	END $$`

	_, err := Migrate(context.Background(), newDB(t), []migration.Unit{outsideTx(killOthers)})

	wantPlainError(t, err)
	if !strings.Contains(err.Error(), "sample locks") {
		t.Errorf("error = %v, want it to come from the sampler", err)
	}
}

func TestConnectionsClosed(t *testing.T) {
	ctx := context.Background()
	for name, sql := range map[string]string{"success": "SELECT 1", "failure": "SELECT nope"} {
		t.Run(name, func(t *testing.T) {
			dsn := newDB(t)
			_, _ = Migrate(ctx, dsn, []migration.Unit{inTx(sql)})

			conn, err := pgx.Connect(ctx, dsn)
			if err != nil {
				t.Fatal(err)
			}
			defer conn.Close(ctx)
			const others = `SELECT count(*) FROM pg_stat_activity
				WHERE datname = current_database() AND pid <> pg_backend_pid()`
			// The server removes a backend shortly after its client leaves.
			var n int
			for deadline := time.Now().Add(5 * time.Second); ; time.Sleep(20 * time.Millisecond) {
				if err := conn.QueryRow(ctx, others).Scan(&n); err != nil {
					t.Fatal(err)
				}
				if n == 0 || time.Now().After(deadline) {
					break
				}
			}
			if n != 0 {
				t.Errorf("%d connections are still open", n)
			}
		})
	}
}

// pgx closes a connection whose query was cancelled in the background.
func TestCloseAfterCancel(t *testing.T) {
	conn, err := connect(context.Background(), newDB(t))
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 500*time.Millisecond)
	defer cancel()
	if _, err := conn.PgConn().Exec(ctx, "SELECT pg_sleep(30)").ReadAll(); err == nil {
		t.Fatal("the query was not cancelled")
	}

	closeConn(conn)

	select {
	case <-conn.PgConn().CleanupDone():
	default:
		t.Error("closeConn returned before the connection was closed")
	}
}

func TestErrorClasses(t *testing.T) {
	for code, byMigration := range map[string]bool{
		"42P01": true, "23505": true, "55P03": true, "57014": true,
		"53100": false, "58030": false, "XX000": false, "57P01": false, "57P02": false, "57P03": false,
	} {
		err := statementError(context.Background(), "SELECT 1", &pgconn.PgError{Code: code})
		var failed *MigrationError
		if got := errors.As(err, &failed); got != byMigration {
			t.Errorf("SQLSTATE %s: MigrationError = %v, want %v", code, got, byMigration)
		}
	}
}

// Each statement is credited with the rows that it changed, whatever it looks
// like, inside a transaction and outside.
func TestChangedRowsPerStatement(t *testing.T) {
	statements := []struct {
		sql  string
		want int64
	}{
		{"UPDATE t SET v = 'a' WHERE id <= 40", 40},
		{"UPDATE t SET v = 'b' WHERE id <= 30", 30},
		{"WITH gone AS (DELETE FROM t WHERE id <= 20 RETURNING id) SELECT count(*) FROM gone", 20},
		// Longer than the second after which Postgres moves its counters.
		{"DO $$ BEGIN UPDATE t SET v = 'c' WHERE id BETWEEN 101 AND 110; PERFORM pg_sleep(1.2); END $$", 10},
		{"SELECT 1", 0},
		{"UPDATE t SET v = 'd' WHERE id = 500", 1},
	}
	var sql []string
	var apart []migration.Unit
	for _, s := range statements {
		sql = append(sql, s.sql)
		apart = append(apart, outsideTx(s.sql))
	}
	together := migration.Unit{}
	together.Statements = sql
	for name, units := range map[string][]migration.Unit{
		"in one transaction": {inTx(sql...)},
		"outside":            {together},
		"each on its own":    apart,
	} {
		t.Run(name, func(t *testing.T) {
			var got []Statement
			for _, u := range migrate(t, units...).Units {
				got = append(got, u.Statements...)
			}
			for i, s := range got {
				if s.Changed["public.t"] != statements[i].want {
					t.Errorf("Changed of %q = %v, want %d of public.t", s.SQL, s.Changed, statements[i].want)
				}
			}
		})
	}
}

// The targets are the tables that the names of the statement meant when it ran.
func TestTargets(t *testing.T) {
	run := migrate(t, inTx(
		"ALTER TABLE t RENAME TO renamed",
		"DELETE FROM renamed WHERE false",
		"CREATE VIEW v AS SELECT * FROM parent",
		"UPDATE v SET id = id",
		"CREATE TABLE made (id int)",
		"DELETE FROM made",
		"UPDATE parents SET id = id",
	))

	var got [][][]string
	for _, s := range run.Units[0].Statements {
		got = append(got, s.Targets)
	}
	want := [][][]string{nil, {{"public.t"}}, nil, {{"public.parent"}}, nil, nil, {{"public.parent"}}}
	if fmt.Sprint(got) != fmt.Sprint(want) {
		t.Errorf("Targets = %v, want %v", got, want)
	}
}
