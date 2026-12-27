//go:build integration

package main

import (
	"bytes"
	"context"
	"os"
	"os/exec"
	"slices"
	"strings"
	"testing"
	"time"
)

// runMigration runs "migcheck run" on a migration with the shop schema and seed. The
// options in extra come last, so they can replace those two.
func runMigration(t *testing.T, sql string, extra ...string) (code int, stdout, stderr string) {
	t.Helper()
	var out, errOut bytes.Buffer
	args := append([]string{"run", file(t, "migration.sql", sql), "--schema", shopSchema, "--seed", shopSeed}, extra...)
	code = run(context.Background(), args, &out, &errOut)
	t.Logf("exit code %d\nstdout:\n%s\nstderr:\n%s", code, &out, &errOut)
	return code, out.String(), errOut.String()
}

// runGenerated is runMigration without the seed, so the data is generated from
// the schema.
func runGenerated(t *testing.T, sql string, extra ...string) (code int, stdout, stderr string) {
	t.Helper()
	// An empty --seed is no seed.
	return runMigration(t, sql, append([]string{"--seed", ""}, extra...)...)
}

// wantVerdict checks the exit code and that the report starts with status.
func wantVerdict(t *testing.T, code int, stdout string, wantCode int, status string) {
	t.Helper()
	if code != wantCode || !strings.HasPrefix(stdout, status+" ") {
		t.Errorf("exit code = %d, stdout = %q; want %d and %s", code, stdout, wantCode, status)
	}
}

// wantUnmeasured checks exit code 2, an empty stdout and the parts of stderr.
func wantUnmeasured(t *testing.T, code int, stdout, stderr string, parts ...string) {
	t.Helper()
	if code != 2 || stdout != "" {
		t.Errorf("exit code = %d, stdout = %q; want 2 and nothing", code, stdout)
	}
	for _, part := range parts {
		if !strings.Contains(stderr, part) {
			t.Errorf("stderr = %q, want it to contain %q", stderr, part)
		}
	}
}

// shopWithIndex returns the path of the shop schema with one more index.
func shopWithIndex(t *testing.T) string {
	t.Helper()
	schema, err := os.ReadFile(shopSchema)
	if err != nil {
		t.Fatal(err)
	}
	return file(t, "schema.sql", string(schema)+"CREATE INDEX orders_note_idx ON orders (note);\n")
}

// fixedSeed returns the path of a seed that ignores :rows.
func fixedSeed(t *testing.T) string {
	t.Helper()
	return file(t, "seed.sql", `
		INSERT INTO customers VALUES (1, 'a@example.com');
		INSERT INTO orders VALUES (1, 1, 1, NULL, now());`)
}

func TestOK(t *testing.T) {
	code, stdout, _ := runMigration(t, "ALTER TABLE orders ADD c int")
	wantVerdict(t, code, stdout, 0, "OK")
}

func TestBlocks(t *testing.T) {
	code, stdout, _ := runMigration(t, "ALTER TABLE orders ALTER id TYPE bigint", "--rows", "orders=50000000")
	wantVerdict(t, code, stdout, 1, "BLOCKS")
}

func TestFails(t *testing.T) {
	code, stdout, _ := runMigration(t, "ALTER TABLE nope ADD c int")
	wantVerdict(t, code, stdout, 1, "FAILS")
	for _, part := range []string{"ALTER TABLE nope ADD c int", "42P01"} {
		if !strings.Contains(stdout, part) {
			t.Errorf("stdout = %q, want it to contain %q", stdout, part)
		}
	}
}

// The migration passes on empty tables and is rejected by the rows of the seed.
func TestFailsOnData(t *testing.T) {
	code, stdout, _ := runMigration(t, "ALTER TABLE orders ADD CHECK (amount > 1000000)", "--rows", "orders=100")
	wantVerdict(t, code, stdout, 1, "FAILS")
	if !strings.Contains(stdout, "23514") {
		t.Errorf("stdout = %q, want SQLSTATE 23514", stdout)
	}
}

