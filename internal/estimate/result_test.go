package estimate

import (
	"slices"
	"strings"
	"testing"
	"time"

	"migcheck/internal/observe"
)

const (
	orders    = "public.orders"
	customers = "public.customers"
)

var big = SampleSizes(50_000_000, 1_000_000)

func lock(table, mode string) observe.Lock { return observe.Lock{Table: table, Mode: mode} }

func stmt(sql string, duration time.Duration, locks ...observe.Lock) observe.Statement {
	return observe.Statement{SQL: sql, Duration: duration, Locks: locks}
}

// runs returns three identical runs of one unit.
func runs(tx bool, statements ...observe.Statement) []observe.Run {
	run := observe.Run{Units: []observe.Unit{{Tx: tx, Statements: statements}}}
	return []observe.Run{run, run, run}
}

func evaluate(small, large []observe.Run, sizes map[string]Sizes) Result {
	return Evaluate(Input{Migration: "m.sql", Small: small, Large: large, Sizes: sizes, MaxBlock: time.Second})
}

func TestLockHeldUntilCommit(t *testing.T) {
	migration := func(index time.Duration) []observe.Run {
		return runs(true,
			stmt("ALTER TABLE orders ADD COLUMN c int", time.Millisecond, lock(orders, "AccessExclusiveLock")),
			stmt("CREATE INDEX ON orders (c)", index, lock(orders, "ShareLock")))
	}
	r := evaluate(migration(400*time.Millisecond), migration(1600*time.Millisecond), map[string]Sizes{orders: big})

	got := r.Statements[0].Locks[0]
	if got.Estimate <= 79*time.Second {
		t.Errorf("first lock estimate = %v, want more than 79s", got.Estimate)
	}
	if !got.BlocksReads || !got.BlocksWrites {
		t.Errorf("first lock = %+v, want it to block reads and writes", got)
	}
	index := r.Statements[1].Locks[0]
	if index.BlocksReads || !index.BlocksWrites {
		t.Errorf("index lock = %+v, want it to block writes only", index)
	}
	if r.Status != StatusBlocks {
		t.Errorf("Status = %s, want BLOCKS", r.Status)
	}
	if r.Migration != "m.sql" || r.MaxBlock != time.Second || len(r.Warnings) != 0 {
		t.Errorf("result = %+v", r)
	}
}

func TestHarmlessLock(t *testing.T) {
	l := observe.Lock{Table: orders, Mode: "ShareUpdateExclusiveLock", Held: time.Minute}
	m := runs(false, stmt("CREATE INDEX CONCURRENTLY ON orders (c)", time.Minute, l))
	r := evaluate(m, m, map[string]Sizes{orders: big})

	if r.Status != StatusOK {
		t.Errorf("Status = %s, want OK", r.Status)
	}
	s := r.Statements[0]
	if !s.Sampled || s.Locks[0].Estimate != time.Minute {
		t.Errorf("statement = %+v, want a sampled lock held 1m", s)
	}
}

func TestRowLocks(t *testing.T) {
	m := runs(true, stmt("UPDATE orders SET c = 1", 5*time.Second, lock(orders, observe.RowLocks)))
	r := evaluate(m, m, map[string]Sizes{orders: big})

	got := r.Statements[0].Locks[0]
	if !got.BlocksWrites || got.BlocksReads || got.Estimate != 5*time.Second {
		t.Errorf("lock = %+v, want writes blocked for 5s", got)
	}
	if r.Status != StatusBlocks {
		t.Errorf("Status = %s, want BLOCKS", r.Status)
	}
}

func TestAlreadyLockedTable(t *testing.T) {
	migration := func(alter time.Duration) []observe.Run {
		return runs(true,
			stmt("ALTER TABLE orders ADD c int", time.Millisecond, lock(orders, "AccessExclusiveLock")),
			stmt("ALTER TABLE orders ALTER id TYPE bigint", alter))
	}
	r := evaluate(migration(400*time.Millisecond), migration(1600*time.Millisecond), map[string]Sizes{orders: big})

	if r.Status != StatusBlocks {
		t.Errorf("Status = %s, want BLOCKS", r.Status)
	}
	s := r.Statements[1]
	if s.SizeTable != orders || s.Sizes != big || s.Estimate != 80*time.Second || !s.Grows {
		t.Errorf("second statement = %+v, want 80s scaled by orders", s)
	}
	if s.Small != 400*time.Millisecond || s.Large != 1600*time.Millisecond || s.Sampled {
		t.Errorf("second statement = %+v, want medians 400ms and 1.6s", s)
	}
}

