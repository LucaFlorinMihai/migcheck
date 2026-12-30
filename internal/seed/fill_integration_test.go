//go:build integration

package seed

import (
	"context"
	"errors"
	"fmt"
	"log"
	"os"
	"slices"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/jackc/pgx/v5"

	"github.com/LucaFlorinMihai/migcheck/internal/pg"
)

const n = 1000 // rows of each table, unless a test says otherwise

var (
	server    *pg.Server
	databases atomic.Int64
)

func TestMain(m *testing.M) {
	os.Exit(runTests(m))
}

// runTests shares one server between the tests of the package.
func runTests(m *testing.M) int {
	s, err := pg.Start(context.Background(), "17")
	if err != nil {
		log.Printf("Start: %v", err)
		return 1
	}
	defer func() {
		if err := s.Stop(); err != nil {
			log.Printf("Stop: %v", err)
		}
	}()
	server = s
	return m.Run()
}

// database returns a connection to a new database that holds schema.
func database(t *testing.T, schema string) *pgx.Conn {
	t.Helper()
	ctx := context.Background()
	name := fmt.Sprintf("test%d", databases.Add(1))
	if err := server.CreateDB(ctx, name, ""); err != nil {
		t.Fatal(err)
	}
	if err := server.Psql(ctx, name, schema, nil); err != nil {
		t.Fatal(err)
	}
	conn, err := pgx.Connect(ctx, server.DSN(name))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { conn.Close(ctx) })
	return conn
}

// generate fills the touched tables and their parents with the rows of each
// table, n for a table that rows leaves out.
func generate(t *testing.T, conn *pgx.Conn, rows map[string]int64, touched ...string) error {
	t.Helper()
	ctx := context.Background()
	schema, err := ReadSchema(ctx, conn)
	if err != nil {
		t.Fatalf("ReadSchema: %v", err)
	}
	selected, err := Select(schema, touched)
	if err != nil {
		return err
	}
	all := map[string]int64{}
	for _, table := range selected {
		count, ok := rows[table.Name]
		if !ok {
			count = n
		}
		all[table.Name] = count
	}
	return Fill(ctx, conn, selected, all)
}

func mustGenerate(t *testing.T, conn *pgx.Conn, rows map[string]int64, touched ...string) {
	t.Helper()
	if err := generate(t, conn, rows, touched...); err != nil {
		t.Fatalf("generate: %v", err)
	}
}

// want checks that query returns the one value want.
func want(t *testing.T, conn *pgx.Conn, query string, want int64) {
	t.Helper()
	var got int64
	if err := conn.QueryRow(context.Background(), query).Scan(&got); err != nil {
		t.Fatalf("%s: %v", query, err)
	}
	if got != want {
		t.Errorf("%s = %d, want %d", query, got, want)
	}
}

// noOrphans checks that every row of child finds its row of parent. on joins
// them as c and p.
func noOrphans(t *testing.T, conn *pgx.Conn, child, parent, on string) {
	t.Helper()
	want(t, conn, fmt.Sprintf("SELECT count(*) FROM %s c WHERE NOT EXISTS (SELECT FROM %s p WHERE %s)",
		child, parent, on), 0)
}

func TestCommonTypes(t *testing.T) {
	conn := database(t, `CREATE TABLE types (
		a smallint, b int, c bigint, d numeric, d2 numeric(10,2), d3 numeric(3,3), e real, f double precision,
		g boolean, h text, i varchar(20), j char(2), k uuid, l date, m timestamp, n timestamptz,
		o json, p jsonb, q bytea, r varchar, s timestamptz(0), t numeric(1000,0))`)

	mustGenerate(t, conn, nil, "public.types")

	want(t, conn, "SELECT count(*) FROM types", n)
	want(t, conn, "SELECT count(*) FROM types t WHERE NOT (t IS NOT NULL)", 0)
	// Realistic widths, and short columns keep short values apart.
	want(t, conn, "SELECT count(*) FROM types WHERE h = '7-' || md5('7') AND length(i) = 20 AND length(j) = 2", 1)
	want(t, conn, "SELECT count(DISTINCT i) FROM types", n)
}

