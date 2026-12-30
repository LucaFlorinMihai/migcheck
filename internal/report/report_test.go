package report

import (
	"encoding/json"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"testing"
	"time"

	"github.com/LucaFlorinMihai/migcheck/internal/estimate"
	"github.com/LucaFlorinMihai/migcheck/internal/observe"
)

const ms = time.Millisecond

var orderSizes = estimate.Sizes{Small: 250_000, Large: 1_000_000, Prod: 50_000_000}

func lock(table, mode string, held time.Duration) estimate.LockReport {
	l := estimate.LockReport{Table: table, Mode: mode, Estimate: held}
	switch mode {
	case "AccessExclusiveLock":
		l.BlocksReads, l.BlocksWrites = true, true
	case "ShareLock", observe.RowLocks:
		l.BlocksWrites = true
	}
	return l
}

func blocksResult() estimate.Result {
	return estimate.Result{
		Migration: "004_add_status.sql",
		Status:    estimate.StatusBlocks,
		MaxBlock:  time.Second,
		Statements: []estimate.StatementReport{{
			SQL:       "ALTER TABLE orders ALTER COLUMN id TYPE bigint",
			Locks:     []estimate.LockReport{lock("public.orders", "AccessExclusiveLock", 80*time.Second)},
			Rewritten: []string{"public.orders"},
			SizeTable: "public.orders",
			Sizes:     orderSizes,
			Small:     400 * ms,
			Large:     1600 * ms,
			Estimate:  80 * time.Second,
			Grows:     true,
		}},
		Load: &estimate.LoadReport{Rows: 1_000_000, Total: 400, Delayed: 312},
	}
}

func heldResult() estimate.Result {
	return estimate.Result{
		Migration: "006_status_index.sql",
		Status:    estimate.StatusBlocks,
		MaxBlock:  time.Second,
		Statements: []estimate.StatementReport{{
			SQL:       "ALTER TABLE orders ADD COLUMN status text",
			Locks:     []estimate.LockReport{lock("public.orders", "AccessExclusiveLock", 80*time.Second+3*ms)},
			SizeTable: "public.orders",
			Sizes:     orderSizes,
			Small:     3 * ms,
			Large:     3 * ms,
			Estimate:  3 * ms,
		}, {
			SQL:       "CREATE INDEX orders_status ON orders (status)",
			Locks:     []estimate.LockReport{lock("public.orders", "ShareLock", 80*time.Second)},
			SizeTable: "public.orders",
			Sizes:     orderSizes,
			Small:     400 * ms,
			Large:     1600 * ms,
			Estimate:  80 * time.Second,
			Grows:     true,
		}},
	}
}

func okResult() estimate.Result {
	sizes := estimate.Sizes{Small: 250_000, Large: 1_000_000, Prod: 10_000_000, Assumed: true}
	return estimate.Result{
		Migration: "007_validate.sql",
		Status:    estimate.StatusOK,
		MaxBlock:  time.Second,
		Statements: []estimate.StatementReport{{
			SQL: "ALTER TABLE orders VALIDATE CONSTRAINT orders_customer_fk",
			Locks: []estimate.LockReport{
				lock("public.customers", "RowShareLock", 4*time.Second),
				lock("public.orders", "ShareUpdateExclusiveLock", 4*time.Second),
			},
			SizeTable: "public.orders",
			Sizes:     sizes,
			Small:     100 * ms,
			Large:     400 * ms,
			Estimate:  4 * time.Second,
			Grows:     true,
		}, {
			SQL: "ANALYZE orders",
			Locks: []estimate.LockReport{
				lock("public.orders", "AccessShareLock", 20*ms),
				lock("public.orders", "RowExclusiveLock", 20*ms),
			},
			SizeTable: "public.orders",
			Sizes:     sizes,
			Small:     20 * ms,
			Large:     20 * ms,
			Estimate:  20 * ms,
		}},
	}
}

