// Package check runs a migration on throwaway databases with two volumes of
// data and reports whether it would block production.
package check

import (
	"context"
	"errors"
	"fmt"
	"io"
	"maps"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"

	"github.com/LucaFlorinMihai/migcheck/internal/estimate"
	"github.com/LucaFlorinMihai/migcheck/internal/load"
	"github.com/LucaFlorinMihai/migcheck/internal/migration"
	"github.com/LucaFlorinMihai/migcheck/internal/observe"
	"github.com/LucaFlorinMihai/migcheck/internal/pg"
	"github.com/LucaFlorinMihai/migcheck/internal/seed"
)

const (
	defaultProdRows    = 10_000_000 // of a table that Config.Rows leaves out
	defaultSampleLarge = 1_000_000
	runsPerVolume      = 3
	settle             = 500 * time.Millisecond // of traffic alone, before and after the migration

	baseDB  = "base" // the schema without data
	trialDB = "trial"
	runDB   = "run"

	deadlockCode = "40P01" // the SQLSTATE deadlock_detected
	deadlockHint = "queries that change the same rows can deadlock with this migration: " +
		"change the data in a separate transaction"

	dumpAdvice = "dump the schema with pg_dump --schema-only --no-owner --no-privileges"
)

// Config is what to check.
type Config struct {
	Name, Migration, Schema, Seed string           // Name for display, the rest are SQL text; no Seed generates data
	Rows                          map[string]int64 // "public.orders"
	Tx                            migration.TxMode
	MaxBlock                      time.Duration
	PGVersion                     string
	SampleLarge                   int64 // default 1_000_000, not a flag
}

