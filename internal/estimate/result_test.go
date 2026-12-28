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

// loaded returns the load of three runs of 1000 queries with these many
// delayed.
func loaded(delayed ...int) []LoadReport {
	var runs []LoadReport
	for _, d := range delayed {
		runs = append(runs, LoadReport{Rows: 1_000_000, Total: 1000, Delayed: d, Failed: d / 10})
	}
	return runs
}

func TestAddLoadKeepsTheMedianRun(t *testing.T) {
	r := Result{Status: StatusOK}
	r.AddLoad(loaded(900, 0, 40))

	if want := (LoadReport{Rows: 1_000_000, Total: 1000, Delayed: 40, Failed: 4}); r.Load == nil || *r.Load != want {
		t.Errorf("Load = %+v, want %+v", r.Load, want)
	}
}

func TestAddLoadWithoutQueries(t *testing.T) {
	for _, runs := range [][]LoadReport{nil, {{Rows: 100}, {Rows: 100}, {Rows: 100}}} {
		r := Result{Status: StatusOK}
		r.AddLoad(runs)
		if r.Load != nil || len(r.Warnings) != 0 {
			t.Errorf("AddLoad(%v): Load = %+v, warnings = %q; want neither", runs, r.Load, r.Warnings)
		}
	}
}

func TestAddLoadWarns(t *testing.T) {
	const warning = "queries were delayed although no lock was held long enough to explain it"
	ms := time.Millisecond
	alter := func(mode string, tx bool, first, second time.Duration) Result {
		l := observe.Lock{Table: orders, Mode: mode}
		if !tx {
			l.Held = first
		}
		m := runs(tx, stmt("ALTER TABLE orders ADD c int", first, l), stmt("SELECT 1", second))
		return evaluate(m, m, map[string]Sizes{orders: SampleSizes(1000, 1000)})
	}
	tests := []struct {
		name    string
		result  Result
		delayed int
		warns   bool
	}{
		{"no lock", evaluate(runs(true, stmt("SELECT 1", ms)), runs(true, stmt("SELECT 1", ms)), nil), 11, true},
		{"1% is not more than 1%", alter("AccessExclusiveLock", true, ms, ms), 10, false},
		{"short lock", alter("AccessExclusiveLock", true, 40*ms, 59*ms), 500, true},
		{"held until commit", alter("AccessExclusiveLock", true, 40*ms, 60*ms), 500, false},
		{"writes blocked", alter("ShareLock", true, 100*ms, 0), 500, false},
		{"long lock that blocks nothing", alter("ShareUpdateExclusiveLock", true, 500*ms, 0), 500, true},
		{"sampled short lock", alter("AccessExclusiveLock", false, 99*ms, 500*ms), 500, true},
		{"sampled long lock", alter("AccessExclusiveLock", false, 100*ms, 0), 500, false},
		{"blocks", alter("AccessExclusiveLock", true, 2*time.Second, 0), 500, false},
	}
	for _, tt := range tests {
		tt.result.AddLoad(loaded(tt.delayed, tt.delayed, tt.delayed))

		if got := slices.Contains(tt.result.Warnings, warning); got != tt.warns {
			t.Errorf("%s: warnings = %q, status %s; want the warning: %t", tt.name, tt.result.Warnings, tt.result.Status, tt.warns)
		}
	}
}

// What counts is how long the lock was held at the large volume, not the
// estimate for production.
func TestAddLoadLooksAtTheMeasuredTime(t *testing.T) {
	migration := func(d time.Duration) []observe.Run {
		return runs(true, stmt("ALTER TABLE orders ADD c int", d, lock(orders, "AccessExclusiveLock")))
	}
	r := evaluate(migration(time.Millisecond), migration(14*time.Millisecond), map[string]Sizes{orders: big})
	if r.Status != StatusOK || r.Statements[0].Locks[0].Estimate < DelayedAfter {
		t.Fatalf("status = %s, estimate = %v; want OK with a long estimate", r.Status, r.Statements[0].Locks[0].Estimate)
	}

	r.AddLoad(loaded(500, 500, 500))

	if len(r.Warnings) != 1 {
		t.Errorf("warnings = %q, want one", r.Warnings)
	}
}

