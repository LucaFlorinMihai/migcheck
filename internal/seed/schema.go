// Package seed fills the tables of a schema with generated data, so that a
// migration can be measured without a seed from the user.
package seed

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"strings"

	"github.com/jackc/pgx/v5"
)

// ErrUnsupported means that the generator cannot make data for the schema, so
// the user has to bring a seed.
var ErrUnsupported = errors.New("cannot generate data")

// Table is a table of the schema.
type Table struct {
	Name    string // "public.orders"
	Columns []Column
	Keys    [][]string // primary and unique, the primary one first
	FKs     []ForeignKey

	ident       pgx.Identifier
	partitioned bool // or a partition
}

// Column is one column of a table.
type Column struct {
	Name, Type string // Type as format_type writes it, "numeric(10,2)"
	MaxLen     int    // of char and varchar, 0 if unlimited
	Generated  bool   // computed by Postgres from other columns
}

// ForeignKey is a reference from columns of a table to columns of another, or
// of the same one.
type ForeignKey struct {
	Columns    []string
	RefTable   string
	RefColumns []string
}

// unsupported returns an ErrUnsupported about a table and, if column is not "",
// one of its columns.
func unsupported(table, column, format string, args ...any) error {
	where := "table " + table
	if column != "" {
		where += ", column " + column
	}
	return fmt.Errorf("%w for %s: %s; pass --seed with SQL that fills the tables",
		ErrUnsupported, where, fmt.Sprintf(format, args...))
}