func failsResult() estimate.Result {
	return estimate.Result{
		Migration:  "005_add_index.sql",
		Status:     estimate.StatusFails,
		MaxBlock:   time.Second,
		FailedSQL:  "CREATE INDEX CONCURRENTLY orders_note ON orders (note)",
		FailedCode: "25001",
		Error:      "ERROR: CREATE INDEX CONCURRENTLY cannot run inside a transaction block (SQLSTATE 25001)",
		Hint:       "try --tx none",
	}
}

func sampledResult() estimate.Result {
	return estimate.Result{
		Migration: "008_index.sql",
		Status:    estimate.StatusOK,
		MaxBlock:  time.Second,
		Statements: []estimate.StatementReport{{
			SQL:       "CREATE INDEX CONCURRENTLY events_at ON audit.events (at)",
			Locks:     []estimate.LockReport{lock("audit.events", "ShareUpdateExclusiveLock", 250*time.Second)},
			SizeTable: "audit.events",
			Sizes:     estimate.Sizes{Small: 250_000, Large: 1_000_000, Prod: 312_500_000},
			Small:     200 * ms,
			Large:     800 * ms,
			Estimate:  250 * time.Second,
			Grows:     true,
			Sampled:   true,
		}},
		Warnings: []string{"table audit.events has no primary key, so it gets no traffic"},
	}
}

func render(t *testing.T, r estimate.Result, format string) string {
	t.Helper()
	var b strings.Builder
	if err := Write(&b, r, format); err != nil {
		t.Fatal(err)
	}
	return b.String()
}

func TestGolden(t *testing.T) {
	tests := []struct {
		golden, format string
		result         estimate.Result
	}{
		{"blocks.golden", "text", blocksResult()},
		{"blocks.md.golden", "markdown", blocksResult()},
		{"held.golden", "text", heldResult()},
		{"ok.golden", "text", okResult()},
		{"fails.golden", "text", failsResult()},
		{"fails.md.golden", "markdown", failsResult()},
		{"sampled.golden", "text", sampledResult()},
	}
	for _, test := range tests {
		t.Run(test.golden, func(t *testing.T) {
			want, err := os.ReadFile(filepath.Join("testdata", test.golden))
			if err != nil {
				t.Fatal(err)
			}
			if got := render(t, test.result, test.format); got != string(want) {
				t.Errorf("got:\n%s\nwant:\n%s", got, want)
			}
		})
	}
}

func wantLines(t *testing.T, output string, lines ...string) {
	t.Helper()
	for _, line := range lines {
		if !strings.Contains("\n"+output, "\n"+line+"\n") {
			t.Errorf("no line %q in:\n%s", line, output)
		}
	}
}

func TestHintComesFromHintOnly(t *testing.T) {
	r := failsResult()
	r.Hint = ""
	for _, format := range []string{"text", "markdown"} {
		if got := render(t, r, format); strings.Contains(got, "Hint") {
			t.Errorf("%s has a hint:\n%s", format, got)
		}
	}
}

func TestRowLocksAndRewrittenTables(t *testing.T) {
	r := blocksResult()
	r.Statements[0].Locks = []estimate.LockReport{lock("public.orders", observe.RowLocks, 80*time.Second)}
	r.Statements[0].Rewritten = []string{"audit.log", "public.items"}
	wantLines(t, render(t, r, "text"),
		"  Lock:      row locks on orders (blocks writes to the changed rows)",
		"  Rewrite:   yes (audit.log, items)")
}

func TestStatementWithoutSizeTable(t *testing.T) {
	r := blocksResult()
	s := &r.Statements[0]
	s.SizeTable, s.Sizes, s.Rewritten = "", estimate.Sizes{}, nil
	s.Small, s.Large, s.Estimate, s.Grows = 30*ms, 20*ms, 30*ms, false
	got := render(t, r, "text")
	wantLines(t, got, "  Measured:  30ms")
	if strings.Contains(got, "Estimate:") {
		t.Errorf("unexpected estimate line:\n%s", got)
	}
}

