//go:build integration

package load

import (
	"context"
	"fmt"
	"log"
	"os"
	"slices"
	"sync/atomic"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"

	"github.com/LucaFlorinMihai/migcheck/internal/migration"
	"github.com/LucaFlorinMihai/migcheck/internal/observe"
	"github.com/LucaFlorinMihai/migcheck/internal/pg"
)

const (
	template = "base"
	rows     = 10_000
)

const schema = `
CREATE TABLE orders (id int PRIMARY KEY, note text, seeded bigint NOT NULL DEFAULT txid_current());
INSERT INTO orders (id, note) SELECT g, 'n' FROM generate_series(1, 10000) g;
CREATE SCHEMA "Audit Log";
CREATE TABLE "Audit Log"."My Events" (
	"Shop Id" int, "No""te" text,
	"Id" int GENERATED ALWAYS AS IDENTITY,
	"Twice" int GENERATED ALWAYS AS ("Shop Id" * 2) STORED,
	"The Value" text,
	PRIMARY KEY ("Shop Id", "No""te"));
INSERT INTO "Audit Log"."My Events" ("Shop Id", "No""te", "The Value")
	SELECT g % 7, 'it''s \ ' || g, 'v' FROM generate_series(1, 3000) g;
CREATE TABLE keys_only (a int, b int, PRIMARY KEY (a, b));
INSERT INTO keys_only VALUES (1, 2);
CREATE TABLE heap (id int);
INSERT INTO heap VALUES (1);
CREATE TABLE empty_keyed (id int PRIMARY KEY);
CREATE TABLE empty_heap (id int);
`

const events = "Audit Log.My Events"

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

// newDB returns the DSN of a fresh copy of the template and a connection to it.
func newDB(t *testing.T) (string, *pgx.Conn) {
	t.Helper()
	ctx := context.Background()
	name := fmt.Sprintf("test%d", databases.Add(1))
	if err := server.CreateDB(ctx, name, template); err != nil {
		t.Fatal(err)
	}
	conn, err := pgx.Connect(ctx, server.DSN(name))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		_ = conn.Close(ctx)
		if err := server.DropDB(ctx, name); err != nil {
			t.Error(err)
		}
	})
	return server.DSN(name), conn
}

func start(t *testing.T, ctx context.Context, dsn string, tables ...string) *Traffic {
	t.Helper()
	traffic, err := Start(ctx, dsn, tables)
	if err != nil {
		t.Fatalf("Start: %v", err)
	}
	return traffic
}

func exec(t *testing.T, conn *pgx.Conn, sql string) {
	t.Helper()
	if _, err := conn.Exec(context.Background(), sql); err != nil {
		t.Fatalf("%s: %v", sql, err)
	}
}

func count(t *testing.T, conn *pgx.Conn, query string) int {
	t.Helper()
	var n int
	if err := conn.QueryRow(context.Background(), query).Scan(&n); err != nil {
		t.Fatalf("%s: %v", query, err)
	}
	return n
}

// others counts the other connections to the database of conn.
const others = `SELECT count(*) FROM pg_stat_activity
	WHERE datname = current_database() AND pid <> pg_backend_pid()`

func wantNoOthers(t *testing.T, conn *pgx.Conn) {
	t.Helper()
	// The server removes a backend shortly after its client leaves.
	var n int
	for deadline := time.Now().Add(5 * time.Second); ; time.Sleep(20 * time.Millisecond) {
		if n = count(t, conn, others); n == 0 || time.Now().After(deadline) {
			break
		}
	}
	if n != 0 {
		t.Errorf("%d connections are still open", n)
	}
}

func TestLockDelaysQueries(t *testing.T) {
	ctx := context.Background()
	dsn, conn := newDB(t)
	traffic := start(t, ctx, dsn, "public.orders")

	tx, err := conn.Begin(ctx)
	if err != nil {
		t.Fatal(err)
	}
	exec(t, conn, "LOCK TABLE orders")
	time.Sleep(time.Second)
	if err := tx.Commit(ctx); err != nil {
		t.Fatal(err)
	}
	stats := traffic.Stop()

	if stats.Delayed == 0 || stats.Failed != 0 {
		t.Errorf("stats = %+v, want delayed queries and no failures", stats)
	}
}

