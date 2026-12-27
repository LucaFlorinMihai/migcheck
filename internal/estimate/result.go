package estimate

import (
	"cmp"
	"fmt"
	"maps"
	"slices"
	"strings"
	"time"

	"migcheck/internal/migration"
	"migcheck/internal/observe"
)

// Status is the verdict on a migration.
type Status string

const (
	StatusOK     Status = "OK"
	StatusBlocks Status = "BLOCKS"
	StatusFails  Status = "FAILS"
)

// LockReport is how long a lock on a table is expected to last in production.
type LockReport struct {
	Table, Mode               string
	BlocksReads, BlocksWrites bool
	Estimate                  time.Duration
}

// StatementReport is what one statement of the migration is expected to do.
type StatementReport struct {
	SQL       string
	Locks     []LockReport // the ones that earlier statements did not hold
	Rewritten []string
	// SizeTable is the table that Sizes belong to. It is empty, and Sizes is
	// zero, if the statement concerns no table of known size.
	SizeTable              string
	Sizes                  Sizes
	Small, Large, Estimate time.Duration // Small and Large are measured medians
	Grows                  bool
	Sampled                bool // ran outside a transaction, so lock times were sampled
}

// LoadReport is what happened to the traffic that ran during the migration.
type LoadReport struct {
	Rows                   int64
	Total, Delayed, Failed int
}

// Result is the outcome of checking a migration.
type Result struct {
	Migration  string
	Status     Status
	MaxBlock   time.Duration
	Statements []StatementReport
	Load       *LoadReport
	Warnings   []string
	FailedSQL  string
	FailedCode string // SQLSTATE
	Error      string
}

// Input is what Evaluate needs. All runs are of the same migration, so they have
// the same units and statements, and there is at least one at each volume.
type Input struct {
	Migration    string
	Small, Large []observe.Run
	Sizes        map[string]Sizes // by table, as "public.orders"
	MaxBlock     time.Duration
}

// Evaluate estimates from the runs how long the migration would block
// production.
func Evaluate(in Input) Result {
	result := Result{Migration: in.Migration, Status: StatusOK, MaxBlock: in.MaxBlock}
	unsized := map[string]bool{}
	for u, unit := range in.Large[0].Units {
		reports := evaluateUnit(in, u, unsized)
		if unit.Tx {
			holdUntilCommit(reports)
		}
		result.Statements = append(result.Statements, reports...)
	}
	for _, table := range slices.Sorted(maps.Keys(unsized)) {
		result.Warnings = append(result.Warnings,
			fmt.Sprintf("no production size for table %s, so no estimate is scaled by it", table))
	}
	for _, s := range result.Statements {
		for _, l := range s.Locks {
			if (l.BlocksReads || l.BlocksWrites) && l.Estimate > in.MaxBlock {
				result.Status = StatusBlocks
			}
		}
	}
	return result
}

// evaluateUnit reports on the statements of unit u, each on its own. It adds to
// unsized the locked tables that have no size.
func evaluateUnit(in Input, u int, unsized map[string]bool) []StatementReport {
	unit := in.Large[0].Units[u]
	locked := map[string]bool{} // by this statement and the ones before it
	var reports []StatementReport
	for i, first := range unit.Statements {
		small, large := measured(in.Small, u, i), measured(in.Large, u, i)
		all := slices.Concat(small, large)

		var newly, rewritten []string
		modes := map[observe.Lock]bool{} // table and mode only
		for _, s := range all {
			for _, l := range s.Locks {
				modes[observe.Lock{Table: l.Table, Mode: l.Mode}] = true
				newly = append(newly, l.Table)
				locked[l.Table] = true
				if _, ok := in.Sizes[l.Table]; !ok {
					unsized[l.Table] = true
				}
			}
			rewritten = append(rewritten, s.Rewritten...)
		}
		slices.Sort(rewritten)

		report := StatementReport{
			SQL:       first.SQL,
			Rewritten: slices.Compact(rewritten),
			Small:     median(durations(small)),
			Large:     median(durations(large)),
			Sampled:   !unit.Tx,
		}
		report.SizeTable = largest(candidates(first.SQL, newly, locked, in.Sizes), in.Sizes)
		report.Sizes = in.Sizes[report.SizeTable]

		// Without a table the two volumes are equal, so the model is constant.
		model := Fit(report.Sizes.Small, report.Sizes.Large, durations(small), durations(large))
		report.Estimate = model.At(report.Sizes.Prod)
		report.Grows = model.Grows

		for _, key := range slices.SortedFunc(maps.Keys(modes), compareLocks) {
			l := LockReport{Table: key.Table, Mode: key.Mode}
			l.BlocksReads, l.BlocksWrites = blocks(key.Mode)
			// In a transaction the estimate comes from holdUntilCommit.
			if !unit.Tx {
				held := Fit(report.Sizes.Small, report.Sizes.Large, heldTimes(small, key), heldTimes(large, key))
				l.Estimate = held.At(report.Sizes.Prod)
			}
			report.Locks = append(report.Locks, l)
		}
		reports = append(reports, report)
	}
	return reports
}