func TestFailedTraffic(t *testing.T) {
	r := blocksResult()
	r.Load.Failed = 3
	wantLines(t, render(t, r, "text"), "  Delayed:   312 of 400 queries at 1M rows, 3 failed")
}

func TestLongStatement(t *testing.T) {
	sql := "UPDATE orders\n\tSET note = '" + strings.Repeat("é", 120) + "'"
	r := blocksResult()
	r.Statements[0].SQL = sql
	cut := "UPDATE orders SET note = '" + strings.Repeat("é", 74) + "..."
	wantLines(t, render(t, r, "text"), "  "+cut)
	wantLines(t, render(t, r, "markdown"), sql)
	var report struct {
		Statements []struct{ SQL string }
	}
	if err := json.Unmarshal([]byte(render(t, r, "json")), &report); err != nil {
		t.Fatal(err)
	}
	if got := report.Statements[0].SQL; got != sql {
		t.Errorf("JSON SQL is %q", got)
	}
}

func TestMarkdownFence(t *testing.T) {
	sql := "COMMENT ON TABLE orders IS '\n```\n**out**\n````\n'"
	r := blocksResult()
	r.Statements[0].SQL = sql
	wantLines(t, render(t, r, "markdown"), "`````sql\n"+sql+"\n`````")

	r = failsResult()
	r.FailedSQL, r.Error, r.Migration = sql, "near ```", "a`b.sql"
	wantLines(t, render(t, r, "markdown"),
		"## FAILS ``a`b.sql``",
		"`````sql\n"+sql+"\n`````",
		"````\nnear ```\n````")
}

func TestJSONDurations(t *testing.T) {
	r := okResult()
	r.MaxBlock = 1500 * ms
	r.Statements[0].Small = 100*ms + 600*time.Microsecond
	r.Load = &estimate.LoadReport{Rows: 1_000_000, Total: 400, Delayed: 312, Failed: 3}
	output := render(t, r, "json")

	var report map[string]any
	if err := json.Unmarshal([]byte(output), &report); err != nil {
		t.Fatal(err)
	}
	snake := regexp.MustCompile(`^[a-z]+(_[a-z]+)*$`)
	var check func(any)
	check = func(value any) {
		switch v := value.(type) {
		case map[string]any:
			for key, child := range v {
				if !snake.MatchString(key) {
					t.Errorf("key %q is not snake_case", key)
				}
				check(child)
			}
		case []any:
			for _, child := range v {
				check(child)
			}
		}
	}
	check(report)

	for _, want := range []string{
		`"max_block_ms": 1500`,
		`"small_ms": 101`,
		`"large_ms": 400`,
		`"estimate_ms": 4000`,
		`"table": "public.orders"`,
		`"mode": "AccessShareLock"`,
		`"warnings": []`,
		`"rewritten": []`,
		`"delayed": 312`,
	} {
		if !strings.Contains(output, want) {
			t.Errorf("no %s in:\n%s", want, output)
		}
	}
}

func TestJSONFailure(t *testing.T) {
	output := render(t, failsResult(), "json")
	for _, want := range []string{
		`"status": "FAILS"`,
		`"statements": []`,
		`"failed_code": "25001"`,
		`"hint": "try --tx none"`,
	} {
		if !strings.Contains(output, want) {
			t.Errorf("no %s in:\n%s", want, output)
		}
	}
}

func TestDurationsAndRows(t *testing.T) {
	for d, want := range map[time.Duration]string{
		400 * ms:                      "400ms",
		999*ms + 600*time.Microsecond: "1s",
		1649 * ms:                     "1.6s",
		9960 * ms:                     "10s",
		119 * time.Second:             "119s",
		120 * time.Second:             "2m0s",
		250 * time.Second:             "4m10s",
	} {
		if got := formatDuration(d); got != want {
			t.Errorf("formatDuration(%v) = %q, want %q", d, got, want)
		}
	}
	for n, want := range map[int64]string{
		500: "500", 62_500: "62.5k", 250_000: "250k", 999_999: "1M", 1_000_000: "1M", 50_000_000: "50M",
	} {
		if got := FormatRows(n); got != want {
			t.Errorf("FormatRows(%d) = %q, want %q", n, got, want)
		}
	}
}