// Run measures the migration and estimates how long it would block production.
// A migration that fails gives a result with estimate.StatusFails; an error
// means that nothing could be measured. What is being done is written to
// progress.
func Run(ctx context.Context, cfg Config, progress io.Writer) (estimate.Result, error) {
	var none estimate.Result
	if cfg.SampleLarge == 0 {
		cfg.SampleLarge = defaultSampleLarge
	}
	units, err := migration.Parse(cfg.Migration, cfg.Tx)
	if err != nil {
		return none, err
	}
	names, anyTable, err := namesOutsideTx(units)
	if err != nil {
		return none, err
	}
	say := func(format string, args ...any) { fmt.Fprintf(progress, format+"\n", args...) }

	say("starting postgres:%s", cfg.PGVersion)
	server, err := pg.Start(ctx, cfg.PGVersion)
	if err != nil {
		return none, err
	}
	defer func() {
		if err := server.Stop(); err != nil {
			say("warning: %v", err)
		}
	}()

	say("loading the schema")
	if err := server.CreateDB(ctx, baseDB, ""); err != nil {
		return none, err
	}
	if err := server.Psql(ctx, baseDB, cfg.Schema, nil); err != nil {
		return none, fmt.Errorf("load the schema: %w\n%s", err, dumpAdvice)
	}
	// Names are resolved now: DROP INDEX removes the name that leads to the table.
	tables, named, err := inspect(ctx, server.DSN(baseDB), names)
	if err != nil {
		return none, fmt.Errorf("read the schema: %w", err)
	}
	if err := checkNames(cfg.Rows, tables); err != nil {
		return none, err
	}
	var schema []seed.Table // only to generate data from
	if cfg.Seed == "" {
		if schema, err = readSchema(ctx, server.DSN(baseDB)); err != nil {
			return none, fmt.Errorf("read the schema: %w", err)
		}
	}

	say("trial run on empty tables")
	state, err := serverStateAt(ctx, server)
	if err != nil {
		return none, err
	}
	trial, _, _, err := measure(ctx, server, trialDB, baseDB, units, state, nil)
	if err != nil {
		return failed(cfg, err)
	}
	touched := slices.Concat(trial.Tables(), named)
	if anyTable {
		touched = slices.AppendSeq(touched, maps.Keys(tables))
	}
	for {
		slices.Sort(touched)
		touched = slices.Compact(touched)
		sizes, rows := plan(touched, cfg.Rows, cfg.SampleLarge)

		small := &volume{name: "small", rows: rows.Small}
		large := &volume{name: "large", rows: rows.Large}
		var filled []seed.Table
		if cfg.Seed == "" {
			if filled, err = seed.Select(schema, touched); err != nil {
				return none, err
			}
			small.generate, large.generate = generatedRows(filled, cfg.Rows, cfg.SampleLarge)
		}
		for _, v := range []*volume{small, large} {
			if cfg.Seed == "" {
				say("generating the %s volume", v.name)
				err = generateVolume(ctx, server, v.name, filled, v.generate)
			} else {
				say("seeding the %s volume: %d rows", v.name, v.rows)
				err = seedVolume(ctx, server, v.name, cfg.Seed, v.rows)
			}
			if err != nil {
				return none, err
			}
			if v.loaded, err = countRows(ctx, server.DSN(v.name), touched, tables); err != nil {
				return none, fmt.Errorf("count the seeded rows: %w", err)
			}
		}
		if err := setLoaded(sizes, small.loaded, large.loaded, cfg.SampleLarge); err != nil {
			return none, err
		}

		// Read again: what the seed did to the server is not the migration's.
		if state, err = serverStateAt(ctx, server); err != nil {
			return none, err
		}
		for _, v := range []*volume{small, large} {
			for n := range runsPerVolume {
				say("run %d of %d on the %s volume", n+1, runsPerVolume, v.name)
				run, stats, skipped, err := measure(ctx, server, runDB, v.name, units, state, touched)
				if err != nil {
					// The trial run passed, so it is the data that the migration
					// rejects, and ours says nothing about production.
					if cfg.Seed == "" && rejectsData(err) {
						return none, fmt.Errorf("the migration fails on the generated data, which may be unlike yours: "+
							"pass --seed with SQL that fills the tables\n%w", err)
					}
					return failed(cfg, err)
				}
				if result, deadlocked := deadlockedTraffic(cfg, run, stats); deadlocked {
					return result, nil
				}
				v.runs = append(v.runs, run)
				v.skipped = skipped
				v.loads = append(v.loads, loadReport(stats, skipped, v.loaded))
			}
		}

		// The trial run can miss a lock: it samples some, and it has no rows.
		missed := unsized(slices.Concat(small.runs, large.runs), sizes, tables)
		if len(missed) == 0 {
			result := estimate.Evaluate(estimate.Input{
				Migration: cfg.Name,
				Small:     small.runs,
				Large:     large.runs,
				Sizes:     sizes,
				MaxBlock:  cfg.MaxBlock,
			})
			if result.Status == estimate.StatusOK {
				if err := checkViewRows(result, slices.Concat(small.runs, large.runs)); err != nil {
					return none, err
				}
			}
			// With a seed, what a statement matches is the user's answer.
			if cfg.Seed == "" {
				warnings, err := checkChanges(large.runs, large.loaded, cfg, result.Status)
				if err != nil {
					return none, err
				}
				result.Warnings = append(result.Warnings, warnings...)
			}
			result.AddLoad(large.loads)
			for _, table := range large.skipped {
				result.Warnings = append(result.Warnings,
					fmt.Sprintf("no queries were sent to %s, which has no primary key", table))
			}
			return result, nil
		}
		say("the migration also uses %s: measuring again", strings.Join(missed, ", "))
		touched = append(touched, missed...)
		for _, v := range []*volume{small, large} {
			if err := server.DropDB(ctx, v.name); err != nil {
				return none, err
			}
		}
	}
}

// volume is one of the two amounts of data that the migration is measured at.
type volume struct {
	name     string           // also of its template database
	rows     int64            // the :rows of the seed
	generate map[string]int64 // without a seed, the rows of each table to fill
	loaded   map[string]int64 // the rows really put in the touched tables
	runs     []observe.Run
	loads    []estimate.LoadReport // of the traffic during each run
	skipped  []string              // tables with rows that the traffic left out
}

// loadReport reports on the traffic of one run, whose rows are those of the
// largest table that got queries.
func loadReport(stats load.Stats, skipped []string, loaded map[string]int64) estimate.LoadReport {
	report := estimate.LoadReport{Total: stats.Total, Delayed: stats.Delayed, Failed: stats.Failed}
	for table, rows := range loaded {
		if !slices.Contains(skipped, table) {
			report.Rows = max(report.Rows, rows)
		}
	}
	return report
}

