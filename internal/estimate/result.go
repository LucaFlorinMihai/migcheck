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

// DelayedAfter is how long a query takes to count as delayed, and how long a
// lock must be held to explain such a delay.
const DelayedAfter = 100 * time.Millisecond

// LockReport is how long a lock on a table or view is expected to last in
// production.
type LockReport struct {
	Table, Mode               string
	View                      bool // Table is a view or a materialized view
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
	// worst is the longest that the statement can take in production, as far as
	// the measurements can tell.
	worst time.Duration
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
	Hint       string // what to try about Error, if anything
	// longestBlock is the longest that a lock which blocks reads or writes of a
	// table was held at the large volume, as measured. Views do not count,
	// because the traffic does not use them.
	longestBlock time.Duration
}

// AddLoad sets the Load of r to the run with the median number of delayed
// queries among runs, which are those at the large volume, unless no query was
// sent. It warns if the delays of a migration that is OK have no lock to show.
func (r *Result) AddLoad(runs []LoadReport) {
	if len(runs) == 0 {
		return
	}
	sorted := slices.SortedFunc(slices.Values(runs), func(a, b LoadReport) int { return cmp.Compare(a.Delayed, b.Delayed) })
	load := sorted[(len(sorted)-1)/2]
	if load.Total == 0 {
		return
	}
	r.Load = &load
	if r.Status == StatusOK && load.Delayed*100 > load.Total && r.longestBlock < DelayedAfter {
		r.Warnings = append(r.Warnings, "queries were delayed although no lock was held long enough to explain it")
	}
}

// Input is what Evaluate needs. All runs are of the same migration, so they have
// the same units and statements, and there is at least one at each volume.
// Sizes[t].Small and Sizes[t].Large must be the row counts really loaded into t
// for the Small and Large runs, because the slope of a model depends on them.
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
	locked := map[string]bool{} // by the statements evaluated so far
	var worst time.Duration     // the longest that a lock which blocks can be held in production
	for u, unit := range in.Large[0].Units {
		reports, sampled, sampledWorst := evaluateUnit(in, u, locked, unsized)
		result.longestBlock = max(result.longestBlock, sampled)
		worst = max(worst, sampledWorst)
		if unit.Tx {
			measured, committed := holdUntilCommit(reports)
			result.longestBlock = max(result.longestBlock, measured)
			worst = max(worst, committed)
		}
		result.Statements = append(result.Statements, reports...)
	}
	for _, table := range slices.Sorted(maps.Keys(unsized)) {
		result.Warnings = append(result.Warnings,
			fmt.Sprintf("no production size for table %s, so no estimate is scaled by it", table))
	}
	// Whether a deadlock happens is chance, so the pattern is reported. The runs
	// can differ in what they saw.
	relocked := map[string]bool{}
	for _, run := range slices.Concat(in.Small, in.Large) {
		for _, unit := range run.Units {
			for _, r := range Relocks(unit) {
				relocked[r.Table] = true
			}
		}
	}
	for _, table := range slices.Sorted(maps.Keys(relocked)) {
		result.Warnings = append(result.Warnings, fmt.Sprintf("%s is changed and then locked in the same transaction: "+
			"queries that change the same rows can deadlock with it", table))
	}
	for _, s := range result.Statements {
		for _, l := range s.Locks {
			if (l.BlocksReads || l.BlocksWrites) && l.Estimate > in.MaxBlock {
				result.Status = StatusBlocks
			}
		}
	}
	if result.Status == StatusOK && worst > in.MaxBlock {
		// Rounded up, so that it does not read as the limit itself.
		shown := (worst + time.Millisecond - 1).Truncate(time.Millisecond)
		result.Warnings = append(result.Warnings, fmt.Sprintf("this OK is not certain: the measurements cannot rule out "+
			"that a lock which blocks is held for %v in production, more than the limit of %v", shown, in.MaxBlock))
	}
	return result
}

// Relock is a table that a transaction changes and then locks.
type Relock struct {
	Table string
	SQL   string // the statement that takes the lock
}

// Relocks returns the tables whose rows unit changes and that a later statement
// locks against writes, if no such lock was held before the change. A query that
// changes one of those rows waits for the transaction while it holds its own
// lock on the table, which the transaction then waits for.
func Relocks(unit observe.Unit) []Relock {
	if !unit.Tx {
		return nil
	}
	var relocks []Relock
	changed := map[string]bool{} // by an earlier statement, while writes were let in
	guarded := map[string]bool{} // locked against writes by an earlier statement
	for _, s := range unit.Statements {
		var locked []string
		for _, l := range s.Locks {
			if _, writes := blocks(l); !writes || l.Mode == observe.RowLocks {
				continue
			}
			locked = append(locked, l.Table)
			if changed[l.Table] {
				relocks = append(relocks, Relock{Table: l.Table, SQL: s.SQL})
				delete(changed, l.Table) // each table once
				guarded[l.Table] = true
			}
		}
		for _, l := range s.Locks {
			if l.Mode == observe.RowLocks && !guarded[l.Table] {
				changed[l.Table] = true
			}
		}
		// Only now: the order of the locks within a statement is not known.
		for _, table := range locked {
			guarded[table] = true
		}
	}
	return relocks
}