// ReadSchema returns the tables of the database, sorted by schema and name.
func ReadSchema(ctx context.Context, conn *pgx.Conn) ([]Table, error) {
	var tables []Table
	byOID := map[uint32]int{}
	var oid, refOID uint32

	rows, err := conn.Query(ctx, `
		SELECT c.oid, n.nspname, c.relname, c.relkind = 'p' OR c.relispartition
		FROM pg_catalog.pg_class c
		JOIN pg_catalog.pg_namespace n ON n.oid = c.relnamespace
		WHERE c.relkind IN ('r', 'p') AND n.nspname NOT IN ('pg_catalog', 'information_schema')
		ORDER BY n.nspname, c.relname`)
	if err != nil {
		return nil, fmt.Errorf("read tables: %w", err)
	}
	var schema, name string
	var partitioned bool
	if _, err := pgx.ForEachRow(rows, []any{&oid, &schema, &name, &partitioned}, func() error {
		byOID[oid] = len(tables)
		tables = append(tables, Table{
			Name:        schema + "." + name,
			ident:       pgx.Identifier{schema, name},
			partitioned: partitioned,
		})
		return nil
	}); err != nil {
		return nil, fmt.Errorf("read tables: %w", err)
	}

	rows, err = conn.Query(ctx, `
		SELECT attrelid, attname, pg_catalog.format_type(atttypid, atttypmod),
			CASE WHEN atttypid IN ('pg_catalog.varchar'::regtype, 'pg_catalog.bpchar'::regtype) AND atttypmod > 4
				THEN atttypmod - 4 ELSE 0 END,
			attgenerated <> ''
		FROM pg_catalog.pg_attribute
		WHERE attnum > 0 AND NOT attisdropped
		ORDER BY attrelid, attnum`)
	if err != nil {
		return nil, fmt.Errorf("read columns: %w", err)
	}
	var column Column
	if _, err := pgx.ForEachRow(rows, []any{&oid, &column.Name, &column.Type, &column.MaxLen, &column.Generated}, func() error {
		if i, ok := byOID[oid]; ok {
			tables[i].Columns = append(tables[i].Columns, column)
		}
		return nil
	}); err != nil {
		return nil, fmt.Errorf("read columns: %w", err)
	}

	// Partial indexes and indexes on expressions are left to Postgres to check.
	rows, err = conn.Query(ctx, `
		SELECT i.indrelid, pg_catalog.array_agg(a.attname::text ORDER BY k.n)
		FROM pg_catalog.pg_index i
		CROSS JOIN LATERAL pg_catalog.unnest(i.indkey) WITH ORDINALITY k(attnum, n)
		LEFT JOIN pg_catalog.pg_attribute a ON a.attrelid = i.indrelid AND a.attnum = k.attnum
		WHERE i.indisunique AND i.indpred IS NULL AND k.n <= i.indnkeyatts
		GROUP BY i.indrelid, i.indexrelid, i.indisprimary
		HAVING pg_catalog.bool_and(k.attnum <> 0)
		ORDER BY i.indrelid, i.indisprimary DESC, i.indexrelid`)
	if err != nil {
		return nil, fmt.Errorf("read keys: %w", err)
	}
	var key []string
	if _, err := pgx.ForEachRow(rows, []any{&oid, &key}, func() error {
		if i, ok := byOID[oid]; ok {
			tables[i].Keys = append(tables[i].Keys, slices.Clone(key))
		}
		return nil
	}); err != nil {
		return nil, fmt.Errorf("read keys: %w", err)
	}

	// conparentid leaves out the copies that partitions get.
	rows, err = conn.Query(ctx, `
		SELECT c.conrelid, c.confrelid,
			ARRAY(SELECT a.attname::text FROM pg_catalog.unnest(c.conkey) WITH ORDINALITY k(attnum, n)
				JOIN pg_catalog.pg_attribute a ON a.attrelid = c.conrelid AND a.attnum = k.attnum ORDER BY k.n),
			ARRAY(SELECT a.attname::text FROM pg_catalog.unnest(c.confkey) WITH ORDINALITY k(attnum, n)
				JOIN pg_catalog.pg_attribute a ON a.attrelid = c.confrelid AND a.attnum = k.attnum ORDER BY k.n)
		FROM pg_catalog.pg_constraint c
		WHERE c.contype = 'f' AND c.conparentid = 0
		ORDER BY c.conrelid, c.conname`)
	if err != nil {
		return nil, fmt.Errorf("read foreign keys: %w", err)
	}
	var columns, refColumns []string
	if _, err := pgx.ForEachRow(rows, []any{&oid, &refOID, &columns, &refColumns}, func() error {
		i, ok := byOID[oid]
		ref, known := byOID[refOID]
		if ok && known {
			tables[i].FKs = append(tables[i].FKs, ForeignKey{
				Columns:    slices.Clone(columns),
				RefTable:   tables[ref].Name,
				RefColumns: slices.Clone(refColumns),
			})
		}
		return nil
	}); err != nil {
		return nil, fmt.Errorf("read foreign keys: %w", err)
	}
	return tables, nil
}

// Select returns the touched tables and the tables that they refer to through
// foreign keys, each after the ones it refers to.
func Select(tables []Table, touched []string) ([]Table, error) {
	byName := map[string]Table{}
	for _, t := range tables {
		byName[t.Name] = t
	}
	var selected []Table
	var path []string // of the references being followed
	done := map[string]bool{}
	var add func(name string) error
	add = func(name string) error {
		if done[name] {
			return nil
		}
		if i := slices.Index(path, name); i >= 0 {
			return unsupported(name, "", "its foreign keys form a cycle: %s",
				strings.Join(append(path[i:], name), " -> "))
		}
		t, ok := byName[name]
		if !ok {
			return fmt.Errorf("the schema has no table %s", name)
		}
		if t.partitioned {
			return unsupported(name, "", "partitioned tables and partitions are not supported")
		}
		path = append(path, name)
		for _, fk := range t.FKs {
			if fk.RefTable != name {
				if err := add(fk.RefTable); err != nil {
					return err
				}
			}
		}
		path = path[:len(path)-1]
		done[name] = true
		selected = append(selected, t)
		return nil
	}
	for _, name := range slices.Sorted(slices.Values(touched)) {
		if err := add(name); err != nil {
			return nil, err
		}
	}
	return selected, nil
}