// prodRows returns the rows of a table in production and whether they are
// assumed because given does not have them.
func prodRows(given map[string]int64, table string) (rows int64, assumed bool) {
	if rows, ok := given[table]; ok {
		return rows, false
	}
	return defaultProdRows, true
}

// plan returns the production sizes of the touched tables and the numbers of
// rows to seed. The seed gets one number per volume for all tables, so the
// largest of them decides.
func plan(touched []string, given map[string]int64, sampleLarge int64) (map[string]estimate.Sizes, estimate.Sizes) {
	sizes := map[string]estimate.Sizes{}
	var largest int64
	for _, table := range touched {
		prod, assumed := prodRows(given, table)
		sizes[table] = estimate.Sizes{Prod: prod, Assumed: assumed}
		largest = max(largest, prod)
	}
	if len(touched) == 0 {
		largest = defaultProdRows
	}
	return sizes, estimate.SampleSizes(largest, sampleLarge)
}

// seedVolume creates the template database db with the seed run for rows rows.
func seedVolume(ctx context.Context, server *pg.Server, db, sql string, rows int64) error {
	if err := server.CreateDB(ctx, db, baseDB); err != nil {
		return err
	}
	if err := server.Psql(ctx, db, sql, map[string]string{"rows": strconv.FormatInt(rows, 10)}); err != nil {
		return fmt.Errorf("seed: %w", err)
	}
	return vacuum(ctx, server, db)
}

func vacuum(ctx context.Context, server *pg.Server, db string) error {
	if err := server.Psql(ctx, db, "VACUUM ANALYZE;", nil); err != nil {
		return fmt.Errorf("vacuum: %w", err)
	}
	return nil
}

// setLoaded sets the small and large sizes of each table to the rows that were
// loaded. It rejects a table that is not well sampled.
func setLoaded(sizes map[string]estimate.Sizes, small, large map[string]int64, sampleLarge int64) error {
	for _, table := range slices.Sorted(maps.Keys(sizes)) {
		size := sizes[table]
		size.Small, size.Large = small[table], large[table]
		if !wellSampled(size.Small, size.Large, size.Prod, sampleLarge) {
			name := strings.TrimPrefix(table, "public.")
			option := fmt.Sprintf("--rows %s=N with the real size of the table", name)
			if size.Large == 0 {
				option = fmt.Sprintf("--rows %s=0 if the table is empty in production", name)
			}
			return fmt.Errorf("the seed loaded %d and %d rows into %s at the small and large volumes, with %d rows in production, "+
				"so growth cannot be measured: insert :rows rows in the seed, or pass %s",
				size.Small, size.Large, table, size.Prod, option)
		}
		sizes[table] = size
	}
	return nil
}

// wellSampled says whether the rows loaded into a table at the two volumes show
// how its durations grow up to prod rows. They do if the large volume reaches
// production. Otherwise it must have at least a tenth of the rows that the tool
// would use, and at least twice those of the small volume.
func wellSampled(small, large, prod, sampleLarge int64) bool {
	if large >= prod {
		return true
	}
	return large >= (min(prod, sampleLarge)+9)/10 && small <= large/2
}

// unsized returns the tables of the schema that the runs lock or that their
// statements name to change, and that have no size, sorted.
func unsized(runs []observe.Run, sizes map[string]estimate.Sizes, tables map[string]string) []string {
	var missing []string
	for _, run := range runs {
		used := run.Tables()
		// A table behind a view goes without a lock if a rule of the view does
		// something else instead of the change.
		for _, unit := range run.Units {
			for _, s := range unit.Statements {
				used = append(used, slices.Concat(s.Targets...)...)
			}
		}
		for _, table := range used {
			_, sized := sizes[table]
			// Not a table that the seed made.
			if _, known := tables[table]; known && !sized {
				missing = append(missing, table)
			}
		}
	}
	slices.Sort(missing)
	return slices.Compact(missing)
}

