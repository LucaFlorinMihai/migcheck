// Package check runs a migration on throwaway databases with two volumes of
// data and reports whether it would block production.
package check

import (
	"context"
	"errors"
	"fmt"
	"io"
	"maps"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"

	"migcheck/internal/estimate"
	"migcheck/internal/migration"
	"migcheck/internal/observe"
	"migcheck/internal/pg"
)

const (
	defaultProdRows    = 10_000_000 // of a table that Config.Rows leaves out
	defaultSampleLarge = 1_000_000
	runsPerVolume      = 3

	baseDB  = "base" // the schema without data
	trialDB = "trial"
	runDB   = "run"

	dumpAdvice = "dump the schema with pg_dump --schema-only --no-owner --no-privileges"
)

// Config is what to check.
type Config struct {
	Name, Migration, Schema, Seed string           // Name for display, the rest are SQL text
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
	if cfg.Seed == "" {
		return none, errors.New("no seed: generating data is not supported yet, so pass --seed with SQL that inserts :rows rows")
	}
	if cfg.SampleLarge == 0 {
		cfg.SampleLarge = defaultSampleLarge
	}
	units, err := migration.Parse(cfg.Migration, cfg.Tx)
	if err != nil {
		return none, err
	}
	names, err := namesOutsideTx(units)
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

	say("trial run on empty tables")
	trial, err := measure(ctx, server, trialDB, baseDB, units)
	if err != nil {
		return failed(cfg, err)
	}
	touched := slices.Concat(trial.Tables(), named)
	slices.Sort(touched)
	touched = slices.Compact(touched)
	sizes, rows := plan(touched, cfg.Rows, cfg.SampleLarge)

	volumes := []*volume{
		{name: "small", rows: rows.Small},
		{name: "large", rows: rows.Large},
	}
	small, large := volumes[0], volumes[1]
	for _, v := range volumes {
		say("seeding the %s volume: %d rows", v.name, v.rows)
		if err := seed(ctx, server, v.name, cfg.Seed, v.rows); err != nil {
			return none, err
		}
		if v.loaded, err = countRows(ctx, server.DSN(v.name), touched, tables); err != nil {
			return none, fmt.Errorf("count the seeded rows: %w", err)
		}
	}
	if err := setLoaded(sizes, small.loaded, large.loaded); err != nil {
		return none, err
	}

	for _, v := range volumes {
		for n := range runsPerVolume {
			say("run %d of %d on the %s volume", n+1, runsPerVolume, v.name)
			run, err := measure(ctx, server, runDB, v.name, units)
			if err != nil {
				return failed(cfg, err)
			}
			v.runs = append(v.runs, run)
		}
	}

	return estimate.Evaluate(estimate.Input{
		Migration: cfg.Name,
		Small:     small.runs,
		Large:     large.runs,
		Sizes:     sizes,
		MaxBlock:  cfg.MaxBlock,
	}), nil
}

// volume is one of the two amounts of data that the migration is measured at.
type volume struct {
	name   string           // also of its template database
	rows   int64            // the :rows of the seed
	loaded map[string]int64 // the rows the seed really put in the touched tables
	runs   []observe.Run
}

// plan returns the production sizes of the touched tables and the numbers of
// rows to seed. The seed gets one number per volume for all tables, so the
// largest of them decides.
func plan(touched []string, given map[string]int64, sampleLarge int64) (map[string]estimate.Sizes, estimate.Sizes) {
	sizes := map[string]estimate.Sizes{}
	var largest int64
	for _, table := range touched {
		prod, ok := given[table]
		if !ok {
			prod = defaultProdRows
		}
		sizes[table] = estimate.Sizes{Prod: prod, Assumed: !ok}
		largest = max(largest, prod)
	}
	if len(touched) == 0 {
		largest = defaultProdRows
	}
	return sizes, estimate.SampleSizes(largest, sampleLarge)
}

// seed creates the template database db with rows rows of data.
func seed(ctx context.Context, server *pg.Server, db, sql string, rows int64) error {
	if err := server.CreateDB(ctx, db, baseDB); err != nil {
		return err
	}
	if err := server.Psql(ctx, db, sql, map[string]string{"rows": strconv.FormatInt(rows, 10)}); err != nil {
		return fmt.Errorf("seed: %w", err)
	}
	if err := server.Psql(ctx, db, "VACUUM ANALYZE;", nil); err != nil {
		return fmt.Errorf("vacuum: %w", err)
	}
	return nil
}

// setLoaded sets the small and large sizes of each table to the rows that were
// loaded. It rejects a table that did not grow and is smaller than in
// production: every duration would look constant.
func setLoaded(sizes map[string]estimate.Sizes, small, large map[string]int64) error {
	for _, table := range slices.Sorted(maps.Keys(sizes)) {
		size := sizes[table]
		size.Small, size.Large = small[table], large[table]
		if size.Small == size.Large && size.Large < size.Prod {
			return fmt.Errorf("the seed loaded %d rows into %s at both volumes, fewer than its %d rows in production, "+
				"so growth cannot be measured: insert :rows rows in the seed, or pass --rows %s=N with the real size of the table",
				size.Large, table, size.Prod, strings.TrimPrefix(table, "public."))
		}
		sizes[table] = size
	}
	return nil
}

// namesOutsideTx returns the relations named by the statements that run outside
// a transaction. Their locks are sampled, so a short one can be missed.
func namesOutsideTx(units []migration.Unit) ([]string, error) {
	var names []string
	for _, u := range units {
		if u.Tx {
			continue
		}
		for _, sql := range u.Statements {
			n, err := migration.RelationNames(sql)
			if err != nil {
				return nil, err
			}
			names = append(names, n...)
		}
	}
	return names, nil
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

// measure runs the migration on a fresh copy of template, named db.
func measure(ctx context.Context, server *pg.Server, db, template string, units []migration.Unit) (observe.Run, error) {
	var none observe.Run
	if err := server.CreateDB(ctx, db, template); err != nil {
		return none, err
	}
	// So that a checkpoint of the copying does not land in the measurement.
	if err := server.Psql(ctx, db, "CHECKPOINT;", nil); err != nil {
		return none, fmt.Errorf("checkpoint: %w", err)
	}
	run, err := observe.Migrate(ctx, server.DSN(db), units)
	if err != nil {
		return none, err
	}
	if err := server.DropDB(ctx, db); err != nil {
		return none, err
	}
	return run, nil
}

// failed turns the error of a measurement into a result if the migration caused
// it, and returns it as it is otherwise.
func failed(cfg Config, err error) (estimate.Result, error) {
	var failure *observe.MigrationError
	if !errors.As(err, &failure) {
		return estimate.Result{}, err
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
	// 25001 is active_sql_transaction: the statement refuses to run in one.
	if result.FailedCode == "25001" && cfg.Tx == migration.TxSingle {
		result.Hint = "try --tx none"
	}
	return result, nil
}
