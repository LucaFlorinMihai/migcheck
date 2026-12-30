// Package observe runs a migration and records which locks on tables and views
// each statement takes, for how long, and which tables it rewrites.
package observe

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"maps"
	"slices"
	"strings"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"

	"github.com/LucaFlorinMihai/migcheck/internal/migration"
)

// RowLocks is the Lock.Mode that says that rows of the table were updated or
// deleted, by whatever statement. They stay locked until the transaction ends.
const RowLocks = "RowLocks"

// closeTimeout bounds closing a connection, which happens even after the
// caller's context is cancelled.
const closeTimeout = 5 * time.Second

// Lock is a lock on a table or view that existed before the migration.
type Lock struct {
	Table        string        // "public.orders"
	View         bool          // Table is a view or a materialized view
	Materialized bool          // Table is a materialized view
	Mode         string        // pg_locks.mode, or RowLocks
	Held         time.Duration // set only when Unit.Tx is false
}

// Statement is what one statement of the migration did.
type Statement struct {
	SQL      string
	Duration time.Duration // the last one of a transaction includes COMMIT
	// Locks holds only the locks that the earlier statements of the same
	// transaction did not already hold.
	Locks     []Lock
	Rewritten []string // tables that got a new filenode
	// Changed is the number of rows that the statement updated or deleted in each
	// table, however it did so. Tables without any are left out.
	Changed map[string]int64
	// Targets has one entry for each table that an UPDATE, DELETE or MERGE in the
	// SQL names: the tables that it may change, which are several only for a view.
	Targets [][]string
	// ViewRows are the materialized views whose rows the statement read, indexed,
	// rebuilt or analyzed, or may have, sorted. The one that a refresh fills is not
	// among them.
	ViewRows []string
	// Blind is the longest that a lock could be held without being seen, which
	// takes two reads of the locks. It is set only when Unit.Tx is false.
	Blind time.Duration
}

// Unit is what one migration.Unit did.
type Unit struct {
	Tx         bool
	Statements []Statement
}

// Run is what a whole migration did.
type Run struct {
	Units []Unit
}

// Tables returns every table locked in any mode, sorted. It leaves out the
// views, which are neither filled nor sized.
func (r Run) Tables() []string {
	var tables []string
	for _, u := range r.Units {
		for _, s := range u.Statements {
			for _, l := range s.Locks {
				if !l.View {
					tables = append(tables, l.Table)
				}
			}
		}
	}
	slices.Sort(tables)
	return slices.Compact(tables)
}

// MigrationError is an error caused by the migration itself, as opposed to one
// that kept the tool from measuring it.
type MigrationError struct {
	SQL   string // the failing statement, or COMMIT
	Err   error
	Alone bool // of the migration.Unit
	// Unfilled are the materialized views that had no data before the migration,
	// nor anything done about it before the statement, by their name without the
	// schema.
	Unfilled []string
}

func (e *MigrationError) Error() string {
	return fmt.Sprintf("migration failed: %v\nstatement: %s", e.Err, e.SQL)
}

func (e *MigrationError) Unwrap() error { return e.Err }

// Migrate runs units on the database at dsn, all on one connection so that SET
// keeps its effect, and records what each statement did. Locks on tables and
// views that the migration creates are ignored.
func Migrate(ctx context.Context, dsn string, units []migration.Unit) (Run, error) {
	conn, err := connect(ctx, dsn)
	if err != nil {
		return Run{}, err
	}
	defer closeConn(conn)
	// A second connection watches the statements that run outside a transaction.
	monitor, err := connect(ctx, dsn)
	if err != nil {
		return Run{}, err
	}
	defer closeConn(monitor)

	tables, err := snapshot(ctx, conn)
	if err != nil {
		return Run{}, fmt.Errorf("list tables: %w", err)
	}
	o := &observer{conn: conn, monitor: monitor, tables: tables}

	var run Run
	for _, u := range units {
		var unit Unit
		if u.Tx {
			unit, err = o.inTransaction(ctx, u.Statements)
		} else {
			unit, err = o.outsideTransaction(ctx, u.Statements)
		}
		if err != nil {
			var failure *MigrationError
			if errors.As(err, &failure) {
				failure.Alone, failure.Unfilled = u.Alone, o.unfilled()
			}
			return Run{}, err
		}
		run.Units = append(run.Units, unit)
	}
	return run, nil
}