func TestHintForConcurrently(t *testing.T) {
	const index = "CREATE INDEX CONCURRENTLY orders_created_idx ON orders (created_at);"
	tests := []struct {
		name, sql, tx string
		hint          bool
	}{
		{"single", index, "single", true},
		// The file's own transaction stays, so --tx none would not help.
		{"none", "BEGIN;\n" + index + "\nCOMMIT;", "none", false},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			code, stdout, _ := runMigration(t, tt.sql, "--tx", tt.tx)
			wantVerdict(t, code, stdout, 1, "FAILS")
			if !strings.Contains(stdout, "25001") {
				t.Errorf("stdout = %q, want SQLSTATE 25001", stdout)
			}
			if got := strings.Contains(stdout, "Hint: try --tx none"); got != tt.hint {
				t.Errorf("has the hint = %t, want %t", got, tt.hint)
			}
		})
	}
}

func TestSchemaOwner(t *testing.T) {
	schema := file(t, "schema.sql", "CREATE TABLE orders (id int);\nALTER TABLE orders OWNER TO ghost;")

	code, stdout, stderr := runMigration(t, "SELECT 1", "--schema", schema)

	wantUnmeasured(t, code, stdout, stderr, "ghost", "pg_dump --schema-only --no-owner --no-privileges")
}

func TestUnknownTable(t *testing.T) {
	code, stdout, stderr := runMigration(t, "ALTER TABLE orders ADD c int", "--rows", "ordres=5")
	wantUnmeasured(t, code, stdout, stderr, "public.ordres", "public.customers, public.orders")
}

func TestSeedIgnoresRows(t *testing.T) {
	code, stdout, stderr := runMigration(t, "ALTER TABLE orders ADD c int", "--seed", fixedSeed(t))
	wantUnmeasured(t, code, stdout, stderr, "public.orders", ":rows", "--rows orders=N")
}

// Too few rows to measure growth: this seed once gave OK for a migration that
// blocks for more than a minute.
func TestSeedLoadsTooFewRows(t *testing.T) {
	seed := file(t, "seed.sql", `
		INSERT INTO customers SELECT g, g::text FROM generate_series(1, :rows / 1000) g;
		INSERT INTO orders SELECT g, g % (:rows / 1000) + 1, 1, NULL, now() FROM generate_series(1, :rows) g;`)

	code, stdout, stderr := runMigration(t, "ALTER TABLE customers ALTER id TYPE bigint",
		"--seed", seed, "--rows", "customers=50000000")

	wantUnmeasured(t, code, stdout, stderr, "public.customers", "250 and 1000 rows", ":rows", "--rows customers=N")
}

// A table that the seed leaves empty needs --rows 0, as an empty default
// partition does.
func TestEmptyTable(t *testing.T) {
	schema := file(t, "schema.sql", `
		CREATE TABLE events (id int) PARTITION BY RANGE (id);
		CREATE TABLE events_all PARTITION OF events FOR VALUES FROM (0) TO (100000000);
		CREATE TABLE events_rest PARTITION OF events DEFAULT;`)
	seed := file(t, "seed.sql", "INSERT INTO events SELECT generate_series(1, :rows);")
	args := []string{"--schema", schema, "--seed", seed, "--rows", "events=100", "--rows", "events_all=100"}

	code, stdout, stderr := runMigration(t, "ALTER TABLE events ADD c int", args...)
	wantUnmeasured(t, code, stdout, stderr, "public.events_rest", "--rows events_rest=0", "empty in production")

	code, stdout, _ = runMigration(t, "ALTER TABLE events ADD c int", append(args, "--rows", "events_rest=0")...)
	wantVerdict(t, code, stdout, 0, "OK")
}

// DROP INDEX CONCURRENTLY removes the name that leads to the table, so the table
// must be found before the trial run.
func TestDroppedIndexTouchesItsTable(t *testing.T) {
	code, stdout, stderr := runMigration(t, "DROP INDEX CONCURRENTLY orders_note_idx",
		"--schema", shopWithIndex(t), "--seed", fixedSeed(t), "--tx", "none")
	wantUnmeasured(t, code, stdout, stderr, "public.orders", "--rows orders=N")
}

func TestNoTouchedTables(t *testing.T) {
	code, stdout, _ := runMigration(t, "CREATE TABLE audit (id int)", "--seed", file(t, "seed.sql", "SELECT :rows;"))
	wantVerdict(t, code, stdout, 0, "OK")
}

func TestOKWithoutSeed(t *testing.T) {
	code, stdout, _ := runGenerated(t, "ALTER TABLE orders ADD c int")
	wantVerdict(t, code, stdout, 0, "OK")
}

