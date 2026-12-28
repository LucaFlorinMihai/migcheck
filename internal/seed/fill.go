package seed

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"math"
	"regexp"
	"slices"
	"strings"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
)

// Dates and times cover the ten years before 2026, so that a migration that
// filters on them finds its share of the rows. Row g is g times the step back
// from 2026, around the ten years. A step has no factor in common with the
// span, so values do not repeat before the span is used up, and it is near the
// golden ratio of it, so that even a few rows are spread evenly.
const (
	spanDays, stepDays       = 3653, 2257
	spanSeconds, stepSeconds = spanDays * 86400, 195063397
)

var typeModifier = regexp.MustCompile(`\([^)]*\)`)

// Fill inserts rows[t.Name] rows into each table of tables, which are in the
// order of Select. The values depend only on the number of the row. Triggers do
// not run and foreign keys are not checked, so the values satisfy them by
// construction.
func Fill(ctx context.Context, conn *pgx.Conn, tables []Table, rows map[string]int64) error {
	g := generator{tables: map[string]Table{}, rows: rows, strides: map[string][]int64{}}
	for _, t := range tables {
		g.tables[t.Name] = t
	}
	// All of it is planned first, so that a schema that cannot be filled is
	// refused before the work of filling.
	inserts := make([]string, len(tables))
	for i, t := range tables {
		if rows[t.Name] == 0 {
			continue
		}
		var err error
		if inserts[i], err = g.insert(t); err != nil {
			return err
		}
	}

	tx, err := conn.Begin(ctx)
	if err != nil {
		return err
	}
	defer tx.Rollback(ctx) // does nothing after Commit
	if _, err := tx.Exec(ctx, "SET LOCAL session_replication_role = replica"); err != nil {
		return err
	}
	for i, t := range tables {
		if inserts[i] == "" {
			continue
		}
		if _, err := tx.Exec(ctx, inserts[i]); err != nil {
			return insertError(t, err)
		}
		if err := checkDeferrable(ctx, tx, t); err != nil {
			return insertError(t, err)
		}
		if err := alignSequences(ctx, tx, t); err != nil {
			return fmt.Errorf("set the sequences of %s: %w", t.Name, err)
		}
	}
	return tx.Commit(ctx)
}

// RejectsRows reports whether err is Postgres rejecting rows for what is in
// them: too many of them for a subquery or MERGE (class 21), a data exception
// (class 22) or a broken constraint (class 23).
func RejectsRows(err error) bool {
	var pgErr *pgconn.PgError
	return errors.As(err, &pgErr) && slices.Contains([]string{"21", "22", "23"}, pgErr.Code[:min(len(pgErr.Code), 2)])
}

// insertError says that the generated rows are at fault if Postgres rejects
// them.
func insertError(t Table, err error) error {
	var pgErr *pgconn.PgError
	if errors.As(err, &pgErr) && RejectsRows(err) {
		return unsupported(t.Name, pgErr.ColumnName, "the generated rows are rejected: %s (SQLSTATE %s)",
			pgErr.Message, pgErr.Code)
	}
	return fmt.Errorf("fill %s: %w", t.Name, err)
}

// checkDeferrable rebuilds the indexes of the deferrable constraints of t.
// Postgres checks those with triggers, which do not run during the fill, but
// building the index checks them too.
func checkDeferrable(ctx context.Context, tx pgx.Tx, t Table) error {
	rows, err := tx.Query(ctx, `
		SELECT pg_catalog.format('%I.%I', n.nspname, c.relname)
		FROM pg_catalog.pg_index i
		JOIN pg_catalog.pg_class c ON c.oid = i.indexrelid
		JOIN pg_catalog.pg_namespace n ON n.oid = c.relnamespace
		WHERE i.indrelid = $1::regclass AND NOT i.indimmediate`, t.ident.Sanitize())
	if err != nil {
		return err
	}
	indexes, err := pgx.CollectRows(rows, pgx.RowTo[string])
	if err != nil {
		return err
	}
	for _, index := range indexes {
		if _, err := tx.Exec(ctx, "REINDEX INDEX "+index); err != nil {
			return err
		}
	}
	return nil
}