// A quantity or a price is often checked to be more than 0, also in a table with
// more rows than its type has values.
func TestNumbersArePositive(t *testing.T) {
	const rows = 100_000
	conn := database(t, `CREATE TABLE t (
		a smallint CHECK (a > 0), b numeric(5,2) CHECK (b > 0), c numeric(2,2) CHECK (c > 0),
		d int CHECK (d > 0), e numeric CHECK (e > 0))`)

	mustGenerate(t, conn, map[string]int64{"public.t": rows}, "public.t")

	want(t, conn, "SELECT count(*) FROM t", rows)
	// The largest value of each type is used too.
	want(t, conn, "SELECT count(*) FROM t WHERE a = 32767", 3)
	want(t, conn, "SELECT count(*) FROM t WHERE b = 999.99", 1)
	want(t, conn, "SELECT count(DISTINCT c) FROM t", 99)
}

// The same schema must get the same data every time, or two runs of the tool
// would measure different things.
func TestDeterministic(t *testing.T) {
	const schema = `CREATE TABLE t (a int, b numeric(8,2), c text, d date, e timestamptz, f uuid, g jsonb)`
	var sums [2]string
	for i := range sums {
		conn := database(t, schema)
		mustGenerate(t, conn, nil, "public.t")
		err := conn.QueryRow(context.Background(), "SELECT md5(string_agg(t::text, '' ORDER BY a)) FROM t").Scan(&sums[i])
		if err != nil {
			t.Fatal(err)
		}
	}
	if sums[0] != sums[1] {
		t.Errorf("two fills differ: %s and %s", sums[0], sums[1])
	}
}

func TestForeignKeys(t *testing.T) {
	conn := database(t, `
		CREATE TABLE customers (id int PRIMARY KEY, email text NOT NULL UNIQUE);
		CREATE TABLE orders (id int PRIMARY KEY, customer_id int NOT NULL REFERENCES customers);
		CREATE TABLE employees (id bigint PRIMARY KEY, boss bigint NOT NULL REFERENCES employees);
		CREATE TABLE codes (code varchar(10) PRIMARY KEY);
		CREATE TABLE uses (code varchar(10) NOT NULL REFERENCES codes);`)

	mustGenerate(t, conn, map[string]int64{"public.customers": 30, "public.codes": 7},
		"public.orders", "public.employees", "public.uses")

	want(t, conn, "SELECT count(*) FROM orders", n)
	want(t, conn, "SELECT count(*) FROM customers", 30)
	want(t, conn, "SELECT count(DISTINCT customer_id) FROM orders", 30)
	noOrphans(t, conn, "orders", "customers", "p.id = c.customer_id")
	want(t, conn, "SELECT count(*) FROM employees", n)
	noOrphans(t, conn, "employees", "employees", "p.id = c.boss")
	noOrphans(t, conn, "uses", "codes", "p.code = c.code")
}

// A key of a parent can itself be a foreign key, and a key can have several
// columns.
func TestForeignKeyChains(t *testing.T) {
	conn := database(t, `
		CREATE TABLE tenants (id int PRIMARY KEY);
		CREATE TABLE accounts (tenant_id int REFERENCES tenants, number int, PRIMARY KEY (tenant_id, number));
		CREATE TABLE cards (tenant_id int, number int,
			FOREIGN KEY (tenant_id, number) REFERENCES accounts, PRIMARY KEY (tenant_id, number));
		CREATE TABLE limits (tenant_id int, number int, id int,
			FOREIGN KEY (number, tenant_id) REFERENCES accounts (number, tenant_id));
		CREATE TABLE folders (tenant_id int REFERENCES tenants, id int, parent int,
			PRIMARY KEY (tenant_id, id), FOREIGN KEY (tenant_id, parent) REFERENCES folders);`)

	mustGenerate(t, conn, map[string]int64{"public.tenants": 9, "public.accounts": 40, "public.cards": 25},
		"public.cards", "public.limits", "public.folders")

	noOrphans(t, conn, "accounts", "tenants", "p.id = c.tenant_id")
	noOrphans(t, conn, "cards", "accounts", "p.tenant_id = c.tenant_id AND p.number = c.number")
	noOrphans(t, conn, "limits", "accounts", "p.tenant_id = c.tenant_id AND p.number = c.number")
	noOrphans(t, conn, "folders", "folders", "p.tenant_id = c.tenant_id AND p.id = c.parent")
	noOrphans(t, conn, "folders", "tenants", "p.id = c.tenant_id")
}