// holdUntilCommit sets the estimate of each lock of a transaction to the time
// from its statement to the last one.
func holdUntilCommit(reports []StatementReport) {
	var rest time.Duration
	for i := len(reports) - 1; i >= 0; i-- {
		rest += reports[i].Estimate
		for j := range reports[i].Locks {
			reports[i].Locks[j].Estimate = rest
		}
	}
}

// measured returns statement i of unit u as each run saw it.
func measured(runs []observe.Run, u, i int) []observe.Statement {
	statements := make([]observe.Statement, len(runs))
	for r, run := range runs {
		statements[r] = run.Units[u].Statements[i]
	}
	return statements
}

func durations(statements []observe.Statement) []time.Duration {
	d := make([]time.Duration, len(statements))
	for i, s := range statements {
		d[i] = s.Duration
	}
	return d
}

// heldTimes returns how long the lock was held in the runs that saw it.
func heldTimes(statements []observe.Statement, key observe.Lock) []time.Duration {
	var held []time.Duration
	for _, s := range statements {
		for _, l := range s.Locks {
			if l.Table == key.Table && l.Mode == key.Mode {
				held = append(held, l.Held)
			}
		}
	}
	return held
}

// candidates returns the tables that sql may work on: the ones it newly locks
// and the ones it names. A name without a schema matches the locked tables with
// that name. A statement may work on any locked table if it names nothing, or if
// it newly locks nothing and none of its names is a known table: they can be of
// indexes, views or tables that the migration creates.
func candidates(sql string, newly []string, locked map[string]bool, sizes map[string]Sizes) []string {
	// The SQL was parsed before it ran. On an error there are no names, which
	// leaves every locked table.
	names, _ := migration.TableNames(sql)
	var named []string
	for _, name := range names {
		if strings.Contains(name, ".") {
			if _, sized := sizes[name]; sized || locked[name] {
				named = append(named, name)
			}
			continue
		}
		for table := range locked {
			if _, relation, _ := strings.Cut(table, "."); relation == name {
				named = append(named, table)
			}
		}
	}
	tables := slices.Concat(newly, named)
	if len(names) == 0 || len(tables) == 0 {
		return slices.Collect(maps.Keys(locked)) // includes newly
	}
	return tables
}

// largest returns the table with the most rows in production among the ones that
// have a size, or "" if none has.
func largest(tables []string, sizes map[string]Sizes) string {
	// Sorted so that equal sizes always give the same table.
	slices.Sort(tables)
	best := ""
	for _, table := range tables {
		size, ok := sizes[table]
		if ok && (best == "" || size.Prod > sizes[best].Prod) {
			best = table
		}
	}
	return best
}

func compareLocks(a, b observe.Lock) int {
	return cmp.Or(strings.Compare(a.Table, b.Table), strings.Compare(a.Mode, b.Mode))
}

// blocks says whether a lock of this mode makes reads and writes wait.
func blocks(mode string) (reads, writes bool) {
	switch mode {
	case "AccessExclusiveLock":
		return true, true
	case "ShareLock", "ShareRowExclusiveLock", "ExclusiveLock", observe.RowLocks:
		return false, true
	}
	return false, false
}
