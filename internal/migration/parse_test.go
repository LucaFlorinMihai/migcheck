package migration

import (
	"errors"
	"reflect"
	"strings"
	"testing"
)

func tx(statements ...string) Unit { return Unit{Statements: statements, Tx: true} }
func alone(statement string) Unit {
	return Unit{Statements: []string{statement}, Tx: true, Alone: true}
}
func noTx(statement string) Unit { return Unit{Statements: []string{statement}, Alone: true} }
func units(u ...Unit) []Unit     { return u }

func TestParse(t *testing.T) {
	const two = "-- why\nALTER TABLE a ADD b int; ALTER TABLE a ADD c int;"
	cases := []struct {
		name string
		sql  string
		mode TxMode
		want []Unit
	}{
		{"single keeps the file together", two, TxSingle, units(tx("ALTER TABLE a ADD b int", "ALTER TABLE a ADD c int"))},
		{"none splits", two, TxNone, units(alone("ALTER TABLE a ADD b int"), alone("ALTER TABLE a ADD c int"))},
		{"concurrently has no tx", "CREATE INDEX CONCURRENTLY i ON a (b)", TxNone, units(noTx("CREATE INDEX CONCURRENTLY i ON a (b)"))},
		{"concurrently stays in the single transaction", "CREATE INDEX CONCURRENTLY i ON a (b)", TxSingle, units(tx("CREATE INDEX CONCURRENTLY i ON a (b)"))},
		{"own BEGIN wins", "BEGIN; SELECT 1; SELECT 2; COMMIT; SELECT 3;", TxSingle, units(tx("SELECT 1", "SELECT 2"), alone("SELECT 3"))},
		{"statements outside own blocks are separate", "SELECT 1; SELECT 2; START TRANSACTION; SELECT 3; END; VACUUM a;", TxSingle,
			units(alone("SELECT 1"), alone("SELECT 2"), tx("SELECT 3"), noTx("VACUUM a"))},
		{"refused statement inside own block stays there", "BEGIN; VACUUM a; COMMIT;", TxNone, units(tx("VACUUM a"))},
		{"commit and chain opens the next block", "BEGIN; SELECT 1; COMMIT AND CHAIN; SELECT 2; SELECT 3; COMMIT;", TxNone,
			units(tx("SELECT 1"), tx("SELECT 2", "SELECT 3"))},
		{"repeated BEGIN is ignored like Postgres does", "BEGIN; SELECT 1; BEGIN; SELECT 2; COMMIT;", TxNone, units(tx("SELECT 1", "SELECT 2"))},
		{"savepoints are ordinary statements", "SAVEPOINT s; ROLLBACK TO SAVEPOINT s; RELEASE s", TxSingle,
			units(tx("SAVEPOINT s", "ROLLBACK TO SAVEPOINT s", "RELEASE s"))},
		{"function body", "DO $$ BEGIN PERFORM 1; END $$;", TxSingle, units(tx("DO $$ BEGIN PERFORM 1; END $$"))},
		{"block and nested comments are stripped", "/* a /* nested */ one */\n-- two\r\n  SELECT 1;\n-- trailing\n", TxSingle, units(tx("SELECT 1"))},
		{"comments between statements are stripped", "SELECT 1; -- after one\n/* before two */ SELECT 2", TxSingle, units(tx("SELECT 1", "SELECT 2"))},
		{"offsets are bytes", "SELECT 'ăîșț'; SELECT 'é';", TxSingle, units(tx("SELECT 'ăîșț'", "SELECT 'é'"))},
		{"down in a plain comment is allowed", "-- migrate the data down the line\nSELECT 1", TxSingle, units(tx("SELECT 1"))},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			got, err := Parse(c.sql, c.mode)
			if err != nil {
				t.Fatal(err)
			}
			if !reflect.DeepEqual(got, c.want) {
				t.Errorf("Parse = %#v, want %#v", got, c.want)
			}
		})
	}
}