// alignSequences moves the sequences of serial and identity columns past the
// inserted values, so that later inserts do not collide with them.
func alignSequences(ctx context.Context, tx pgx.Tx, t Table) error {
	for _, c := range t.Columns {
		switch baseType(c) {
		case "smallint", "integer", "bigint", "numeric":
		default:
			continue
		}
		var sequence *string
		if err := tx.QueryRow(ctx, "SELECT pg_catalog.pg_get_serial_sequence($1, $2)",
			t.ident.Sanitize(), c.Name).Scan(&sequence); err != nil {
			return err
		}
		if sequence == nil {
			continue
		}
		// A descending sequence stays away from the values, which are positive.
		query := fmt.Sprintf(`
			SELECT pg_catalog.setval(s.seqrelid, GREATEST(m.value, s.seqmin))
			FROM pg_catalog.pg_sequence s, (SELECT pg_catalog.max(%s)::bigint AS value FROM %s) m
			WHERE s.seqrelid = $1::regclass AND s.seqincrement > 0 AND m.value <= s.seqmax`,
			pgx.Identifier{c.Name}.Sanitize(), t.ident.Sanitize())
		if _, err := tx.Exec(ctx, query, *sequence); err != nil {
			return err
		}
	}
	return nil
}

// generator writes the SQL that fills tables.
type generator struct {
	tables  map[string]Table
	rows    map[string]int64
	strides map[string][]int64 // of the foreign keys of each table, see stridesOf
}

// insert returns the statement that fills t, which gets at least one row.
func (g *generator) insert(t Table) (string, error) {
	rows := g.rows[t.Name]
	for _, fk := range t.FKs {
		if err := g.checkForeignKey(t, fk); err != nil {
			return "", err
		}
	}
	strides, err := g.stridesOf(t)
	if err != nil {
		return "", err
	}
	g.strides[t.Name] = strides
	if err := checkKeys(t, rows); err != nil {
		return "", err
	}

	var names, values []string
	for _, c := range t.Columns {
		if c.Generated {
			continue
		}
		value, err := g.value(t, c.Name, "g", nil)
		if err != nil {
			return "", err
		}
		names = append(names, pgx.Identifier{c.Name}.Sanitize())
		values = append(values, value)
	}
	into := t.ident.Sanitize()
	if len(names) > 0 {
		into += " (" + strings.Join(names, ", ") + ")"
	}
	return fmt.Sprintf("INSERT INTO %s OVERRIDING SYSTEM VALUE SELECT %s FROM pg_catalog.generate_series(1::bigint, %d::bigint) AS g",
		into, strings.Join(values, ", "), rows), nil
}

// checkForeignKey refuses a reference that the values cannot satisfy.
func (g *generator) checkForeignKey(t Table, fk ForeignKey) error {
	parent := g.tables[fk.RefTable]
	for i, name := range fk.Columns {
		child, referred := t.column(name), parent.column(fk.RefColumns[i])
		if child.Generated || referred.Generated {
			return unsupported(t.Name, name, "foreign keys on generated columns are not supported")
		}
		if !holds(child, referred) {
			return unsupported(t.Name, name, "it is %s and refers to %s.%s, which is %s, so it may not hold the same values",
				child.Type, fk.RefTable, referred.Name, referred.Type)
		}
	}
	if g.rows[fk.RefTable] == 0 {
		return unsupported(t.Name, fk.Columns[0], "it refers to %s, which is empty", fk.RefTable)
	}
	return nil
}

// holds reports whether child takes the values generated for parent unchanged.
// Other types may round or cut them into values that parent does not have.
func holds(child, parent Column) bool {
	isInteger := func(c Column) bool { return c.Type == "integer" || c.Type == "bigint" }
	isText := func(c Column) bool {
		return slices.Contains([]string{"text", "character varying", "character"}, baseType(c))
	}
	switch {
	case child.Type == parent.Type:
		return true
	case isInteger(child) && isInteger(parent):
		return true // the values are row numbers, which fit both
	}
	// A MaxLen of 0 is no limit.
	return isText(child) && isText(parent) &&
		(child.MaxLen == 0 || parent.MaxLen > 0 && child.MaxLen >= parent.MaxLen)
}