func TestUnknownFormat(t *testing.T) {
	var b strings.Builder
	if err := Write(&b, blocksResult(), "xml"); err == nil {
		t.Error("no error")
	}
	if b.Len() != 0 {
		t.Errorf("wrote %q", b.String())
	}
}

func TestLockHeldNote(t *testing.T) {
	const lockLine = "  Lock:      ACCESS EXCLUSIVE on orders (blocks reads and writes)"
	tests := []struct {
		name            string
		sampled         bool
		statement, held time.Duration
		note            string
	}{
		{"equal after rounding", false, 80 * time.Second, 80*time.Second + 3*ms, ""},
		{"sampled, equal after rounding", true, 80 * time.Second, 80*time.Second - 3*ms, ""},
		{"sampled, shorter than the statement", true, 80 * time.Second, 2 * time.Second, ", held ~2s"},
		{"sampled, longer than the statement", true, 2 * time.Second, 3 * time.Second, ", held ~3s"},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			r := blocksResult()
			s := &r.Statements[0]
			s.Sampled, s.Estimate, s.Locks[0].Estimate = test.sampled, test.statement, test.held
			wantLines(t, render(t, r, "text"), lockLine+test.note)
		})
	}
}

func TestMarkdownNames(t *testing.T) {
	for _, test := range []struct{ name, table, shown string }{
		{"mention", "@someorg/team", "@someorg/team"},
		{"newline", "x\n## OK", "x ## OK"},
		{"underscores", "__tmp__", "__tmp__"},
	} {
		t.Run(test.name, func(t *testing.T) {
			table := "public." + test.table
			r := blocksResult()
			s := &r.Statements[0]
			s.Locks = []estimate.LockReport{
				lock(table, "AccessExclusiveLock", 80*time.Second),
				lock(table, observe.RowLocks, 80*time.Second),
			}
			s.Rewritten = []string{table, "audit.log"}
			s.SizeTable, s.Sizes.Assumed = table, true
			r.Warnings = []string{"no production size for table " + table}
			got := render(t, r, "markdown")
			wantLines(t, got,
				"- Lock: ACCESS EXCLUSIVE on `"+test.shown+"` (blocks reads and writes)",
				"- Lock: row locks on `"+test.shown+"` (blocks writes to the changed rows)",
				"- Rewrite: yes (`"+test.shown+"`, `audit.log`)",
				"- Estimate: ~80s at 50M rows (assumed, set `--rows "+test.shown+"=N`)",
				"Warning: `no production size for table public."+test.shown+"`")
		})
	}
}

func TestMarkdownCodeSpans(t *testing.T) {
	r := failsResult()
	r.Migration = "a\r\n\t## OK\x00.sql"
	r.Hint = "try\n## OK"
	r.Warnings = []string{"see @someorg/team"}
	wantLines(t, render(t, r, "markdown"),
		"## FAILS `a ## OK .sql`",
		"Hint: `try ## OK`",
		"Warning: `see @someorg/team`")
}

func TestMarkdownLineEndings(t *testing.T) {
	r := blocksResult()
	r.Statements[0].SQL = "ALTER TABLE orders\r\n\tADD c int\r-- end"
	got := render(t, r, "markdown")
	wantLines(t, got, "```sql\nALTER TABLE orders\n\tADD c int\n-- end\n```")
	if strings.Contains(got, "\r") {
		t.Errorf("carriage return in %q", got)
	}

	r = failsResult()
	r.FailedSQL, r.Error = "SELECT\r\n1", "ERROR: no\r\nDETAIL: none"
	if got := render(t, r, "markdown"); strings.Contains(got, "\r") {
		t.Errorf("carriage return in %q", got)
	}
}