func connect(ctx context.Context, dsn string) (*pgx.Conn, error) {
	config, err := pgx.ParseConfig(dsn)
	if err != nil {
		return nil, fmt.Errorf("connect: %w", err)
	}
	// No cached prepared statements: the migration could deallocate them.
	config.DefaultQueryExecMode = pgx.QueryExecModeExec
	conn, err := pgx.ConnectConfig(ctx, config)
	if err != nil {
		return nil, fmt.Errorf("connect: %w", err)
	}
	return conn, nil
}

func closeConn(conn *pgx.Conn) {
	ctx, cancel := context.WithTimeout(context.Background(), closeTimeout)
	defer cancel()
	// Nothing to do if it fails: the measurements are already taken.
	_ = conn.Close(ctx)
	// After a cancelled query pgx closes the connection in the background, and
	// Close does not wait for it.
	select {
	case <-conn.PgConn().CleanupDone():
	case <-ctx.Done():
	}
}

// table is a table or view as it was before the migration, except for filenode.
type table struct {
	name         string
	view         bool   // or a materialized view
	materialized bool   // a materialized view
	populated    bool   // not a materialized view without data
	filenode     uint32 // as of the last statement; for views, as before the migration
}

// snapshot lists the tables and views by oid. Locks are matched against this
// list and not against the catalog of the moment, so that dropped tables are
// still seen and new ones are ignored.
func snapshot(ctx context.Context, conn *pgx.Conn) (map[uint32]*table, error) {
	rows, err := conn.Query(ctx, `
		SELECT c.oid, n.nspname || '.' || c.relname, c.relkind IN ('v', 'm'), c.relkind = 'm',
			c.relispopulated, COALESCE(pg_catalog.pg_relation_filenode(c.oid), 0)
		FROM pg_catalog.pg_class c
		JOIN pg_catalog.pg_namespace n ON n.oid = c.relnamespace
		WHERE c.relkind IN ('r', 'p', 'v', 'm') AND n.nspname NOT IN ('pg_catalog', 'information_schema')`)
	if err != nil {
		return nil, err
	}
	tables := map[uint32]*table{}
	var oid, filenode uint32
	var name string
	var view, materialized, populated bool
	_, err = pgx.ForEachRow(rows, []any{&oid, &name, &view, &materialized, &populated, &filenode}, func() error {
		tables[oid] = &table{name: name, view: view, materialized: materialized, populated: populated, filenode: filenode}
		return nil
	})
	return tables, err
}

type lockKey struct {
	table uint32 // oid
	mode  string
}

// readLocks returns the relation locks that the backend pid holds.
func readLocks(ctx context.Context, conn *pgx.Conn, pid uint32) ([]lockKey, error) {
	rows, err := conn.Query(ctx, fmt.Sprintf(`
		SELECT relation, mode FROM pg_catalog.pg_locks
		WHERE locktype = 'relation' AND granted AND pid = %d`, pid))
	if err != nil {
		return nil, err
	}
	return pgx.CollectRows(rows, func(row pgx.CollectableRow) (lockKey, error) {
		var k lockKey
		err := row.Scan(&k.table, &k.mode)
		return k, err
	})
}

type observer struct {
	conn    *pgx.Conn // runs the migration
	monitor *pgx.Conn
	tables  map[uint32]*table // and views, by oid
	// views are the materialized views by oid, as of the last statement or, if
	// there is none, the start of the unit.
	views map[uint32]viewState
}