// A transaction that changes rows and then locks their table can deadlock with
// the queries that change them.
func TestChangedThenLockedWarning(t *testing.T) {
	const (
		ofOrders    = "public.orders is changed and then locked in the same transaction: queries that change the same rows can deadlock with it"
		ofCustomers = "public.customers is changed and then locked in the same transaction: queries that change the same rows can deadlock with it"
	)
	ms := time.Millisecond
	update := func(table string) observe.Statement {
		return stmt("UPDATE", ms, lock(table, "RowExclusiveLock"), lock(table, observe.RowLocks))
	}
	alter := func(table string) observe.Statement {
		return stmt("ALTER", ms, lock(table, "AccessExclusiveLock"))
	}
	apart := []observe.Run{{Units: []observe.Unit{
		{Statements: []observe.Statement{update(orders)}},
		{Statements: []observe.Statement{alter(orders)}},
	}}}
	tests := []struct {
		name     string
		runs     []observe.Run
		warnings []string
	}{
		{"update then alter", runs(true, update(orders), alter(orders)), []string{ofOrders}},
		{"update then index", runs(true, update(orders), stmt("CREATE INDEX", ms, lock(orders, "ShareLock"))),
			[]string{ofOrders}},
		{"update then read", runs(true, update(orders), stmt("SELECT", ms, lock(orders, "AccessShareLock"))), nil},
		{"alter, update, alter", runs(true, stmt("LOCK", ms, lock(orders, "ShareLock")), update(orders), alter(orders)), nil},
		{"another table", runs(true, update(orders), alter(customers)), nil},
		{"two transactions", append(apart, apart...), nil},
		{"outside a transaction", runs(false, update(orders), alter(orders)), nil},
		{"two tables", runs(true, update(orders), update(customers), alter(orders), alter(customers)),
			[]string{ofCustomers, ofOrders}},
	}
	for _, tt := range tests {
		r := evaluate(tt.runs, tt.runs, map[string]Sizes{orders: big, customers: big})

		if !slices.Equal(r.Warnings, tt.warnings) {
			t.Errorf("%s: warnings = %q, want %q", tt.name, r.Warnings, tt.warnings)
		}
	}
}

// The runs can differ in what they report, so every one counts.
func TestChangedThenLockedInOneRun(t *testing.T) {
	plain := runs(true, stmt("UPDATE", time.Millisecond), stmt("ALTER", time.Millisecond))
	one := runs(true,
		stmt("UPDATE", time.Millisecond, lock(orders, observe.RowLocks)),
		stmt("ALTER", time.Millisecond, lock(orders, "AccessExclusiveLock")))
	for name, volumes := range map[string][2][]observe.Run{
		"small": {append(slices.Clone(plain), one[0]), plain},
		"large": {plain, append(slices.Clone(plain), one[0])},
	} {
		r := evaluate(volumes[0], volumes[1], map[string]Sizes{orders: big})

		if len(r.Warnings) != 1 {
			t.Errorf("%s: warnings = %q, want one", name, r.Warnings)
		}
	}
}

// measuredRuns returns a run of one unit for each of the statements.
func measuredRuns(tx bool, statements ...observe.Statement) []observe.Run {
	all := make([]observe.Run, len(statements))
	for i, s := range statements {
		all[i] = observe.Run{Units: []observe.Unit{{Tx: tx, Statements: []observe.Statement{s}}}}
	}
	return all
}

// altered returns runs of a statement that locks orders in a transaction.
func altered(durations ...time.Duration) []observe.Run {
	var statements []observe.Statement
	for _, d := range durations {
		statements = append(statements, stmt("ALTER TABLE orders", d, lock(orders, "AccessExclusiveLock")))
	}
	return measuredRuns(true, statements...)
}

// sampled returns a statement outside a transaction that took d and whose lock
// of mode was seen for held, or missed if held is 0.
func sampled(mode string, d, held time.Duration) observe.Statement {
	s := stmt("REINDEX TABLE orders", d)
	if held > 0 {
		s.Locks = []observe.Lock{{Table: orders, Mode: mode, Held: held}}
	}
	return s
}