// checkViewRows returns an error if a statement works on the rows of a
// materialized view while a lock that blocks is held, by it or by an earlier
// statement of its transaction. result is the evaluation of runs. Only tables
// have a production size, so how long that lock is held cannot be estimated.
func checkViewRows(result estimate.Result, runs []observe.Run) error {
	reports := result.Statements // of the statements that are left, of all units
	for u, unit := range runs[0].Units {
		held := false
		for i, s := range unit.Statements {
			held = held && unit.Tx || slices.ContainsFunc(reports[0].Locks, func(l estimate.LockReport) bool {
				return l.BlocksReads || l.BlocksWrites
			})
			reports = reports[1:]
			work, err := migration.RowWorkOf(s.SQL)
			if err != nil {
				return err
			}
			// Of a rebuild the lock can be on an index, or be missed by the sampler.
			if !held && !work.Rebuilds {
				continue
			}
			for _, run := range runs {
				if views := run.Units[u].Statements[i].ViewRows; len(views) > 0 {
					return fmt.Errorf("%q works on the rows of %s while a lock that blocks is held: materialized views have "+
						"no size here, so the time that this takes in production cannot be estimated", s.SQL, strings.Join(views, ", "))
				}
			}
		}
	}
	return nil
}

// namesOutsideTx returns the relations named by the statements that run outside
// a transaction. Their locks are sampled, so a short one can be missed. A
// statement that names none, such as VACUUM FULL, may lock any table.
func namesOutsideTx(units []migration.Unit) (names []string, all bool, err error) {
	for _, u := range units {
		if u.Tx {
			continue
		}
		for _, sql := range u.Statements {
			n, err := migration.RelationNames(sql)
			if err != nil {
				return nil, false, err
			}
			names = append(names, n...)
			all = all || len(n) == 0
		}
	}
	return names, all, nil
}

// inspect returns the tables of the database at dsn, each with its quoted name,
// and the tables that names refer to. An index refers to its table, and names of
// nothing are skipped. It closes its connection, because a database with one
// cannot be used as a template.
func inspect(ctx context.Context, dsn string, names []string) (tables map[string]string, named []string, err error) {
	conn, err := pgx.Connect(ctx, dsn)
	if err != nil {
		return nil, nil, err
	}
	defer conn.Close(ctx)

	rows, err := conn.Query(ctx, `
		SELECT n.nspname || '.' || c.relname, pg_catalog.format('%I.%I', n.nspname, c.relname)
		FROM pg_catalog.pg_class c
		JOIN pg_catalog.pg_namespace n ON n.oid = c.relnamespace
		WHERE c.relkind IN ('r', 'p') AND n.nspname NOT IN ('pg_catalog', 'information_schema')`)
	if err != nil {
		return nil, nil, err
	}
	tables = map[string]string{}
	var table, quoted string
	if _, err := pgx.ForEachRow(rows, []any{&table, &quoted}, func() error {
		tables[table] = quoted
		return nil
	}); err != nil {
		return nil, nil, err
	}

	for _, name := range names {
		err := conn.QueryRow(ctx, `
			SELECT n.nspname || '.' || c.relname
			FROM pg_catalog.pg_class c
			JOIN pg_catalog.pg_namespace n ON n.oid = c.relnamespace
			WHERE c.oid = COALESCE(
				(SELECT indrelid FROM pg_catalog.pg_index WHERE indexrelid = pg_catalog.to_regclass($1)),
				pg_catalog.to_regclass($1))`, name).Scan(&table)
		if errors.Is(err, pgx.ErrNoRows) {
			continue
		}
		if err != nil {
			return nil, nil, fmt.Errorf("look up %s: %w", name, err)
		}
		if _, ok := tables[table]; ok { // not a view or a system table
			named = append(named, table)
		}
	}
	return tables, named, nil
}

// checkNames rejects a table of rows that the schema does not have.
func checkNames(rows map[string]int64, tables map[string]string) error {
	for _, table := range slices.Sorted(maps.Keys(rows)) {
		if _, ok := tables[table]; !ok {
			return fmt.Errorf("--rows names the unknown table %s; the schema has: %s",
				table, strings.Join(slices.Sorted(maps.Keys(tables)), ", "))
		}
	}
	return nil
}

