package check

import (
	"maps"
	"slices"
	"testing"

	"migcheck/internal/estimate"
	"migcheck/internal/migration"
	"migcheck/internal/observe"
	"migcheck/internal/seed"
)

func TestWellSampled(t *testing.T) {
	const sample = 1_000_000
	tests := []struct {
		name               string
		small, large, prod int64
		want               bool
	}{
		{"both volumes of a big table", 250_000, 1_000_000, 50_000_000, true},
		{"production reached", 25, 100, 100, true},
		{"one row in production", 1, 1, 1, true},
		{"fixed table of its real size", 200, 200, 200, true},
		{"more rows than production", 200, 200, 100, true},
		{"empty in production", 0, 0, 0, true},
		{"rows where production has none", 5, 5, 0, true},
		{"a tenth of the sample", 50_000, 100_000, 50_000_000, true},
		{"less than a tenth of the sample", 49_999, 99_999, 50_000_000, false},
		{"rows / 1000", 250, 1000, 50_000_000, false},
		{"a tenth of a small table", 10, 40, 400, true},
		{"under a tenth of a small table", 10, 39, 400, false},
		{"small is over half of large", 500_001, 1_000_000, 50_000_000, false},
		{"barely grows", 999_999, 1_000_000, 50_000_000, false},
		{"does not grow", 200, 200, 10_000_000, false},
		{"left empty by the seed", 0, 0, 10_000_000, false},
	}
	for _, tt := range tests {
		if got := wellSampled(tt.small, tt.large, tt.prod, sample); got != tt.want {
			t.Errorf("%s: wellSampled(%d, %d, %d) = %t, want %t", tt.name, tt.small, tt.large, tt.prod, got, tt.want)
		}
	}
}

func TestUnsized(t *testing.T) {
	run := func(tables ...string) observe.Run {
		var s observe.Statement
		for _, table := range tables {
			s.Locks = append(s.Locks, observe.Lock{Table: table, Mode: "AccessExclusiveLock"})
		}
		return observe.Run{Units: []observe.Unit{{Statements: []observe.Statement{s}}}}
	}
	sizes := map[string]estimate.Sizes{"public.orders": {}}
	schema := map[string]string{"public.orders": "", "public.customers": "", "public.items": ""}

	// public.seeded is a table that the seed made, which the schema does not have.
	got := unsized([]observe.Run{run("public.orders", "public.items"), run("public.customers", "public.items", "public.seeded")}, sizes, schema)
	if want := []string{"public.customers", "public.items"}; !slices.Equal(got, want) {
		t.Errorf("unsized = %q, want %q", got, want)
	}
	if got := unsized([]observe.Run{run("public.orders")}, sizes, schema); len(got) != 0 {
		t.Errorf("unsized = %q, want none", got)
	}
}

func TestNamesOutsideTx(t *testing.T) {
	tests := []struct {
		sql   string
		names []string
		all   bool
	}{
		{"VACUUM FULL", nil, true},
		{"REINDEX SCHEMA CONCURRENTLY public", nil, true},
		{"VACUUM FULL orders", []string{"orders"}, false},
		{"VACUUM FULL orders; VACUUM", []string{"orders"}, true},
		{"ALTER TABLE orders ADD c int", nil, false},
	}
	for _, tt := range tests {
		units, err := migration.Parse(tt.sql, migration.TxNone)
		if err != nil {
			t.Fatalf("Parse(%q): %v", tt.sql, err)
		}
		names, all, err := namesOutsideTx(units)
		if err != nil {
			t.Fatalf("namesOutsideTx(%q): %v", tt.sql, err)
		}
		if !slices.Equal(names, tt.names) || all != tt.all {
			t.Errorf("namesOutsideTx(%q) = %q, %t; want %q, %t", tt.sql, names, all, tt.names, tt.all)
		}
	}
}

// Every table that is filled gets the volumes of its own production size,
// whether the migration touches it or not.
func TestGeneratedRows(t *testing.T) {
	tables := []seed.Table{{Name: "public.customers"}, {Name: "public.regions"}, {Name: "public.empty"}, {Name: "public.orders"}}

	small, large := generatedRows(tables, map[string]int64{"public.regions": 40, "public.empty": 0}, 1_000_000)

	wantSmall := map[string]int64{"public.customers": 250_000, "public.regions": 10, "public.empty": 0, "public.orders": 250_000}
	wantLarge := map[string]int64{"public.customers": 1_000_000, "public.regions": 40, "public.empty": 0, "public.orders": 1_000_000}
	if !maps.Equal(small, wantSmall) || !maps.Equal(large, wantLarge) {
		t.Errorf("generatedRows = %v, %v; want %v, %v", small, large, wantSmall, wantLarge)
	}
}