// Types that differ but hold the same values.
func TestForeignKeyTypes(t *testing.T) {
	conn := database(t, `
		CREATE TABLE ints (id int PRIMARY KEY);
		CREATE TABLE bigs (id bigint PRIMARY KEY);
		CREATE TABLE short (code varchar(10) PRIMARY KEY);
		CREATE TABLE long (code text PRIMARY KEY);
		CREATE TABLE t (
			a bigint REFERENCES ints, b int REFERENCES bigs,
			c text REFERENCES short, d varchar(20) REFERENCES short, e varchar REFERENCES long);`)

	mustGenerate(t, conn, nil, "public.t")

	noOrphans(t, conn, "t", "ints", "p.id = c.a")
	noOrphans(t, conn, "t", "bigs", "p.id = c.b")
	noOrphans(t, conn, "t", "short", "p.code = c.c")
	noOrphans(t, conn, "t", "short", "p.code = c.d")
	noOrphans(t, conn, "t", "long", "p.code = c.e")
}

func TestJoinTable(t *testing.T) {
	conn := database(t, `
		CREATE TABLE users (id int PRIMARY KEY);
		CREATE TABLE roles (id int PRIMARY KEY);
		CREATE TABLE user_roles (user_id int REFERENCES users, role_id int REFERENCES roles,
			PRIMARY KEY (user_id, role_id));`)

	mustGenerate(t, conn, map[string]int64{"public.users": 50, "public.roles": 20}, "public.user_roles")

	want(t, conn, "SELECT count(*) FROM (SELECT DISTINCT user_id, role_id FROM user_roles) d", n)
	noOrphans(t, conn, "user_roles", "users", "p.id = c.user_id")
	noOrphans(t, conn, "user_roles", "roles", "p.id = c.role_id")
}

func TestIdentity(t *testing.T) {
	conn := database(t, `
		CREATE TABLE t (id int GENERATED ALWAYS AS IDENTITY PRIMARY KEY, n serial UNIQUE,
			m bigint GENERATED BY DEFAULT AS IDENTITY (MINVALUE 5000) UNIQUE,
			doubled int GENERATED ALWAYS AS (id * 2) STORED, v text);`)

	mustGenerate(t, conn, nil, "public.t")

	want(t, conn, "SELECT count(*) FROM t", n)
	want(t, conn, "SELECT count(*) FROM t WHERE doubled = id * 2", n)
	if _, err := conn.Exec(context.Background(), "INSERT INTO t (v) VALUES ('later')"); err != nil {
		t.Errorf("insert after filling: %v", err)
	}
}

func TestOnlyTouched(t *testing.T) {
	conn := database(t, `
		CREATE TYPE mood AS ENUM ('happy');
		CREATE TABLE customers (id int PRIMARY KEY);
		CREATE TABLE orders (id int PRIMARY KEY, customer_id int REFERENCES customers);
		CREATE TABLE items (order_id int REFERENCES orders);
		CREATE TABLE unrelated (m mood);
		CREATE TABLE a (id int PRIMARY KEY, b int);
		CREATE TABLE b (id int PRIMARY KEY, a int REFERENCES a);
		ALTER TABLE a ADD FOREIGN KEY (b) REFERENCES b;
		CREATE TABLE events (id int) PARTITION BY RANGE (id);`)

	mustGenerate(t, conn, nil, "public.orders")

	want(t, conn, "SELECT count(*) FROM orders", n)
	want(t, conn, "SELECT count(*) FROM customers", n)
	want(t, conn, "SELECT (SELECT count(*) FROM items) + (SELECT count(*) FROM unrelated) + (SELECT count(*) FROM a)", 0)
}

// Names that need quoting.
func TestQuotedNames(t *testing.T) {
	conn := database(t, `
		CREATE SCHEMA "Shop Data";
		CREATE TABLE "Shop Data"."Main Customers" ("Customer Id" int GENERATED ALWAYS AS IDENTITY PRIMARY KEY);
		CREATE TABLE "Shop Data"."Order" ("Customer Id" int REFERENCES "Shop Data"."Main Customers",
			"Select" serial, "o'clock %s" text);`)

	mustGenerate(t, conn, nil, "Shop Data.Order")

	want(t, conn, `SELECT count(*) FROM "Shop Data"."Order"`, n)
	noOrphans(t, conn, `"Shop Data"."Order"`, `"Shop Data"."Main Customers"`, `p."Customer Id" = c."Customer Id"`)
	_, err := conn.Exec(context.Background(), `INSERT INTO "Shop Data"."Order" DEFAULT VALUES;
		INSERT INTO "Shop Data"."Main Customers" DEFAULT VALUES`)
	if err != nil {
		t.Errorf("insert after filling: %v", err)
	}
}