// countRows returns the number of rows of each of the touched tables. A
// partitioned table counts the rows of its partitions.
func countRows(ctx context.Context, dsn string, touched []string, quoted map[string]string) (map[string]int64, error) {
	conn, err := pgx.Connect(ctx, dsn)
	if err != nil {
		return nil, err
	}
	defer conn.Close(ctx)

	counts := map[string]int64{}
	for _, table := range touched {
		var n int64
		if err := conn.QueryRow(ctx, "SELECT count(*) FROM "+quoted[table]).Scan(&n); err != nil {
			return nil, fmt.Errorf("%s: %w", table, err)
		}
		counts[table] = n
	}
	return counts, nil
}

// serverStateAt reads the server-wide state of server.
func serverStateAt(ctx context.Context, server *pg.Server) (serverState, error) {
	conn, err := pgx.Connect(ctx, server.DSN("postgres"))
	if err != nil {
		return nil, fmt.Errorf("read server-wide objects: %w", err)
	}
	defer conn.Close(ctx)
	return readServerState(ctx, conn)
}

// measure runs the migration on a fresh copy of template, named db, while
// queries hit the tables, and leaves the server as state says it was. It also
// returns what happened to the queries and the tables that got none.
func measure(ctx context.Context, server *pg.Server, db, template string, units []migration.Unit,
	state serverState, tables []string) (run observe.Run, stats load.Stats, skipped []string, err error) {
	if err = server.CreateDB(ctx, db, template); err != nil {
		return
	}
	// So that a checkpoint of the copying does not land in the measurement.
	if err = server.Psql(ctx, db, "CHECKPOINT;", nil); err != nil {
		err = fmt.Errorf("checkpoint: %w", err)
		return
	}
	if run, stats, skipped, err = migrateUnderLoad(ctx, server.DSN(db), units, tables); err != nil {
		return
	}
	if err = server.DropDB(ctx, db); err != nil {
		return
	}
	err = state.restore(ctx, server.DSN("postgres"))
	return
}

// migrateUnderLoad runs the migration on the database at dsn with traffic on the
// tables, if there are any. The traffic has stopped when it returns.
func migrateUnderLoad(ctx context.Context, dsn string, units []migration.Unit,
	tables []string) (run observe.Run, stats load.Stats, skipped []string, err error) {
	if len(tables) == 0 {
		run, err = observe.Migrate(ctx, dsn, units)
		return
	}
	traffic, err := load.Start(ctx, dsn, tables)
	if err != nil {
		err = fmt.Errorf("start the traffic: %w", err)
		return
	}
	defer func() { stats = traffic.Stop() }()
	skipped = traffic.Skipped()

	if err = pause(ctx, settle); err != nil {
		return
	}
	if run, err = observe.Migrate(ctx, dsn, units); err != nil {
		return
	}
	err = pause(ctx, settle)
	return
}

// pause waits for d, or until ctx is done.
func pause(ctx context.Context, d time.Duration) error {
	select {
	case <-ctx.Done():
		return ctx.Err()
	case <-time.After(d):
		return nil
	}
}

// failed turns the error of a measurement into a result if the migration caused
// it and production would have it too. Otherwise nothing was measured, and it
// returns an error.
func failed(cfg Config, err error) (estimate.Result, error) {
	var failure *observe.MigrationError
	if !errors.As(err, &failure) {
		return estimate.Result{}, err
	}
	if reason := onlyHere(failure); reason != "" {
		return estimate.Result{}, fmt.Errorf("%s\n%w", reason, failure)
	}
	result := estimate.Result{
		Migration: cfg.Name,
		Status:    estimate.StatusFails,
		MaxBlock:  cfg.MaxBlock,
		FailedSQL: failure.SQL,
		Error:     failure.Err.Error(),
	}
	var pgErr *pgconn.PgError
	if errors.As(failure, &pgErr) {
		result.FailedCode = pgErr.Code
	}
	switch {
	// 25001 is active_sql_transaction: the statement refuses to run in one.
	case result.FailedCode == "25001" && cfg.Tx == migration.TxSingle:
		result.Hint = "try --tx none"
	// With the queries of the traffic.
	case result.FailedCode == deadlockCode:
		result.Hint = deadlockHint
	}
	return result, nil
}

