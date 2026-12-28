package load

import (
	"context"
	"fmt"
	"math/rand/v2"
	"strings"
	"sync"
	"sync/atomic"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
)

// keyCount is how many rows of a table the queries are about.
const keyCount = 1000

// Traffic is the queries that are being sent to a database.
type Traffic struct {
	pool    *pgxpool.Pool
	targets []target
	skipped []string
	next    atomic.Uint64 // number of the next query
	stop    chan struct{}
	done    chan Stats // gets the Stats when the last query has returned
}

// target is a table that gets queries.
type target struct {
	read  string
	write string  // "" if the table has no column to write
	keys  [][]any // primary keys of existing rows, as text, in random order
}

// Start sends Rate queries a second to the tables, named as "public.orders", of
// the database at dsn until Stop is called or ctx is done. Reads of one row by
// its primary key alternate with writes that change no value. Tables without
// rows get none, and neither do tables without a primary key. It returns once
// the connections are open.
func Start(ctx context.Context, dsn string, tables []string) (_ *Traffic, err error) {
	config, err := pgxpool.ParseConfig(dsn)
	if err != nil {
		return nil, fmt.Errorf("connect: %w", err)
	}
	config.MaxConns = MaxConns
	// No prepared statements: the migration changes the tables. This mode sends
	// the keys as quoted literals without a type, which still fit a key whose
	// type the migration has changed.
	config.ConnConfig.DefaultQueryExecMode = pgx.QueryExecModeSimpleProtocol
	// The changes of the traffic must not be counted as those of the migration.
	config.ConnConfig.RuntimeParams["track_counts"] = "off"
	pool, err := pgxpool.NewWithConfig(ctx, config)
	if err != nil {
		return nil, fmt.Errorf("connect: %w", err)
	}
	defer func() {
		if err != nil {
			pool.Close()
		}
	}()

	t := &Traffic{pool: pool, stop: make(chan struct{}), done: make(chan Stats, 1)}
	for _, table := range tables {
		if err := t.add(ctx, table); err != nil {
			return nil, fmt.Errorf("read %s: %w", table, err)
		}
	}
	if len(t.targets) == 0 {
		t.done <- Stats{}
		return t, nil
	}
	if err := openConns(ctx, pool); err != nil {
		return nil, fmt.Errorf("connect: %w", err)
	}
	go func() { t.done <- OpenLoop(ctx, t.stop, Rate, DelayedAfter, t.query) }()
	return t, nil
}

// Skipped returns the tables with rows that get no queries because they have no
// primary key.
func (t *Traffic) Skipped() []string { return t.skipped }

// Stop sends no more queries, waits for the ones in flight and closes the
// connections. It must be called once.
func (t *Traffic) Stop() Stats {
	close(t.stop)
	stats := <-t.done
	t.pool.Close()
	return stats
}

