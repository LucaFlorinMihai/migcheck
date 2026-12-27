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

func TestChangedTable(t *testing.T) {
	tests := []struct{ sql, want string }{
		{"UPDATE orders SET a = 1", `"orders"`},
		{`DELETE FROM "Shop"."Order ""Items""" WHERE a`, `"Shop"."Order ""Items"""`},
		{"WITH old AS (SELECT 1) UPDATE public.Orders SET a = 1", `"public"."orders"`},
		{"MERGE INTO orders USING items ON orders.id = items.id WHEN MATCHED THEN DELETE", `"orders"`},
		{"INSERT INTO orders VALUES (1)", ""},
		{"WITH gone AS (DELETE FROM orders RETURNING *) SELECT * FROM gone", ""},
		{"ALTER TABLE orders ADD c int", ""},
		{"DO $$ BEGIN UPDATE orders SET a = 1; END $$", ""},
	}
	for _, tt := range tests {
		got, err := ChangedTable(tt.sql)
		if err != nil {
			t.Fatalf("ChangedTable(%q): %v", tt.sql, err)
		}
		if got != tt.want {
			t.Errorf("ChangedTable(%q) = %q, want %q", tt.sql, got, tt.want)
		}
	}
}