// stridesOf decides which row of its parent each row of t refers to, for each
// foreign key: row g refers to row ((g-1) / stride) % parentRows + 1. The stride
// is 1, except in a key that is made of several foreign keys, where they count
// like the digits of a number, so that no combination repeats.
func (g *generator) stridesOf(t Table) ([]int64, error) {
	strides := make([]int64, len(t.FKs))
	// The foreign keys of each key that is made of nothing else.
	var keys [][]int
	var columns [][]string
	for _, key := range t.Keys {
		var fks []int
		covered := true
		for _, name := range key {
			i := slices.IndexFunc(t.FKs, func(fk ForeignKey) bool { return slices.Contains(fk.Columns, name) })
			if i < 0 {
				covered = false
				break
			}
			if !slices.Contains(fks, i) {
				fks = append(fks, i)
			}
		}
		if covered {
			keys = append(keys, fks)
			columns = append(columns, key)
		}
	}
	order := make([]int, len(keys))
	for i := range order {
		order[i] = i
	}
	// A key with fewer foreign keys leaves less choice, so it goes first.
	slices.SortStableFunc(order, func(a, b int) int { return cmp.Compare(len(keys[a]), len(keys[b])) })

	rows := g.rows[t.Name]
	for _, k := range order {
		combinations := int64(1)
		var parents []string
		for _, i := range keys[k] {
			if strides[i] == 0 {
				strides[i] = combinations
			}
			parent := g.rows[t.FKs[i].RefTable]
			parents = append(parents, fmt.Sprintf("%s (%d rows)", t.FKs[i].RefTable, parent))
			if combinations > math.MaxInt64/parent {
				combinations = math.MaxInt64
			} else {
				combinations *= parent
			}
		}
		if rows > combinations {
			column := ""
			if len(columns[k]) == 1 {
				column = columns[k][0]
			}
			return nil, unsupported(t.Name, column, "%d rows need distinct values of (%s), and %s allow only %d",
				rows, strings.Join(columns[k], ", "), strings.Join(parents, " and "), combinations)
		}
	}
	for i := range strides {
		strides[i] = max(strides[i], 1)
	}
	return strides, nil
}

// checkKeys refuses a key of one column whose type does not have enough values.
// Keys of several columns are left to Postgres to check.
func checkKeys(t Table, rows int64) error {
	for _, key := range t.Keys {
		if len(key) != 1 || slices.ContainsFunc(t.FKs, func(fk ForeignKey) bool { return slices.Contains(fk.Columns, key[0]) }) {
			continue
		}
		c := t.column(key[0])
		if c.Generated {
			continue
		}
		if _, distinct, ok := expression(c, "g"); ok && rows > distinct {
			return unsupported(t.Name, c.Name, "a unique %s column holds only %d distinct generated values, and the table gets %d rows",
				c.Type, distinct, rows)
		}
	}
	return nil
}

// value returns the expression for a column of the row of t whose number is the
// SQL expression row. A column of a foreign key gets the value of the row of the
// parent that it refers to. seen holds the columns that led here.
func (g *generator) value(t Table, column, row string, seen []string) (string, error) {
	id := t.Name + "\x00" + column
	if slices.Contains(seen, id) {
		return "", unsupported(t.Name, column, "its foreign keys lead back to itself")
	}
	seen = append(seen, id)

	referred := ""
	for i, fk := range t.FKs {
		j := slices.Index(fk.Columns, column)
		if j < 0 {
			continue
		}
		stride := g.strides[t.Name][i]
		// With a stride of 1 a row of a table that refers to itself refers to
		// itself, so a column that refers to itself can take any value.
		if fk.RefTable == t.Name && fk.RefColumns[j] == column && stride == 1 {
			continue
		}
		parent := g.tables[fk.RefTable]
		index := cycle(row, g.rows[fk.RefTable])
		if stride > 1 {
			index = fmt.Sprintf("(((%s - 1) / %d) %% %d + 1)", row, stride, g.rows[fk.RefTable])
		}
		value, err := g.value(parent, fk.RefColumns[j], index, seen)
		if err != nil {
			return "", err
		}
		if referred != "" && value != referred {
			return "", unsupported(t.Name, column, "it is in several foreign keys that need different values")
		}
		referred = value
	}
	if referred != "" {
		return referred, nil
	}

	c := t.column(column)
	value, _, ok := expression(c, row)
	if !ok {
		return "", unsupported(t.Name, column, "type %s is not supported", c.Type)
	}
	return value, nil
}