// add makes table a target if it can get queries.
func (t *Traffic) add(ctx context.Context, table string) error {
	var name, column string // quoted, like the columns of the key
	var key []string
	err := t.pool.QueryRow(ctx, `
		SELECT pg_catalog.format('%I.%I', n.nspname, c.relname),
			ARRAY(SELECT pg_catalog.quote_ident(a.attname)
				FROM pg_catalog.unnest(i.indkey) WITH ORDINALITY k(attnum, n)
				JOIN pg_catalog.pg_attribute a ON a.attrelid = c.oid AND a.attnum = k.attnum
				WHERE k.n <= i.indnkeyatts
				ORDER BY k.n),
			COALESCE((SELECT pg_catalog.quote_ident(a.attname)
				FROM pg_catalog.pg_attribute a
				WHERE a.attrelid = c.oid AND a.attnum > 0 AND NOT a.attisdropped
					AND a.attgenerated = '' AND a.attidentity = ''
					AND NOT COALESCE(a.attnum = ANY ((i.indkey::int2[])[0:i.indnkeyatts - 1]), false)
				ORDER BY a.attnum
				LIMIT 1), '')
		FROM pg_catalog.pg_class c
		JOIN pg_catalog.pg_namespace n ON n.oid = c.relnamespace
		LEFT JOIN pg_catalog.pg_index i ON i.indrelid = c.oid AND i.indisprimary
		WHERE c.relkind IN ('r', 'p') AND n.nspname || '.' || c.relname = $1`, table).Scan(&name, &key, &column)
	if err != nil {
		return err
	}

	var filled bool
	if err := t.pool.QueryRow(ctx, "SELECT EXISTS (SELECT FROM "+name+")").Scan(&filled); err != nil {
		return err
	}
	switch {
	case !filled:
		return nil
	case len(key) == 0:
		t.skipped = append(t.skipped, table)
		return nil
	}

	keys, err := readKeys(ctx, t.pool, name, key)
	if err != nil {
		return err
	}
	conditions := make([]string, len(key))
	for i, c := range key {
		conditions[i] = fmt.Sprintf("%s = $%d", c, i+1)
	}
	where := " WHERE " + strings.Join(conditions, " AND ")
	target := target{read: "SELECT 1 FROM " + name + where, keys: keys}
	if column != "" {
		target.write = "UPDATE " + name + " SET " + column + " = " + column + where
	}
	t.targets = append(t.targets, target)
	return nil
}

// readKeys returns the primary keys of keyCount rows, or of all if there are
// fewer, that are evenly spread over the table in the order of the key. The same
// rows give the same keys in the same order, which is a random one, so that even
// a few queries are spread over the table.
func readKeys(ctx context.Context, pool *pgxpool.Pool, table string, key []string) ([][]any, error) {
	columns := make([]string, len(key))
	aliases := make([]string, len(key))
	for i, c := range key {
		aliases[i] = fmt.Sprintf("k%d", i)
		columns[i] = c + " AS " + aliases[i]
	}
	rows, err := pool.Query(ctx, fmt.Sprintf(`
		SELECT %s::text FROM (
			SELECT %s, pg_catalog.row_number() OVER (ORDER BY %s) AS n, pg_catalog.count(*) OVER () AS total
			FROM %s) s
		WHERE n * %d / total > (n - 1) * %d / total
		ORDER BY n`,
		strings.Join(aliases, "::text, "), strings.Join(columns, ", "), strings.Join(key, ", "), table, keyCount, keyCount))
	if err != nil {
		return nil, err
	}
	keys, err := pgx.CollectRows(rows, func(row pgx.CollectableRow) ([]any, error) { return row.Values() })
	if err != nil {
		return nil, err
	}
	random := rand.New(rand.NewPCG(1, 2))
	random.Shuffle(len(keys), func(i, j int) { keys[i], keys[j] = keys[j], keys[i] })
	return keys, nil
}

// openConns opens all the connections of pool, so that opening them does not
// delay a query.
func openConns(ctx context.Context, pool *pgxpool.Pool) error {
	conns := make([]*pgxpool.Conn, MaxConns)
	errs := make([]error, MaxConns)
	var wg sync.WaitGroup
	for i := range conns {
		wg.Go(func() { conns[i], errs[i] = pool.Acquire(ctx) })
	}
	wg.Wait()
	var failed error
	for i, conn := range conns {
		if conn != nil {
			conn.Release()
		}
		if failed == nil {
			failed = errs[i]
		}
	}
	return failed
}

// query sends one query. The tables take turns, and each alternates between
// reads and writes.
func (t *Traffic) query(ctx context.Context) error {
	n := t.next.Add(1) - 1
	tables := uint64(len(t.targets))
	target := t.targets[n%tables]
	turn := n / tables
	sql := target.read
	if turn%2 == 1 && target.write != "" {
		sql = target.write
	}
	_, err := t.pool.Exec(ctx, sql, target.keys[turn/2%uint64(len(target.keys))]...)
	return err
}