// evaluateUnit reports on the statements of unit u, each on its own. It adds to
// locked the tables that they lock, and to unsized those of them that have no
// size. Views have none of their own. Outside a transaction, longestBlock is the
// longest that a lock which blocks a table was seen at the large volume, and
// worst the longest that one which blocks a table or view can be held in
// production.
func evaluateUnit(in Input, u int, locked, unsized map[string]bool) (reports []StatementReport,
	longestBlock, worst time.Duration) {
	unit := in.Large[0].Units[u]
	for i, first := range unit.Statements {
		small, large := measured(in.Small, u, i), measured(in.Large, u, i)
		all := slices.Concat(small, large)

		var newly, rewritten []string
		modes := map[observe.Lock]bool{} // without the time held
		for _, s := range all {
			for _, l := range s.Locks {
				modes[observe.Lock{Table: l.Table, View: l.View, Mode: l.Mode}] = true
				if l.View {
					continue
				}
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
		rewrites := len(report.Rewritten) > 0
		// Runs are only ever late, so the fastest large one bounds the time there.
		report.worst = max(model.withMargin(report.Sizes, rewrites), worstCase(slices.Min(durations(large)), report.Sizes))

		for _, key := range slices.SortedFunc(maps.Keys(modes), compareLocks) {
			l := LockReport{Table: key.Table, View: key.View, Mode: key.Mode}
			l.BlocksReads, l.BlocksWrites = blocks(key)
			// In a transaction the estimate comes from holdUntilCommit.
			if !unit.Tx {
				held := Fit(report.Sizes.Small, report.Sizes.Large, heldTimes(small, key), heldTimes(large, key))
				l.Estimate = held.At(report.Sizes.Prod)
				if l.BlocksReads || l.BlocksWrites {
					if !l.View {
						longestBlock = max(longestBlock, median(heldTimes(large, key)))
					}
					atLarge := slices.Min(heldAtMost(large, key))
					worst = max(worst, held.withMargin(report.Sizes, rewrites), worstCase(atLarge, report.Sizes))
				}
			}
			report.Locks = append(report.Locks, l)
		}
		reports = append(reports, report)
	}
	return reports, longestBlock, worst
}

// holdUntilCommit sets the estimate of each lock of a transaction to the time
// from its statement to the last one. Of the locks which block, it returns the
// longest of those times as measured at the large volume, for a table, and the
// longest that one can be held in production, for a table or view: the worst
// cases of the same statements.
func holdUntilCommit(reports []StatementReport) (longestBlock, worst time.Duration) {
	var rest, measured, atWorst time.Duration
	for i := len(reports) - 1; i >= 0; i-- {
		rest += reports[i].Estimate
		measured += reports[i].Large
		atWorst += reports[i].worst
		for j, l := range reports[i].Locks {
			reports[i].Locks[j].Estimate = rest
			if l.BlocksReads || l.BlocksWrites {
				if !l.View {
					longestBlock = max(longestBlock, measured)
				}
				worst = max(worst, atWorst)
			}
		}
	}
	return longestBlock, worst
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

// heldAtMost returns for each run the longest that the lock can have been held
// by its statement, which ran outside a transaction. Sampling missed less than
// Blind of it before the first read that saw it and after the last one, or all of
// a lock held for less than that. It was never held longer than the statement ran.
func heldAtMost(statements []observe.Statement, key observe.Lock) []time.Duration {
	atMost := make([]time.Duration, len(statements))
	for i, s := range statements {
		blind := max(s.Blind, observe.SampleInterval)
		atMost[i] = blind
		for _, l := range s.Locks {
			if l.Table == key.Table && l.Mode == key.Mode {
				// Held counts one interval on top of the time from read to read.
				atMost[i] = l.Held - observe.SampleInterval + 2*blind
			}
		}
		atMost[i] = min(atMost[i], s.Duration)
	}
	return atMost
}

// candidates returns the tables that sql may work on: the ones it newly locks
// and the tracked ones it names, where a name without a schema matches the
// locked tables with that name. If it names nothing, or one of its names matches
// no tracked table, it may also work on any table locked so far: the name can be
// of an index, a view or a table that the migration created from one of them.
func candidates(sql string, newly []string, locked map[string]bool, sizes map[string]Sizes) []string {
	// The SQL was parsed before it ran. On an error there are no names, which
	// adds every locked table.
	names, _ := migration.TableNames(sql)
	tables := slices.Clone(newly)
	unknown := len(names) == 0
	for _, name := range names {
		matched := len(tables)
		if strings.Contains(name, ".") {
			if _, sized := sizes[name]; sized || locked[name] {
				tables = append(tables, name)
			}
		} else {
			for table := range locked {
				if _, relation, _ := strings.Cut(table, "."); relation == name {
					tables = append(tables, table)
				}
			}
		}
		unknown = unknown || len(tables) == matched
	}
	if unknown {
		tables = slices.AppendSeq(tables, maps.Keys(locked))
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

// blocks says whether l makes reads and writes wait. For a view only the lock
// that stops its readers counts: a refresh also takes modes that stop the writes
// of a table, and nothing else writes to a materialized view. So a lock that
// stops only the writes through a plain view, as of CREATE TRIGGER, is left out.
func blocks(l observe.Lock) (reads, writes bool) {
	if l.View && l.Mode != "AccessExclusiveLock" {
		return false, false
	}
	switch l.Mode {
	case "AccessExclusiveLock":
		return true, true
	case "ShareLock", "ShareRowExclusiveLock", "ExclusiveLock", observe.RowLocks:
		return false, true
	}
	return false, false
}