func TestNoLockNoDelay(t *testing.T) {
	dsn, conn := newDB(t)
	traffic := start(t, context.Background(), dsn, "public.orders")

	if n := count(t, conn, others); n != MaxConns {
		t.Errorf("%d connections after Start, want %d", n, MaxConns)
	}
	time.Sleep(2 * time.Second)
	stats := traffic.Stop()

	if stats.Total < Rate || stats.Delayed*100 >= stats.Total || stats.Failed != 0 {
		t.Errorf("stats = %+v, want under 1%% delayed and no failures", stats)
	}
	if got := traffic.Skipped(); len(got) != 0 {
		t.Errorf("Skipped = %q, want none", got)
	}
	wantNoOthers(t, conn)
}

// Every query of every table works, whatever the names and the key are, and the
// writes are spread over the whole table without changing a value.
func TestQueries(t *testing.T) {
	dsn, conn := newDB(t)
	traffic := start(t, context.Background(), dsn, events, "public.keys_only", "public.orders")
	time.Sleep(3 * time.Second)
	stats := traffic.Stop()

	if stats.Total == 0 || stats.Failed != 0 {
		t.Errorf("stats = %+v, want queries and no failures", stats)
	}
	// A row that was updated has a new xmin.
	const updated = "SELECT count(*) FROM orders WHERE xmin::text::bigint <> seeded AND "
	for _, part := range []string{"id <= 2000", "id > 4000 AND id <= 6000", "id > 8000"} {
		if count(t, conn, updated+part) == 0 {
			t.Errorf("no row with %s was updated", part)
		}
	}
	if n := count(t, conn, "SELECT count(*) FROM orders WHERE note IS DISTINCT FROM 'n'"); n != 0 {
		t.Errorf("%d values changed", n)
	}
	const eventsUpdated = `SELECT count(*) FROM "Audit Log"."My Events"
		WHERE xmin <> (SELECT xmin FROM "Audit Log"."My Events" ORDER BY "Id" DESC LIMIT 1)`
	if count(t, conn, eventsUpdated) == 0 {
		t.Error("no row of the table with the composite key was updated")
	}
}

// Two starts on the same data ask for the same keys.
func TestKeys(t *testing.T) {
	dsn, _ := newDB(t)
	var keys [2][]string
	for i := range keys {
		traffic := start(t, context.Background(), dsn, "public.orders")
		for _, key := range traffic.targets[0].keys {
			keys[i] = append(keys[i], fmt.Sprint(key...))
		}
		traffic.Stop()
	}

	if len(keys[0]) != 1000 || !slices.Equal(keys[0], keys[1]) {
		t.Errorf("%d and %d keys, want the same 1000", len(keys[0]), len(keys[1]))
	}
}

func TestTablesWithoutTraffic(t *testing.T) {
	ctx := context.Background()
	dsn, conn := newDB(t)
	traffic := start(t, ctx, dsn, "public.empty_heap", "public.empty_keyed", "public.heap")
	if n := count(t, conn, others); n > 1 {
		t.Errorf("%d connections for no traffic", n)
	}
	time.Sleep(300 * time.Millisecond)
	stats := traffic.Stop()

	if stats != (Stats{}) {
		t.Errorf("stats = %+v, want none", stats)
	}
	if got, want := traffic.Skipped(), []string{"public.heap"}; !slices.Equal(got, want) {
		t.Errorf("Skipped = %q, want %q", got, want)
	}
	wantNoOthers(t, conn)
}