// inTransaction runs statements in one transaction. A failed transaction is
// rolled back when Migrate closes the connection.
func (o *observer) inTransaction(ctx context.Context, statements []string) (Unit, error) {
	unit := Unit{Tx: true}
	if _, err := o.execute(ctx, "BEGIN"); err != nil {
		return unit, fmt.Errorf("begin: %w", err)
	}
	seen := map[lockKey]bool{}
	rowLocked := map[uint32]bool{}
	// The row counters can still hold the changes of an earlier transaction, so
	// they are compared with the ones of this transaction before it changed rows.
	var baseline, previous map[uint32]tableState
	for _, sql := range statements {
		// SET changes no rows, so the baseline can wait for another statement.
		if baseline == nil && !isSet(sql) {
			var err error
			if baseline, err = o.readTables(ctx); err != nil {
				return unit, err
			}
			previous = baseline
			if err = o.readViews(ctx, nil); err != nil {
				return unit, err
			}
		}
		duration, err := o.execute(ctx, sql)
		if err != nil {
			return unit, statementError(ctx, sql, err)
		}
		s := Statement{SQL: sql, Duration: duration}
		// SET TRANSACTION must come before any query, including ours, so nothing
		// is read after the SETs that open a transaction. They take no table locks.
		if baseline == nil {
			unit.Statements = append(unit.Statements, s)
			continue
		}

		locks, err := readLocks(ctx, o.conn, o.conn.PgConn().PID())
		if err != nil {
			return unit, fmt.Errorf("read locks: %w", err)
		}
		held := o.tracked(locks)
		for _, k := range held {
			if !seen[k] {
				seen[k] = true
				s.Locks = append(s.Locks, o.lock(k))
			}
		}
		states, err := o.readTables(ctx)
		if err != nil {
			return unit, err
		}
		s.Rewritten = o.rewritten(states)
		s.Changed = o.changedRows(states, previous)
		previous = states
		if s.Targets, err = o.targets(ctx, sql); err != nil {
			return unit, err
		}
		for _, name := range o.changed(states, baseline, rowLocked) {
			s.Locks = append(s.Locks, Lock{Table: name, Mode: RowLocks})
		}
		if s.ViewRows, err = o.viewRows(ctx, s); err != nil {
			return unit, err
		}
		unit.Statements = append(unit.Statements, s)
	}

	duration, err := o.execute(ctx, "COMMIT")
	if err != nil {
		return unit, statementError(ctx, "COMMIT", err)
	}
	if n := len(unit.Statements); n > 0 {
		unit.Statements[n-1].Duration += duration
	}
	return unit, nil
}

// outsideTransaction runs statements on their own. Their locks are gone when
// they return, so another connection samples them while they run.
func (o *observer) outsideTransaction(ctx context.Context, statements []string) (Unit, error) {
	var unit Unit
	pid := o.conn.PgConn().PID()
	previous, err := o.readTables(ctx)
	if err != nil {
		return unit, err
	}
	if err := o.readViews(ctx, nil); err != nil {
		return unit, err
	}
	for _, sql := range statements {
		sampler := startSampler(func() ([]lockKey, error) { return readLocks(ctx, o.monitor, pid) })
		duration, err := o.execute(ctx, sql)
		held, blind, sampleErr := sampler.finish()
		if err != nil {
			return unit, statementError(ctx, sql, err)
		}
		if sampleErr != nil {
			return unit, fmt.Errorf("sample locks: %w", sampleErr)
		}

		s := Statement{SQL: sql, Duration: duration, Blind: blind}
		for _, k := range o.tracked(slices.Collect(maps.Keys(held))) {
			l := o.lock(k)
			l.Held = held[k]
			s.Locks = append(s.Locks, l)
		}
		states, err := o.readTables(ctx)
		if err != nil {
			return unit, err
		}
		s.Rewritten = o.rewritten(states)
		s.Changed = o.changedRows(states, previous)
		previous = states
		if s.Targets, err = o.targets(ctx, sql); err != nil {
			return unit, err
		}
		if s.ViewRows, err = o.viewRows(ctx, s); err != nil {
			return unit, err
		}
		unit.Statements = append(unit.Statements, s)
	}
	return unit, nil
}

// execute runs sql as it is, with the simple query protocol, and measures it.
func (o *observer) execute(ctx context.Context, sql string) (time.Duration, error) {
	start := time.Now()
	_, err := o.conn.PgConn().Exec(ctx, sql).ReadAll()
	return time.Since(start), err
}

// targets returns the Targets of the statement sql, which has just run. The
// names are looked up now, on the connection of the migration, so that they mean
// what they meant to the statement.
func (o *observer) targets(ctx context.Context, sql string) ([][]string, error) {
	names, _, err := migration.DataChanges(sql)
	if err != nil {
		return nil, err
	}
	var targets [][]string
	for _, name := range names {
		// A view leads to the relations that it selects from.
		rows, err := o.conn.Query(ctx, `
			WITH RECURSIVE target(oid) AS (
				SELECT pg_catalog.to_regclass($1)::oid
				UNION
				SELECT d.refobjid
				FROM target t
				JOIN pg_catalog.pg_class c ON c.oid = t.oid AND c.relkind = 'v'
				JOIN pg_catalog.pg_rewrite w ON w.ev_class = c.oid
				JOIN pg_catalog.pg_depend d ON d.classid = 'pg_catalog.pg_rewrite'::regclass AND d.objid = w.oid
					AND d.refclassid = 'pg_catalog.pg_class'::regclass
			)
			SELECT oid FROM target WHERE oid IS NOT NULL`, name)
		if err != nil {
			return nil, fmt.Errorf("find the table %s: %w", name, err)
		}
		oids, err := pgx.CollectRows(rows, pgx.RowTo[uint32])
		if err != nil {
			return nil, fmt.Errorf("find the table %s: %w", name, err)
		}
		var tables []string
		for _, oid := range oids {
			// Not a table that the migration made, nor the view itself.
			if t := o.tables[oid]; t != nil && !t.view {
				tables = append(tables, t.name)
			}
		}
		if len(tables) > 0 {
			slices.Sort(tables)
			targets = append(targets, tables)
		}
	}
	return targets, nil
}

