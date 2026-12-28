package migration

import (
	"slices"
	"testing"
)

func TestTableNames(t *testing.T) {
	tests := []struct {
		name string
		sql  string
		want []string
	}{
		{"alter table", `ALTER TABLE orders ALTER id TYPE bigint`, []string{"orders"}},
		{"schema", `CREATE INDEX ON public.orders (id)`, []string{"public.orders"}},
		{"unquoted", `ALTER TABLE "Shop"."Order Items" ADD c int`, []string{"Shop.Order Items"}},
		{"foreign key", `ALTER TABLE orders ADD FOREIGN KEY (customer_id) REFERENCES customers`, []string{"customers", "orders"}},
		{"subquery", `UPDATE orders SET a = 1 WHERE id IN (SELECT order_id FROM items)`, []string{"items", "orders"}},
		{"duplicates", `DELETE FROM orders WHERE id IN (SELECT id FROM orders)`, []string{"orders"}},
		{"truncate", `TRUNCATE orders, sales.items`, []string{"orders", "sales.items"}},
		{"drop table", `DROP TABLE IF EXISTS sales.items, orders`, []string{"orders", "sales.items"}},
		{"drop index", `DROP INDEX orders_email_idx`, nil},
		{"do", `DO $$ BEGIN UPDATE orders SET a = 1; END $$`, nil},
		{"call", `CALL backfill('orders')`, nil},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got, err := TableNames(tt.sql)
			if err != nil {
				t.Fatal(err)
			}
			if !slices.Equal(got, tt.want) || (got == nil) != (tt.want == nil) {
				t.Errorf("TableNames(%q) = %#v, want %#v", tt.sql, got, tt.want)
			}
		})
	}
}

func TestTableNamesInvalidSQL(t *testing.T) {
	if _, err := TableNames("ALTER TABLE"); err == nil {
		t.Error("TableNames accepted invalid SQL")
	}
}

func TestRowWorkOf(t *testing.T) {
	tests := []struct {
		sql  string
		want RowWork
	}{
		{"SELECT * FROM totals", RowWork{Query: true}},
		{"INSERT INTO t SELECT * FROM totals", RowWork{Query: true}},
		{"UPDATE t SET a = b FROM totals", RowWork{Query: true}},
		{"DELETE FROM t USING totals", RowWork{Query: true}},
		{"MERGE INTO t USING totals ON true WHEN MATCHED THEN DELETE", RowWork{Query: true}},
		{"CREATE TABLE t AS SELECT * FROM totals", RowWork{Query: true}},
		{"CREATE TABLE t AS SELECT * FROM totals WITH NO DATA", RowWork{}},
		{"CREATE MATERIALIZED VIEW m AS SELECT * FROM totals", RowWork{Query: true}},
		{"REFRESH MATERIALIZED VIEW m", RowWork{Query: true}},
		{"REFRESH MATERIALIZED VIEW m WITH NO DATA", RowWork{}},
		{"CREATE VIEW v AS SELECT * FROM totals", RowWork{}},
		{"DROP MATERIALIZED VIEW totals", RowWork{}},
		{"DO $$ BEGIN PERFORM 1 FROM totals; END $$", RowWork{}},
		{"CREATE INDEX ON totals (id)", RowWork{}},
		{"CLUSTER totals", RowWork{Rebuilds: true}},
		{"CLUSTER", RowWork{Every: true, Rebuilds: true}},
		{"VACUUM FULL totals", RowWork{Rebuilds: true}},
		{"VACUUM (FULL, ANALYZE)", RowWork{Every: true, Rebuilds: true}},
		{"VACUUM (FULL off) totals", RowWork{}},
		{"VACUUM", RowWork{Every: true}},
		{"ANALYZE", RowWork{Every: true}},
		{"ANALYZE totals", RowWork{}},
		{"REINDEX TABLE totals", RowWork{Rebuilds: true}},
		{"REINDEX SCHEMA public", RowWork{Rebuilds: true}},
		{"REINDEX (CONCURRENTLY) TABLE totals", RowWork{}},
	}
	for _, tt := range tests {
		got, err := RowWorkOf(tt.sql)
		if err != nil || got != tt.want {
			t.Errorf("RowWorkOf(%q) = %+v, %v; want %+v", tt.sql, got, err, tt.want)
		}
	}
}

func TestDataChanges(t *testing.T) {
	tests := []struct {
		sql     string
		targets []string
		hidden  bool
	}{
		{"UPDATE orders SET a = 1", []string{`"orders"`}, false},
		{`DELETE FROM "Shop"."Order ""Items""" WHERE a`, []string{`"Shop"."Order ""Items"""`}, false},
		{"MERGE INTO public.Orders USING items ON true WHEN MATCHED THEN DELETE", []string{`"public"."orders"`}, false},
		{"WITH gone AS (DELETE FROM orders RETURNING *) INSERT INTO archive SELECT * FROM gone", []string{`"orders"`}, false},
		{"WITH a AS (UPDATE items SET n = 1) UPDATE orders SET n = 1", []string{`"items"`, `"orders"`}, false},
		{"EXPLAIN ANALYZE DELETE FROM orders", []string{`"orders"`}, false},
		{"INSERT INTO orders VALUES (1)", nil, false},
		{"ALTER TABLE orders ADD c int", nil, false},
		// Defining them changes no rows.
		{"CREATE RULE r AS ON INSERT TO a DO ALSO UPDATE b SET n = 1", nil, false},
		{"CREATE FUNCTION f() RETURNS void LANGUAGE sql BEGIN ATOMIC DELETE FROM orders; END", nil, false},
		// A DO block hides its SQL.
		{"DO $$ BEGIN UPDATE orders SET a = 1; END $$", nil, true},
		{"DO $$ begin update\n ONLY \"Order Items\" i\tset a = 1; end $$", nil, true},
		{"DO $$ BEGIN EXECUTE format('UPDATE %I SET a = 1', 'orders'); END $$", nil, true},
		{"DO LANGUAGE plpgsql $$ BEGIN Delete\n From orders; END $$", nil, true},
		{"DO $$ BEGIN MERGE INTO orders USING items ON true WHEN MATCHED THEN DELETE; END $$", nil, true},
		{"DO $$ BEGIN PERFORM 1 FROM orders FOR UPDATE; ALTER TABLE orders ADD c int; END $$", nil, false},
		{"DO $$ BEGIN INSERT INTO t VALUES (1) ON CONFLICT (id) DO UPDATE SET a = 1; END $$", nil, false},
	}
	for _, tt := range tests {
		targets, hidden, err := DataChanges(tt.sql)
		if err != nil {
			t.Fatalf("DataChanges(%q): %v", tt.sql, err)
		}
		if !slices.Equal(targets, tt.targets) || hidden != tt.hidden {
			t.Errorf("DataChanges(%q) = %q, %t; want %q, %t", tt.sql, targets, hidden, tt.targets, tt.hidden)
		}
	}
}