// A literal without a type still fits a key whose type the migration changed.
func TestKeyTypeChanges(t *testing.T) {
	dsn, conn := newDB(t)
	traffic := start(t, context.Background(), dsn, "public.orders")
	exec(t, conn, "ALTER TABLE orders ALTER id TYPE text")
	time.Sleep(500 * time.Millisecond)
	stats := traffic.Stop()

	if stats.Total == 0 || stats.Failed != 0 {
		t.Errorf("stats = %+v, want queries and no failures", stats)
	}
}

func TestFailedQueries(t *testing.T) {
	dsn, conn := newDB(t)
	traffic := start(t, context.Background(), dsn, "public.orders")
	exec(t, conn, "ALTER TABLE orders RENAME TO sales")
	time.Sleep(500 * time.Millisecond)
	stats := traffic.Stop()

	if stats.Failed == 0 {
		t.Errorf("stats = %+v, want failures", stats)
	}
}

func TestStopAfterCancel(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	dsn, conn := newDB(t)
	traffic := start(t, ctx, dsn, "public.orders")
	exec(t, conn, "BEGIN")
	exec(t, conn, "LOCK TABLE orders")
	time.Sleep(500 * time.Millisecond)
	cancel()

	done := make(chan struct{})
	go func() {
		traffic.Stop()
		close(done)
	}()
	select {
	case <-done:
	case <-time.After(30 * time.Second):
		t.Fatal("Stop did not return after the context was cancelled")
	}
	exec(t, conn, "ROLLBACK")
	wantNoOthers(t, conn)
}

func TestStartFails(t *testing.T) {
	dsn, conn := newDB(t)
	exec(t, conn, "REVOKE SELECT ON orders FROM PUBLIC")
	if traffic, err := Start(context.Background(), dsn, []string{"public.missing"}); err == nil {
		traffic.Stop()
		t.Error("Start with a missing table succeeded, want an error")
	}
	wantNoOthers(t, conn)
}

// The rows that the traffic updates must not count as changed by the migration.
// The counts of a connection reach the shared counters about a second late, and
// a transaction keeps the ones that it has read, so the statements run outside.
func TestTrafficChangesAreNotTheMigrations(t *testing.T) {
	for name, statements := range map[string][]string{
		// The sleep makes sure that the counts arrive while there is a statement
		// to credit them to.
		"create index concurrently": {"CREATE INDEX CONCURRENTLY i ON orders (note)", "SELECT pg_sleep(1.5)"},
		"no rows changed":           {"DO $$ BEGIN PERFORM pg_sleep(1.5); UPDATE orders SET note = 'x' WHERE false; END $$"},
	} {
		t.Run(name, func(t *testing.T) {
			ctx := context.Background()
			dsn, _ := newDB(t)
			traffic := start(t, ctx, dsn, "public.orders")
			time.Sleep(1500 * time.Millisecond)
			run, err := observe.Migrate(ctx, dsn, []migration.Unit{{Statements: statements}})
			stats := traffic.Stop()
			if err != nil {
				t.Fatalf("Migrate: %v", err)
			}

			if stats.Total == 0 || stats.Failed != 0 {
				t.Errorf("stats = %+v, want traffic without failures", stats)
			}
			for _, s := range run.Units[0].Statements {
				if len(s.Changed) != 0 {
					t.Errorf("Changed of %q = %v, want none", s.SQL, s.Changed)
				}
				for _, l := range s.Locks {
					if l.Mode == observe.RowLocks {
						t.Errorf("%q has row locks on %s", s.SQL, l.Table)
					}
				}
			}
		})
	}
}

// The column that is written is the first one outside the key that can be set to
// itself. A table without one is only read.
func TestWrittenColumn(t *testing.T) {
	dsn, _ := newDB(t)
	traffic := start(t, context.Background(), dsn, events, "public.keys_only")
	defer traffic.Stop()

	want := []string{`UPDATE "Audit Log"."My Events" SET "The Value" = "The Value" WHERE "Shop Id" = $1 AND "No""te" = $2`, ""}
	got := []string{traffic.targets[0].write, traffic.targets[1].write}
	if !slices.Equal(got, want) {
		t.Errorf("writes = %q, want %q", got, want)
	}
}