// viewRows returns the ViewRows of s, which has just run and has its Locks. The
// scans that Postgres counts show what was read or indexed, by whatever
// statement and whoever locked it first. The rest is told by the SQL: a query
// may read a view that it only locked here, for lack of matching rows, and
// Postgres counts no scan for ANALYZE, nor for the rebuild of a view without data.
func (o *observer) viewRows(ctx context.Context, s Statement) ([]string, error) {
	names, err := migration.RelationNames(s.SQL)
	if err != nil {
		return nil, err
	}
	work, err := migration.RowWorkOf(s.SQL)
	if err != nil {
		return nil, err
	}
	previous := o.views
	if err := o.readViews(ctx, names); err != nil {
		return nil, err
	}
	var views []string
	for oid, state := range o.views {
		t := o.tables[oid]
		if t == nil { // made by the migration
			continue
		}
		locked := func(mode string) bool {
			return slices.ContainsFunc(s.Locks, func(l Lock) bool { return l.Table == t.name && l.Mode == mode })
		}
		read := state.scans > previous[oid].scans || work.Query && locked("AccessShareLock")
		// Only a refresh takes this lock. It scans the view that it fills to index
		// it and, if it is concurrent, which RowExclusiveLock shows, to compare.
		filled := locked("ExclusiveLock") && (!locked("AccessShareLock") || locked("RowExclusiveLock"))
		if state.named || work.Every || read && !filled {
			views = append(views, t.name)
		}
	}
	slices.Sort(views)
	return views, nil
}

// viewState is what the migration's connection sees of a materialized view.
type viewState struct {
	name     string // without the schema
	filenode uint32
	scans    int64 // of it and its indexes since the database was made
	named    bool  // by one of the names given to readViews
}

// readViews sets o.views to the materialized views that exist now. A unit has to
// start with it: Postgres reads its counters once per transaction, so the scans
// that the parallel workers of a transaction made can show only after it.
func (o *observer) readViews(ctx context.Context, names []string) error {
	rows, err := o.conn.Query(ctx, `
		SELECT c.oid, c.relname, COALESCE(pg_catalog.pg_relation_filenode(c.oid), 0),
			(pg_catalog.pg_stat_get_numscans(c.oid) + pg_catalog.pg_stat_get_xact_numscans(c.oid) + COALESCE((
				SELECT pg_catalog.sum(pg_catalog.pg_stat_get_numscans(i.indexrelid)
					+ pg_catalog.pg_stat_get_xact_numscans(i.indexrelid))
				FROM pg_catalog.pg_index i WHERE i.indrelid = c.oid), 0))::bigint,
			EXISTS (SELECT FROM pg_catalog.unnest($1::text[]) name WHERE pg_catalog.to_regclass(name) = c.oid)
		FROM pg_catalog.pg_class c WHERE c.relkind = 'm'`, names)
	if err != nil {
		return fmt.Errorf("read materialized views: %w", err)
	}
	views := map[uint32]viewState{}
	var oid uint32
	var state viewState
	_, err = pgx.ForEachRow(rows, []any{&oid, &state.name, &state.filenode, &state.scans, &state.named}, func() error {
		views[oid] = state
		return nil
	})
	if err != nil {
		return fmt.Errorf("read materialized views: %w", err)
	}
	o.views = views
	return nil
}

// unfilled returns the MigrationError.Unfilled of a statement that fails now. A
// refresh gives the view a new file, also one WITH NO DATA.
func (o *observer) unfilled() []string {
	var names []string
	for oid, state := range o.views {
		if t := o.tables[oid]; t != nil && !t.populated && t.filenode == state.filenode {
			names = append(names, state.name)
		}
	}
	slices.Sort(names)
	return names
}