func TestSmallTableKeepsItsOwnSize(t *testing.T) {
	sizes := map[string]Sizes{orders: big, customers: SampleSizes(200_000, 1_000_000)}
	migration := func(index time.Duration) []observe.Run {
		return runs(true,
			stmt("SELECT 1 FROM orders LIMIT 1", time.Millisecond, lock(orders, "AccessShareLock")),
			stmt("CREATE INDEX ON customers (email)", index, lock(customers, "ShareLock")))
	}
	r := evaluate(migration(50*time.Millisecond), migration(200*time.Millisecond), sizes)

	s := r.Statements[1]
	if s.SizeTable != customers || s.Estimate != 200*time.Millisecond {
		t.Errorf("index = %+v, want 200ms scaled by customers", s)
	}
}

func TestOpaqueStatement(t *testing.T) {
	sizes := map[string]Sizes{orders: big, customers: SampleSizes(200_000, 1_000_000)}
	migration := func(do time.Duration) []observe.Run {
		return runs(true,
			stmt("ALTER TABLE orders ADD c int", time.Millisecond, lock(orders, "AccessExclusiveLock")),
			stmt("DO $$ BEGIN PERFORM 1; END $$", do, lock(customers, "AccessShareLock")))
	}
	r := evaluate(migration(400*time.Millisecond), migration(1600*time.Millisecond), sizes)

	s := r.Statements[1]
	if s.SizeTable != orders || s.Estimate != 80*time.Second {
		t.Errorf("DO = %+v, want 80s scaled by orders", s)
	}
}

func TestStatementWithoutTableIsConstant(t *testing.T) {
	small := runs(true, stmt("CREATE TYPE mood AS ENUM ('ok')", 30*time.Millisecond))
	large := runs(true, stmt("CREATE TYPE mood AS ENUM ('ok')", 20*time.Millisecond))
	r := evaluate(small, large, map[string]Sizes{orders: big})

	s := r.Statements[0]
	if s.SizeTable != "" || s.Sizes != (Sizes{}) || s.Estimate != 30*time.Millisecond || s.Grows {
		t.Errorf("statement = %+v, want a constant 30ms", s)
	}
}

func TestTableWithoutSizeIsReported(t *testing.T) {
	m := runs(true, stmt("ALTER TABLE orders ADD c int", time.Millisecond, lock(orders, "AccessExclusiveLock")))
	r := evaluate(m, m, nil)

	if len(r.Warnings) != 1 || !strings.Contains(r.Warnings[0], orders) {
		t.Errorf("Warnings = %q, want one naming %s", r.Warnings, orders)
	}
}

func TestLocksAreUnitedAcrossRuns(t *testing.T) {
	const sql = "DROP INDEX CONCURRENTLY orders_c_idx"
	held := func(mode string, d time.Duration) observe.Lock {
		return observe.Lock{Table: orders, Mode: mode, Held: d}
	}
	run := func(rewritten []string, locks ...observe.Lock) observe.Run {
		s := stmt(sql, time.Millisecond, locks...)
		s.Rewritten = rewritten
		return observe.Run{Units: []observe.Unit{{Statements: []observe.Statement{s}}}}
	}
	// The exclusive lock was caught by one large run only, so it is not scaled.
	small := []observe.Run{run(nil, held("ShareUpdateExclusiveLock", 400*time.Millisecond))}
	large := []observe.Run{
		run(nil, held("ShareUpdateExclusiveLock", 1600*time.Millisecond)),
		run([]string{orders}, held("AccessExclusiveLock", 2*time.Second), held("ShareUpdateExclusiveLock", 1600*time.Millisecond)),
	}
	r := evaluate(small, large, map[string]Sizes{orders: big})

	want := []LockReport{
		{Table: orders, Mode: "AccessExclusiveLock", BlocksReads: true, BlocksWrites: true, Estimate: 2 * time.Second},
		{Table: orders, Mode: "ShareUpdateExclusiveLock", Estimate: 80 * time.Second},
	}
	s := r.Statements[0]
	if !slices.Equal(s.Locks, want) {
		t.Errorf("Locks = %+v, want %+v", s.Locks, want)
	}
	if !slices.Equal(s.Rewritten, []string{orders}) {
		t.Errorf("Rewritten = %q", s.Rewritten)
	}
}

