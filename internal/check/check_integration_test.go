//go:build integration

package check

import (
	"context"
	"maps"
	"slices"
	"testing"

	"migcheck/internal/pg"
)

// The sampler of package observe usually sees these tables too, so only a direct
// test shows that names lead to them.
func TestInspectResolvesNames(t *testing.T) {
	ctx := context.Background()
	server, err := pg.Start(ctx, "17")
	if err != nil {
		t.Fatalf("Start: %v", err)
	}
	t.Cleanup(func() {
		if err := server.Stop(); err != nil {
			t.Errorf("Stop: %v", err)
		}
	})
	err = server.Psql(ctx, "postgres", `
		CREATE TABLE orders (id int PRIMARY KEY);
		CREATE SCHEMA audit;
		CREATE TABLE audit."Events" (at int);
		CREATE INDEX "Events_at" ON audit."Events" (at);
		CREATE VIEW recent AS SELECT * FROM orders;`, nil)
	if err != nil {
		t.Fatalf("Psql: %v", err)
	}

	tables, named, err := inspect(ctx, server.DSN("postgres"),
		[]string{"orders_pkey", `audit."Events_at"`, "orders", "recent", "missing", "nowhere.missing", "pg_class"})
	if err != nil {
		t.Fatalf("inspect: %v", err)
	}

	want := map[string]string{"public.orders": "public.orders", "audit.Events": `audit."Events"`}
	if !maps.Equal(tables, want) {
		t.Errorf("tables = %v, want %v", tables, want)
	}
	if want := []string{"public.orders", "audit.Events", "public.orders"}; !slices.Equal(named, want) {
		t.Errorf("named = %q, want %q", named, want)
	}
}