var (
	missingRole      = regexp.MustCompile(`^role "(.+)" does not exist$`)
	missingExtension = regexp.MustCompile(`^extension "(.+)" is not available$`)
	missingDatabase  = regexp.MustCompile(`^database ".+" does not exist$`)
)

// populateAdvice asks for the schema of the view because pg_dump empties the
// search_path at the start of its file.
const populateAdvice = "a schema dump has no data, so the materialized view is not populated here: " +
	"add a REFRESH MATERIALIZED VIEW of it, named with its schema, to the end of the --schema file"

// onlyHere returns why a migration that failed here can work in production, and
// what to do about it, or "" if it would fail there too. The causes are how it
// is run and what a schema dump does not carry. The messages are compared,
// because their SQLSTATEs cover much more. A view that the migration itself made
// or left without data has none in production either.
func onlyHere(failure *observe.MigrationError) string {
	var err *pgconn.PgError
	if !errors.As(failure, &err) {
		return ""
	}
	role := missingRole.FindStringSubmatch(err.Message)
	extension := missingExtension.FindStringSubmatch(err.Message)
	switch {
	// invalid_transaction_termination: only observe puts the statement in a
	// transaction.
	case err.Code == "2D000" && failure.Alone:
		return "a DO block or procedure with its own COMMIT cannot be measured: check the statement inside it on its own"
	// undefined_object, or invalid_parameter_value from SET ROLE.
	case role != nil && (err.Code == "42704" || err.Code == "22023"):
		return fmt.Sprintf(`the throwaway server has no role "%s": add CREATE ROLE %s; to the end of the --schema file`,
			role[1], pgx.Identifier{role[1]}.Sanitize())
	case extension != nil && err.Code == "0A000": // feature_not_supported
		return fmt.Sprintf(`the postgres image does not have the extension "%s", so this migration cannot be measured`,
			extension[1])
	case err.Code == "0A000" && err.Message == "CONCURRENTLY cannot be used when the materialized view is not populated" &&
		slices.ContainsFunc(failure.Unfilled, func(view string) bool { return mayRefresh(failure.SQL, view) }):
		return populateAdvice
	// object_not_in_prerequisite_state
	case err.Code == "55000" && slices.ContainsFunc(failure.Unfilled, func(view string) bool {
		return err.Message == fmt.Sprintf(`materialized view "%s" has not been populated`, view)
	}):
		return populateAdvice + ". That does not help if a lock that blocks is held while the view is read, " +
			"because materialized views have no size here"
	case err.Code == "0A000" && err.Message == "can only reindex the currently open database",
		err.Code == "3D000" && missingDatabase.MatchString(err.Message): // invalid_catalog_name
		return "the database has another name here, so a statement that names yours cannot be measured: " +
			"check the migration without it"
	}
	return ""
}

// mayRefresh reports whether sql refreshes a materialized view with this name,
// which has no schema, or is not a REFRESH and so hides which one it refreshes.
func mayRefresh(sql, view string) bool {
	if !strings.HasPrefix(strings.ToUpper(sql), "REFRESH") {
		return true
	}
	// It was parsed before it ran, and names only the view.
	names, _ := migration.TableNames(sql)
	return slices.ContainsFunc(names, func(name string) bool { return name == view || strings.HasSuffix(name, "."+view) })
}

// deadlockedTraffic returns the result of a run whose migration succeeded only
// because Postgres broke a deadlock by cancelling a query of the traffic, and
// whether there was such a deadlock. Which side is cancelled is chance, so the
// migration fails either way.
func deadlockedTraffic(cfg Config, run observe.Run, stats load.Stats) (estimate.Result, bool) {
	if stats.Deadlocks == 0 {
		return estimate.Result{}, false
	}
	result := estimate.Result{
		Migration:  cfg.Name,
		Status:     estimate.StatusFails,
		MaxBlock:   cfg.MaxBlock,
		FailedCode: deadlockCode,
		Error:      "deadlock detected: Postgres cancelled a query that changes the same rows",
		Hint:       deadlockHint,
	}
	for _, unit := range run.Units {
		if relocks := estimate.Relocks(unit); len(relocks) > 0 {
			result.FailedSQL = relocks[0].SQL
			break
		}
	}
	return result, true
}