func TestIndexOnlyStatement(t *testing.T) {
	migration := func(reindex time.Duration) []observe.Run {
		return runs(true,
			stmt("CREATE INDEX i ON orders (note)", time.Millisecond, lock(orders, "ShareLock")),
			stmt("REINDEX INDEX orders_pkey", reindex))
	}
	r := evaluate(migration(400*time.Millisecond), migration(1600*time.Millisecond), map[string]Sizes{orders: big})

	s := r.Statements[1]
	if s.SizeTable != orders || s.Estimate != 80*time.Second {
		t.Errorf("REINDEX = %+v, want 80s scaled by orders", s)
	}
}

// wantScaledByOrders checks the last statement of a migration that fills or
// reads a table it created, which observe does not track, after reading orders.
func wantScaledByOrders(t *testing.T, r Result, estimate time.Duration) {
	t.Helper()
	s := r.Statements[len(r.Statements)-1]
	if s.SizeTable != orders || s.Estimate != estimate {
		t.Errorf("statement = %+v, want %v scaled by orders", s, estimate)
	}
	if r.Status != StatusBlocks {
		t.Errorf("Status = %s, want BLOCKS", r.Status)
	}
}

var ordersAndCustomers = map[string]Sizes{orders: big, customers: SampleSizes(200_000, 1_000_000)}

// copyThenReference returns the statements that copy orders into a new table and
// add a foreign key from it to customers, the second one taking d.
func copyThenReference(d time.Duration) (create, alter observe.Statement) {
	return stmt("CREATE TABLE orders_new AS SELECT * FROM public.orders", time.Millisecond, lock(orders, "AccessShareLock")),
		stmt("ALTER TABLE orders_new ADD FOREIGN KEY (customer_id) REFERENCES customers", d, lock(customers, "ShareRowExclusiveLock"))
}

func TestCreatedTableWithForeignKey(t *testing.T) {
	migration := func(d time.Duration) []observe.Run {
		create, alter := copyThenReference(d)
		return runs(true, create, alter)
	}
	r := evaluate(migration(50*time.Millisecond), migration(200*time.Millisecond), ordersAndCustomers)

	wantScaledByOrders(t, r, 10*time.Second)
}

func TestCreatedTableInEarlierTransaction(t *testing.T) {
	migration := func(d time.Duration) []observe.Run {
		create, alter := copyThenReference(d)
		run := observe.Run{Units: []observe.Unit{
			{Tx: true, Statements: []observe.Statement{create}},
			{Tx: true, Statements: []observe.Statement{alter}},
		}}
		return []observe.Run{run, run, run}
	}
	r := evaluate(migration(50*time.Millisecond), migration(200*time.Millisecond), ordersAndCustomers)

	wantScaledByOrders(t, r, 10*time.Second)
}

func TestUpdateFromTemporaryTable(t *testing.T) {
	migration := func(d time.Duration) []observe.Run {
		return runs(true,
			stmt("CREATE TEMP TABLE totals AS SELECT customer_id, sum(amount) AS total FROM orders GROUP BY 1",
				time.Millisecond, lock(orders, "AccessShareLock")),
			stmt("UPDATE customers SET total = totals.total FROM totals WHERE totals.customer_id = customers.id",
				d, lock(customers, "RowExclusiveLock"), lock(customers, observe.RowLocks)))
	}
	r := evaluate(migration(100*time.Millisecond), migration(400*time.Millisecond), ordersAndCustomers)

	wantScaledByOrders(t, r, 20*time.Second)
}