// Triggers of the schema are for the application's writes, not for the filling,
// but the connection gets them back afterwards.
func TestTriggersDoNotRun(t *testing.T) {
	conn := database(t, `
		CREATE TABLE t (id int PRIMARY KEY);
		CREATE FUNCTION refuse() RETURNS trigger LANGUAGE plpgsql AS 'BEGIN RAISE ''no''; END';
		CREATE TRIGGER refuse BEFORE INSERT ON t FOR EACH ROW EXECUTE FUNCTION refuse();`)

	mustGenerate(t, conn, nil, "public.t")

	want(t, conn, "SELECT count(*) FROM t", n)
	want(t, conn, "SELECT count(*) WHERE current_setting('session_replication_role') = 'origin'", 1)
}

func TestEmptyTables(t *testing.T) {
	conn := database(t, `
		CREATE TABLE customers (id int PRIMARY KEY);
		CREATE TABLE orders (customer_id int REFERENCES customers);`)

	mustGenerate(t, conn, map[string]int64{"public.customers": 0, "public.orders": 0}, "public.orders")

	want(t, conn, "SELECT (SELECT count(*) FROM customers) + (SELECT count(*) FROM orders)", 0)
}

func TestTableWithoutColumns(t *testing.T) {
	conn := database(t, "CREATE TABLE nothing (); CREATE TABLE computed (two int GENERATED ALWAYS AS (2) STORED)")

	mustGenerate(t, conn, nil, "public.nothing", "public.computed")

	want(t, conn, "SELECT (SELECT count(*) FROM nothing) + (SELECT count(*) FROM computed)", 2*n)
}

func TestUnsupported(t *testing.T) {
	const parent = "CREATE TABLE p (id int PRIMARY KEY);\n"
	tests := []struct {
		name, schema string
		touched      string // default public.t
		rows         map[string]int64
		parts        []string // of the message, besides --seed
	}{
		{name: "enum", schema: "CREATE TYPE mood AS ENUM ('happy'); CREATE TABLE t (m mood)",
			parts: []string{"public.t", "column m", "mood"}},
		{name: "domain", schema: "CREATE DOMAIN email AS text; CREATE TABLE t (e email)",
			parts: []string{"public.t", "column e", "email"}},
		{name: "array", schema: "CREATE TABLE t (tags text[])",
			parts: []string{"public.t", "column tags", "text[]"}},
		{name: "other type", schema: "CREATE TABLE t (address inet)",
			parts: []string{"public.t", "column address", "inet"}},
		{name: "check", schema: "CREATE TABLE t (amount int CHECK (amount < 0))",
			parts: []string{"public.t", "t_amount_check"}},
		{name: "exclusion", schema: "CREATE TABLE t (a boolean, EXCLUDE ((a::int) WITH =))",
			parts: []string{"public.t", "exclusion"}},
		// Postgres checks these with triggers, which do not run during the fill.
		{name: "deferrable exclusion", schema: "CREATE TABLE t (a boolean, EXCLUDE ((a::int) WITH =) DEFERRABLE)",
			parts: []string{"public.t", "exclusion"}},
		{name: "deferrable unique duplicates", schema: "CREATE TABLE t (a boolean, b boolean, UNIQUE (a, b) DEFERRABLE)",
			parts: []string{"public.t", "t_a_b_key"}},
		{name: "short unique text", schema: "CREATE TABLE t (code varchar(2) UNIQUE)",
			parts: []string{"public.t", "column code", "1000"}},
		{name: "smallint key", schema: "CREATE TABLE t (id smallint PRIMARY KEY)",
			rows: map[string]int64{"public.t": 40_000}, parts: []string{"public.t", "column id", "40000"}},
		{name: "numeric key", schema: "CREATE TABLE t (id numeric(5,2) PRIMARY KEY)",
			rows: map[string]int64{"public.t": 100_000}, parts: []string{"public.t", "column id", "only 99999 distinct"}},
		{name: "date key", schema: "CREATE TABLE t (day date PRIMARY KEY)",
			rows: map[string]int64{"public.t": 40_000}, parts: []string{"public.t", "column day", "40000"}},
		{name: "boolean key", schema: "CREATE TABLE t (b boolean UNIQUE)",
			parts: []string{"public.t", "column b"}},
		{name: "composite duplicates", schema: "CREATE TABLE t (a boolean, b boolean, UNIQUE (a, b))",
			parts: []string{"public.t", "t_a_b_key"}},
		{name: "unique foreign key", schema: parent + "CREATE TABLE t (p int UNIQUE REFERENCES p)",
			rows: map[string]int64{"public.p": 10}, parts: []string{"public.t", "column p", "public.p"}},
		{name: "too few pairs", schema: parent + "CREATE TABLE q (id int PRIMARY KEY);" +
			"CREATE TABLE t (p int REFERENCES p, q int REFERENCES q, PRIMARY KEY (p, q))",
			rows:  map[string]int64{"public.p": 3, "public.q": 4},
			parts: []string{"public.t", "public.p", "public.q"}},
		{name: "empty parent", schema: parent + "CREATE TABLE t (p int REFERENCES p)",
			rows: map[string]int64{"public.p": 0}, parts: []string{"public.t", "column p", "public.p"}},
		{name: "column in two foreign keys", schema: parent +
			"CREATE TABLE q (p int REFERENCES p, id int, PRIMARY KEY (p, id));" +
			"CREATE TABLE t (p int REFERENCES p, q int, FOREIGN KEY (p, q) REFERENCES q)",
			rows: map[string]int64{"public.p": 7}, parts: []string{"public.t", "column p"}},
		{name: "generated foreign key", schema: parent +
			"CREATE TABLE t (a int, p int GENERATED ALWAYS AS (a + 1) STORED REFERENCES p)",
			parts: []string{"public.t", "column p"}},
		// The child would round the values of the parent to ones that it does not have.
		{name: "numeric referred to by bigint", schema: "CREATE TABLE p (id numeric PRIMARY KEY);" +
			"CREATE TABLE t (p bigint REFERENCES p)", parts: []string{"public.t", "column p", "numeric", "public.p"}},
		{name: "shorter varchar", schema: "CREATE TABLE p (code varchar(10) PRIMARY KEY);" +
			"CREATE TABLE t (code varchar(5) REFERENCES p)", parts: []string{"public.t", "column code", "public.p"}},
		{name: "varchar referring to text", schema: "CREATE TABLE p (code text PRIMARY KEY);" +
			"CREATE TABLE t (code varchar(50) REFERENCES p)", parts: []string{"public.t", "column code", "public.p"}},
		{name: "cycle", schema: `CREATE TABLE t (id int PRIMARY KEY, u int);
			CREATE TABLE u (id int PRIMARY KEY, t int REFERENCES t);
			ALTER TABLE t ADD FOREIGN KEY (u) REFERENCES u`,
			parts: []string{"public.t", "public.u", "cycle"}},
		{name: "partitioned", schema: "CREATE TABLE t (id int) PARTITION BY RANGE (id)",
			parts: []string{"public.t", "partition"}},
		{name: "partition", schema: `CREATE TABLE p (id int) PARTITION BY RANGE (id);
			CREATE TABLE t PARTITION OF p DEFAULT`, parts: []string{"public.t", "partition"}},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			conn := database(t, tt.schema)
			if tt.touched == "" {
				tt.touched = "public.t"
			}

			err := generate(t, conn, tt.rows, tt.touched)

			if !errors.Is(err, ErrUnsupported) {
				t.Fatalf("error = %v, want ErrUnsupported", err)
			}
			for _, part := range slices.Concat(tt.parts, []string{"--seed"}) {
				if !strings.Contains(err.Error(), part) {
					t.Errorf("error = %q, want it to contain %q", err, part)
				}
			}
		})
	}
}