func TestParseMarksStatementsRefusedInTransaction(t *testing.T) {
	cases := []struct {
		sql string
		tx  bool
	}{
		{"CREATE INDEX CONCURRENTLY i ON a (b)", false},
		{"CREATE INDEX i ON a (b)", true},
		{"DROP INDEX CONCURRENTLY i", false},
		{"DROP INDEX i", true},
		{"REINDEX INDEX CONCURRENTLY i", false},
		{"REINDEX (CONCURRENTLY) TABLE a", false},
		{"REINDEX (CONCURRENTLY false) TABLE a", true},
		{"REINDEX TABLE a", true},
		{"REINDEX INDEX i", true},
		{"REINDEX SCHEMA app", false},
		{"REINDEX (VERBOSE) SCHEMA app", false},
		{"REINDEX DATABASE shop", false},
		{"REINDEX DATABASE", false},
		{"REINDEX SYSTEM shop", false},
		{"CLUSTER", false},
		{"CLUSTER (VERBOSE)", false},
		{"CLUSTER a USING i", true},
		{"CLUSTER a", true},
		{"ALTER TABLE a DETACH PARTITION p CONCURRENTLY", false},
		{"ALTER TABLE a DETACH PARTITION p", true},
		{"VACUUM a", false},
		{"VACUUM (FULL) a", false},
		{"ANALYZE a", true},
	}
	for _, c := range cases {
		t.Run(c.sql, func(t *testing.T) {
			got, err := Parse(c.sql, TxNone)
			if err != nil {
				t.Fatal(err)
			}
			want := units(Unit{Statements: []string{c.sql}, Tx: c.tx, Alone: true})
			if !reflect.DeepEqual(got, want) {
				t.Errorf("Parse = %#v, want %#v", got, want)
			}
		})
	}
}

func TestParseNoStatements(t *testing.T) {
	for _, sql := range []string{"", "-- only a comment", " ;; ", "BEGIN; COMMIT;"} {
		if _, err := Parse(sql, TxSingle); !errors.Is(err, ErrNoStatements) {
			t.Errorf("Parse(%q) err = %v, want ErrNoStatements", sql, err)
		}
	}
}

func TestParseDownSection(t *testing.T) {
	for _, sql := range []string{
		"-- +goose Up\nSELECT 1;\n-- +goose Down\nSELECT 2;",
		"-- migrate:up\nSELECT 1;\n-- migrate:down\nSELECT 2;",
		"-- +migrate Up\nSELECT 1;\n-- +migrate Down\nSELECT 2;",
		"SELECT 1;\r\n  --+goose down\r\n",
	} {
		if _, err := Parse(sql, TxSingle); !errors.Is(err, ErrDownSection) {
			t.Errorf("Parse(%q) err = %v, want ErrDownSection", sql, err)
		}
	}
}

func TestParseRejects(t *testing.T) {
	cases := []struct{ name, sql, want string }{
		{"rollback", "SELECT 1; ROLLBACK;", "ROLLBACK"},
		{"abort", "BEGIN; SELECT 1; ABORT;", "ROLLBACK"},
		{"begin without commit", "BEGIN; SELECT 1;", "BEGIN without a matching COMMIT"},
		{"commit without begin", "SELECT 1; COMMIT;", "COMMIT without a matching BEGIN"},
		{"prepare transaction", "BEGIN; SELECT 1; PREPARE TRANSACTION 'x';", "two-phase commit"},
		{"syntax error", "ALTER TABEL a", "parse migration"},
		{"NUL byte", "SELECT 1;\x00DROP TABLE a;", "NUL byte"},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			got, err := Parse(c.sql, TxSingle)
			if err == nil || !strings.Contains(err.Error(), c.want) {
				t.Errorf("Parse = %#v, %v; want error containing %q", got, err, c.want)
			}
		})
	}
}

func TestRelationNames(t *testing.T) {
	cases := []struct {
		sql  string
		want []string
	}{
		{"CREATE INDEX CONCURRENTLY i ON orders (b)", []string{"orders"}},
		{"CREATE INDEX CONCURRENTLY i ON app.orders (b)", []string{"app.orders"}},
		{`CREATE INDEX CONCURRENTLY i ON "App"."Orders" (b)`, []string{`"App"."Orders"`}},
		{"DROP INDEX CONCURRENTLY IF EXISTS app.orders_idx", []string{"app.orders_idx"}},
		{"DROP INDEX a_idx, b_idx", []string{"a_idx", "b_idx"}},
		{"REINDEX INDEX CONCURRENTLY orders_idx", []string{"orders_idx"}},
		{"REINDEX TABLE CONCURRENTLY app.orders", []string{"app.orders"}},
		{"REINDEX SCHEMA CONCURRENTLY app", nil},
		{"ALTER TABLE app.events DETACH PARTITION app.events_2025 CONCURRENTLY", []string{"app.events", "app.events_2025"}},
		{"VACUUM (ANALYZE) orders, app.items", []string{"orders", "app.items"}},
		{"VACUUM", nil},
		{`CLUSTER app."Totals" USING i`, []string{`app."Totals"`}},
		{"CLUSTER", nil},
		{"SELECT 1", nil},
	}
	for _, c := range cases {
		t.Run(c.sql, func(t *testing.T) {
			got, err := RelationNames(c.sql)
			if err != nil {
				t.Fatal(err)
			}
			if !reflect.DeepEqual(got, c.want) {
				t.Errorf("RelationNames = %#v, want %#v", got, c.want)
			}
		})
	}
}

func TestRelationNamesSyntaxError(t *testing.T) {
	if _, err := RelationNames("VACUUM ("); err == nil {
		t.Error("want an error")
	}
}