// An OK has to say so if the measurements cannot rule out that a lock which
// blocks is held for more than the limit in production.
func TestUncertainOK(t *testing.T) {
	const exclusive = "AccessExclusiveLock"
	ms := time.Millisecond
	twice := func(first, second time.Duration) []observe.Run {
		return runs(true,
			stmt("ALTER TABLE orders ADD c int", first, lock(orders, exclusive)),
			stmt("ALTER TABLE orders ADD d int", second))
	}
	missed := sampled(exclusive, 8*ms, 0)
	slowRead := sampled(exclusive, 40*ms, 0)
	slowRead.Blind = 30 * ms
	held := sampled(exclusive, 40*ms, 30*ms)
	tests := []struct {
		name         string
		small, large []observe.Run
		prod         int64
		want         string // in the only warning, or "" for none
	}{
		{"growing and constant statement", twice(5*ms, 5*ms), twice(17*ms, 14*ms), 50_000_000, "for 1.55s"},
		{"long constant statement", altered(600 * ms), altered(609 * ms), 50_000_000, "for 30.45s"},
		{"late small runs", altered(57*ms, 62*ms, 90*ms), altered(65*ms, 66*ms, 67*ms), 50_000_000, "for 3.25s"},
		{"sampled lock missed in the small run", measuredRuns(false, missed), measuredRuns(false, held),
			50_000_000, "for 2s"},
		{"sampled lock seen by some small runs",
			measuredRuns(false, sampled(exclusive, 7*ms, 0), sampled(exclusive, 7*ms, 10*ms), sampled(exclusive, 7*ms, 0)),
			measuredRuns(false, sampled(exclusive, 25*ms, 20*ms), sampled(exclusive, 25*ms, 20*ms), sampled(exclusive, 25*ms, 20*ms)),
			50_000_000, "for 1.25s"},
		// Only one large run saw it, and another could have missed 30ms.
		{"sampled lock and a slow read", measuredRuns(false, missed, missed),
			measuredRuns(false, held, slowRead), 50_000_000, "for 1.5s"},
		{"just over the limit", altered(20*ms + 1), altered(20*ms + 1), 50_000_000,
			"for 1.001s in production, more than the limit of 1s"},
		// Measured: ADD COLUMN, with the slowest of the fastest large runs seen.
		{"add column at 50M", altered(6531*time.Microsecond, 36715*time.Microsecond, 5480*time.Microsecond),
			altered(8854*time.Microsecond, 34315*time.Microsecond, 10276*time.Microsecond), 50_000_000, ""},
		{"add column at 100M", altered(6531*time.Microsecond, 36715*time.Microsecond, 5480*time.Microsecond),
			altered(8854*time.Microsecond, 34315*time.Microsecond, 10276*time.Microsecond), 100_000_000, ""},
		{"add column at 300M", altered(4 * ms), altered(4 * ms), 300_000_000, "for 1.2s"},
		{"lock that lets queries in",
			measuredRuns(false, sampled("ShareUpdateExclusiveLock", 40*ms, 30*ms)),
			measuredRuns(false, sampled("ShareUpdateExclusiveLock", 40*ms, 30*ms)), 1_000_000_000, ""},
		{"already blocks", altered(2 * time.Second), altered(2 * time.Second), 1_000_000_000, ""},
	}
	for _, tt := range tests {
		r := evaluate(tt.small, tt.large, map[string]Sizes{orders: SampleSizes(tt.prod, 1_000_000)})
		switch {
		case tt.want == "" && len(r.Warnings) != 0:
			t.Errorf("%s: warnings = %q, want none", tt.name, r.Warnings)
		case tt.want != "" && (r.Status != StatusOK || len(r.Warnings) != 1 || !strings.Contains(r.Warnings[0], tt.want)):
			t.Errorf("%s: status = %s, warnings = %q; want OK and one %q", tt.name, r.Status, r.Warnings, tt.want)
		}
	}
}