// A migration that filters on a date must find its share of the rows at every
// volume, so dates and times cover the ten years before 2026 evenly.
func TestDatesSpread(t *testing.T) {
	for _, rows := range []int64{100, 1000, 250_000} {
		conn := database(t, "CREATE TABLE t (at timestamptz PRIMARY KEY, plain timestamp, day date)")
		mustGenerate(t, conn, map[string]int64{"public.t": rows}, "public.t")

		for _, column := range []string{"at", "plain", "day"} {
			var outside, lastYear, firstYear int64
			err := conn.QueryRow(context.Background(), fmt.Sprintf(`SELECT
				count(*) FILTER (WHERE %[1]s < '2016-01-01' OR %[1]s >= '2026-01-02'),
				count(*) FILTER (WHERE %[1]s >= '2025-01-01'),
				count(*) FILTER (WHERE %[1]s < '2017-01-01') FROM t`, column)).Scan(&outside, &lastYear, &firstYear)
			if err != nil {
				t.Fatal(err)
			}
			if outside != 0 {
				t.Errorf("%d rows, %s: %d outside 2016 to 2025", rows, column, outside)
			}
			for _, year := range []int64{firstYear, lastYear} {
				if year < rows*8/100 || year > rows*12/100 {
					t.Errorf("%d rows, %s: %d and %d in the first and last year, want about a tenth", rows, column, firstYear, lastYear)
					break
				}
			}
		}
	}
}
