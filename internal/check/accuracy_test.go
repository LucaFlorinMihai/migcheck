//go:build accuracy

// The accuracy test compares estimates with measured durations. It loads
// millions of rows and takes a long time, so it is not part of the integration
// tests. It needs Docker and several GB of free disk. Run it on an otherwise
// idle machine, from the root of the repository:
//
//	go test -tags accuracy -run TestAccuracy -timeout 3h -v ./internal/check
package check

import (
	"context"
	"fmt"
	"os"
	"strings"
	"testing"
	"time"

	"github.com/LucaFlorinMihai/migcheck/internal/estimate"
	"github.com/LucaFlorinMihai/migcheck/internal/migration"
)

// TestAccuracy prints a table of the estimate for 10 million orders, made from
// the usual volumes, next to the duration measured with that many rows. It has
// no threshold: it fails only if a migration cannot be run.
func TestAccuracy(t *testing.T) {
	const rows = 10_000_000
	read := func(name string) string {
		text, err := os.ReadFile("../../testdata/" + name)
		if err != nil {
			t.Fatal(err)
		}
		return string(text)
	}
	// run returns the report of the only statement of a migration.
	run := func(file string, sampleLarge int64) estimate.StatementReport {
		result, err := Run(context.Background(), Config{
			Name: file, Migration: read("corpus/" + file), Schema: read("shop/schema.sql"),
			Rows: map[string]int64{"public.orders": rows}, Tx: migration.TxSingle,
			MaxBlock: time.Second, PGVersion: "17", SampleLarge: sampleLarge,
		}, os.Stderr)
		if err != nil {
			t.Fatalf("%s: %v", file, err)
		}
		if result.Status == estimate.StatusFails || len(result.Statements) != 1 {
			t.Fatalf("%s: status %s with %d statements: %s", file, result.Status, len(result.Statements), result.Error)
		}
		s := result.Statements[0]
		t.Logf("%s: small = %v at %d rows, large = %v at %d rows, estimate = %v, grows = %t, warnings = %q",
			file, s.Small, s.Sizes.Small, s.Large, s.Sizes.Large, s.Estimate, s.Grows, result.Warnings)
		return s
	}

	var table strings.Builder
	table.WriteString("| Migration | Estimate | Measured | Estimate / measured |\n|---|---|---|---|\n")
	for _, file := range []string{"alter_type.sql", "set_not_null.sql", "create_index.sql"} {
		estimated := run(file, 0).Estimate // from the usual volumes
		measured := run(file, rows).Large  // the median with all the rows
		fmt.Fprintf(&table, "| %s | %v | %v | %.2f |\n", strings.TrimSuffix(file, ".sql"),
			estimated.Round(time.Millisecond), measured.Round(time.Millisecond),
			float64(estimated)/float64(measured))
	}
	fmt.Println(table.String())
}