// lock returns the Lock for k, which is on a table or view of the snapshot.
func (o *observer) lock(k lockKey) Lock {
	t := o.tables[k.table]
	return Lock{Table: t.name, View: t.view, Materialized: t.materialized, Mode: k.mode}
}

// tracked returns the locks that are on tables and views of the snapshot, sorted
// by name and mode.
func (o *observer) tracked(locks []lockKey) []lockKey {
	locks = slices.DeleteFunc(locks, func(k lockKey) bool { return o.tables[k.table] == nil })
	slices.SortFunc(locks, func(a, b lockKey) int {
		return cmp.Or(strings.Compare(o.tables[a.table].name, o.tables[b.table].name), strings.Compare(a.mode, b.mode))
	})
	return locks
}

// tableState is what the migration's connection sees of a table.
type tableState struct {
	filenode uint32
	// changed counts the rows updated or deleted since the database was made.
	changed int64
}

// readTables returns the state of the tables that exist now, by oid.
func (o *observer) readTables(ctx context.Context) (map[uint32]tableState, error) {
	rows, err := o.conn.Query(ctx, `
		SELECT oid, COALESCE(pg_catalog.pg_relation_filenode(oid), 0),
			pg_catalog.pg_stat_get_tuples_updated(oid) + pg_catalog.pg_stat_get_tuples_deleted(oid)
			+ pg_catalog.pg_stat_get_xact_tuples_updated(oid) + pg_catalog.pg_stat_get_xact_tuples_deleted(oid)
		FROM pg_catalog.pg_class WHERE relkind IN ('r', 'p')`)
	if err != nil {
		return nil, fmt.Errorf("read tables: %w", err)
	}
	states := map[uint32]tableState{}
	var oid uint32
	var state tableState
	_, err = pgx.ForEachRow(rows, []any{&oid, &state.filenode, &state.changed}, func() error {
		states[oid] = state
		return nil
	})
	if err != nil {
		return nil, fmt.Errorf("read tables: %w", err)
	}
	return states, nil
}

// rewritten returns the tables whose filenode changed since the last call.
// Dropped tables have no filenode left and are not reported.
func (o *observer) rewritten(states map[uint32]tableState) []string {
	var names []string
	for oid, state := range states {
		if t := o.tables[oid]; t != nil && t.filenode != state.filenode {
			t.filenode = state.filenode
			names = append(names, t.name)
		}
	}
	slices.Sort(names)
	return names
}

// changedRows returns the rows of each table that were updated or deleted
// between previous and states.
func (o *observer) changedRows(states, previous map[uint32]tableState) map[string]int64 {
	rows := map[string]int64{}
	for oid, state := range states {
		// TRUNCATE takes back what its own transaction counted.
		if t := o.tables[oid]; t != nil && state.changed > previous[oid].changed {
			rows[t.name] = state.changed - previous[oid].changed
		}
	}
	return rows
}

// changed returns the tables that have more rows changed than in baseline and
// are not in reported, to which it adds them.
func (o *observer) changed(states, baseline map[uint32]tableState, reported map[uint32]bool) []string {
	var names []string
	for oid, state := range states {
		if t := o.tables[oid]; t != nil && !reported[oid] && state.changed > baseline[oid].changed {
			reported[oid] = true
			names = append(names, t.name)
		}
	}
	slices.Sort(names)
	return names
}

// isSet reports whether sql, which starts with its first keyword, is a SET.
func isSet(sql string) bool {
	return len(sql) >= 3 && strings.EqualFold(sql[:3], "SET")
}

// statementError says whether the migration or the measuring is to blame for
// err, which running sql returned.
func statementError(ctx context.Context, sql string, err error) error {
	if ctx.Err() != nil {
		return fmt.Errorf("run %q: %w", sql, ctx.Err())
	}
	var pgErr *pgconn.PgError
	if errors.As(err, &pgErr) && causedByMigration(pgErr.Code) {
		return &MigrationError{SQL: sql, Err: err}
	}
	return fmt.Errorf("run %q: %w", sql, err)
}

// causedByMigration reports whether an SQLSTATE is about the statement and not
// about the server.
func causedByMigration(code string) bool {
	switch code {
	case "57P01", "57P02", "57P03": // shutdown, crash, cannot connect now
		return false
	}
	for _, class := range []string{"53", "58", "XX"} { // resources, system, internal
		if strings.HasPrefix(code, class) {
			return false
		}
	}
	return true
}