func TestBlocksWithoutSeed(t *testing.T) {
	code, stdout, _ := runGenerated(t, "ALTER TABLE orders ALTER id TYPE bigint", "--rows", "orders=50000000")
	wantVerdict(t, code, stdout, 1, "BLOCKS")
}

func TestNoTouchedTablesWithoutSeed(t *testing.T) {
	code, stdout, _ := runGenerated(t, "CREATE TABLE audit (id int)")
	wantVerdict(t, code, stdout, 0, "OK")
}

// The migration passes on empty tables and is rejected by the generated rows,
// which says nothing about the rows in production.
func TestSyntheticDataMismatch(t *testing.T) {
	tests := []struct{ name, sql, code string }{
		{"constraint", "ALTER TABLE orders ADD CHECK (amount > 1000000)", "23514"},
		{"data exception", "ALTER TABLE orders ALTER note TYPE int USING note::int", "22P02"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			code, stdout, stderr := runGenerated(t, tt.sql, "--rows", "orders=100", "--rows", "customers=100")
			wantUnmeasured(t, code, stdout, stderr, tt.code, "generated data", "--seed")
		})
	}
}

// The trial run is on empty tables, so no data of ours is to blame.
func TestFailsOnEmptyTablesWithoutSeed(t *testing.T) {
	code, stdout, _ := runGenerated(t, "INSERT INTO customers VALUES (1, NULL)")
	wantVerdict(t, code, stdout, 1, "FAILS")
	if !strings.Contains(stdout, "23502") {
		t.Errorf("stdout = %q, want SQLSTATE 23502", stdout)
	}
}

// customers is filled because orders refers to it, at its own size, and the
// migration does not have to touch it.
func TestParentSizeWithoutSeed(t *testing.T) {
	code, stdout, _ := runGenerated(t, "ALTER TABLE orders ADD c int", "--rows", "orders=1000", "--rows", "customers=3")
	wantVerdict(t, code, stdout, 0, "OK")

	code, stdout, stderr := runGenerated(t, "ALTER TABLE orders ADD c int", "--rows", "customers=0")
	wantUnmeasured(t, code, stdout, stderr, "public.orders", "public.customers", "--seed")
}

func TestUnsupportedWithoutSeed(t *testing.T) {
	schema := file(t, "schema.sql", `
		CREATE TYPE mood AS ENUM ('happy');
		CREATE TABLE people (id int, m mood);
		CREATE TABLE other (id int);`)

	code, stdout, stderr := runGenerated(t, "ALTER TABLE people ADD c int", "--schema", schema)
	wantUnmeasured(t, code, stdout, stderr, "public.people", "column m", "--seed")

	// Only a table that would be filled matters.
	code, stdout, _ = runGenerated(t, "ALTER TABLE other ADD c int", "--schema", schema, "--rows", "other=100")
	wantVerdict(t, code, stdout, 0, "OK")
}

// cancelOn cancels a little after the progress mentions mark.
type cancelOn struct {
	bytes.Buffer
	mark   string
	cancel context.CancelFunc
}

func (w *cancelOn) Write(p []byte) (int, error) {
	if bytes.Contains(p, []byte(w.mark)) {
		time.AfterFunc(2*time.Second, w.cancel)
	}
	return w.Buffer.Write(p)
}

func containers(t *testing.T) []string {
	t.Helper()
	out, err := exec.Command("docker", "ps", "-a", "-q", "--filter", "label=migcheck=1").Output()
	if err != nil {
		t.Fatalf("docker ps: %v", err)
	}
	return strings.Fields(string(out))
}

func TestCancel(t *testing.T) {
	before := containers(t)
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	// The seed would run far longer than the test allows.
	seed := file(t, "seed.sql", "SELECT pg_sleep(300);")
	args := []string{"run", file(t, "m.sql", "ALTER TABLE orders ADD c int"), "--schema", shopSchema, "--seed", seed}
	var stdout bytes.Buffer
	stderr := &cancelOn{mark: "seeding", cancel: cancel}

	start := time.Now()
	code := run(ctx, args, &stdout, stderr)

	wantUnmeasured(t, code, stdout.String(), stderr.String(), "migcheck: interrupted")
	if elapsed := time.Since(start); elapsed > 2*time.Minute {
		t.Errorf("run took %s after being cancelled", elapsed)
	}
	for _, id := range containers(t) {
		if !slices.Contains(before, id) {
			t.Errorf("container %s was left behind", id)
		}
	}
}
