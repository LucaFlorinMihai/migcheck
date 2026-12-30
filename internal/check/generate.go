package check

// What check does only without a seed, with data generated from the schema.

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"maps"
	"slices"

	"github.com/jackc/pgx/v5"

	"github.com/LucaFlorinMihai/migcheck/internal/estimate"
	"github.com/LucaFlorinMihai/migcheck/internal/migration"
	"github.com/LucaFlorinMihai/migcheck/internal/observe"
	"github.com/LucaFlorinMihai/migcheck/internal/pg"
	"github.com/LucaFlorinMihai/migcheck/internal/report"
	"github.com/LucaFlorinMihai/migcheck/internal/seed"
)

// generatedRows returns the rows to generate in each of tables at the two
// volumes. Each table has the volumes of its own production size.
func generatedRows(tables []seed.Table, given map[string]int64, sampleLarge int64) (small, large map[string]int64) {
	small, large = map[string]int64{}, map[string]int64{}
	for _, table := range tables {
		prod, _ := prodRows(given, table.Name)
		sizes := estimate.SampleSizes(prod, sampleLarge)
		small[table.Name], large[table.Name] = sizes.Small, sizes.Large
	}
	return small, large
}

// generateVolume creates the template database db with generated data.
func generateVolume(ctx context.Context, server *pg.Server, db string, tables []seed.Table, rows map[string]int64) error {
	if err := server.CreateDB(ctx, db, baseDB); err != nil {
		return err
	}
	conn, err := pgx.Connect(ctx, server.DSN(db))
	if err != nil {
		return err
	}
	defer conn.Close(ctx)
	if err := seed.Fill(ctx, conn, tables, rows); err != nil {
		return err
	}
	return vacuum(ctx, server, db)
}

// readSchema reads the tables of the database at dsn. It closes its connection,
// because a database with one cannot be used as a template.
func readSchema(ctx context.Context, dsn string) ([]seed.Table, error) {
	conn, err := pgx.Connect(ctx, dsn)
	if err != nil {
		return nil, err
	}
	defer conn.Close(ctx)
	return seed.ReadSchema(ctx, conn)
}

// rejectsData reports whether a migration failed because of the values in the
// tables.
func rejectsData(err error) bool {
	var failure *observe.MigrationError
	return errors.As(err, &failure) && seed.RejectsRows(failure)
}

// checkChanges compares what the statements that change data did to the
// generated rows with what they can be expected to do in production. Matching
// too few rows can only make a statement look faster than it is, so a verdict
// that the migration blocks stands, but one that it does not cannot be trusted
// for a table with more than cfg.SampleLarge rows in production: that is an
// error. Otherwise a change of less than all rows gets a warning. runs are the
// ones at the large volume, where the tables held the rows of held.
func checkChanges(runs []observe.Run, held map[string]int64, cfg Config, status estimate.Status) (warnings []string, err error) {
	large := func(table string) bool {
		prod, _ := prodRows(cfg.Rows, table)
		return prod > cfg.SampleLarge
	}
	warn := func(warning string) {
		if !slices.Contains(warnings, warning) {
			warnings = append(warnings, warning)
		}
	}
	const advice = "pass --seed with SQL that inserts matching rows"
	share := func(rows int64, table string) string {
		return fmt.Sprintf("changed %s of %s generated rows in %s",
			report.FormatRows(rows), report.FormatRows(held[table]), table)
	}
	const assumption = "; the estimate assumes production matches the same share"
	// judge applies the rule for a statement that changed rows of table.
	judge := func(sql, table string, rows int64) error {
		switch {
		case rows >= held[table]: // all of them
		case rows*10 < held[table] && large(table) && status == estimate.StatusOK:
			return fmt.Errorf("%q %s, too few to measure it: %s", sql, share(rows, table), advice)
		default:
			warn(share(rows, table) + assumption)
		}
		return nil
	}

	for u, unit := range runs[0].Units {
		for i, s := range unit.Statements {
			changed := map[string]int64{} // the most of any run
			for _, run := range runs {
				for table, rows := range run.Units[u].Statements[i].Changed {
					changed[table] = max(changed[table], rows)
				}
			}

			_, hidden, err := migration.DataChanges(s.SQL)
			if err != nil {
				return nil, err
			}
			if hidden {
				// The block does not say which tables it means to change.
				for _, table := range slices.Sorted(maps.Keys(changed)) {
					if err := judge(s.SQL, table, changed[table]); err != nil {
						return nil, err
					}
				}
				if len(changed) == 0 {
					if status == estimate.StatusOK && slices.ContainsFunc(slices.Collect(maps.Keys(held)), large) {
						return nil, fmt.Errorf("%q changed no generated row, so its UPDATE, DELETE or MERGE was not measured: %s",
							s.SQL, advice)
					}
					warn(fmt.Sprintf("%q changed no generated row, so its UPDATE, DELETE or MERGE was not measured", s.SQL))
				}
			}

			for _, target := range s.Targets {
				// Of the tables behind a view, the one that changed.
				table := slices.MaxFunc(target, func(a, b string) int {
					return cmp.Or(cmp.Compare(changed[a], changed[b]), cmp.Compare(held[a], held[b]))
				})
				if err := judge(s.SQL, table, changed[table]); err != nil {
					return nil, err
				}
			}
		}
	}
	return warnings, nil
}