func (t Table) column(name string) Column {
	i := slices.IndexFunc(t.Columns, func(c Column) bool { return c.Name == name })
	return t.Columns[i]
}

// baseType returns the type of c without its length or precision.
func baseType(c Column) string {
	return typeModifier.ReplaceAllString(c.Type, "")
}

// expression returns the SQL expression for the value of c in the row whose
// number is the expression row, and how many rows get distinct values. It
// reports false for a type that is not supported. Numbers are more than 0,
// because many columns have a CHECK that wants that.
func expression(c Column, row string) (value string, distinct int64, ok bool) {
	const unlimited = math.MaxInt64
	switch kind := baseType(c); kind {
	case "smallint":
		return cycle(row, math.MaxInt16) + "::smallint", math.MaxInt16, true
	case "integer":
		return cycle(row, math.MaxInt32) + "::integer", math.MaxInt32, true
	case "bigint":
		return row, unlimited, true
	case "numeric":
		// Nine digits are plenty, and fewer if the column holds fewer.
		precision, scale := 9, 2
		if n, _ := fmt.Sscanf(c.Type, "numeric(%d,%d)", &precision, &scale); n == 2 {
			precision = min(precision, 9)
		}
		distinct = int64(math.Pow10(precision)) - 1 // the largest number of so many digits
		return fmt.Sprintf("(%s::numeric * 1e%d)", cycle(row, distinct), -scale), distinct, true
	case "real":
		return row + "::real", 1 << 24, true
	case "double precision":
		return row + "::double precision", unlimited, true
	case "boolean":
		return fmt.Sprintf("(%s %% 2 = 0)", row), 2, true
	case "text", "character varying", "character":
		value = fmt.Sprintf("(%s::text || '-' || pg_catalog.md5(%s::text))", row, row)
		distinct = unlimited
		if c.MaxLen > 0 {
			value = fmt.Sprintf(`pg_catalog."left"(%s, %d)`, value, c.MaxLen)
			// The number of the row survives the cut if its digits fit.
			if c.MaxLen < 19 {
				distinct = int64(math.Pow10(c.MaxLen)) - 1
			}
		}
		return value, distinct, true
	case "uuid":
		return fmt.Sprintf("pg_catalog.md5(%s::text)::uuid", row), unlimited, true
	case "date":
		return fmt.Sprintf("(date '2026-01-01' - (1 + %s)::integer)", spread(row, spanDays, stepDays)), spanDays, true
	case "timestamp without time zone":
		return fmt.Sprintf("(timestamp '2026-01-01 00:00:00' - %s * interval '1 second')",
			spread(row, spanSeconds, stepSeconds)), spanSeconds, true
	case "timestamp with time zone":
		return fmt.Sprintf("(timestamptz '2026-01-01 00:00:00+00' - %s * interval '1 second')",
			spread(row, spanSeconds, stepSeconds)), spanSeconds, true
	case "json", "jsonb":
		return fmt.Sprintf("pg_catalog.json_build_object('id', %s)::%s", row, kind), unlimited, true
	case "bytea":
		return fmt.Sprintf("pg_catalog.decode(pg_catalog.md5(%s::text), 'hex')", row), unlimited, true
	}
	return "", 0, false
}

// cycle returns the expression that counts the rows from 1 to n, over and over.
func cycle(row string, n int64) string {
	return fmt.Sprintf("((%s - 1) %% %d + 1)", row, n)
}

// spread returns the expression (row * step) % span, which does not overflow a
// bigint.
func spread(row string, span, step int64) string {
	return fmt.Sprintf("((%s %% %d) * %d %% %d)", row, span, step, span)
}
