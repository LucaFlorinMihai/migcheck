// Package report renders the result of checking a migration.
package report

import (
	"fmt"
	"io"
	"math"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/LucaFlorinMihai/migcheck/internal/estimate"
	"github.com/LucaFlorinMihai/migcheck/internal/observe"
)

const (
	maxSQL        = 100 // runes of a statement in the text report
	syntheticData = "Estimates come from synthetic data on this machine, not production."
	// sampledLocks refers to the interval at which package observe reads locks.
	sampledLocks = "Locks shorter than 10ms may be missed"
)

// Write renders r in format, which is "text", "markdown" or "json".
func Write(w io.Writer, r estimate.Result, format string) error {
	var out []byte
	switch format {
	case "text":
		out = renderText(r)
	case "markdown":
		out = renderMarkdown(r)
	case "json":
		var err error
		if out, err = renderJSON(r); err != nil {
			return err
		}
	default:
		return fmt.Errorf("unknown format %q: use text, markdown or json", format)
	}
	_, err := w.Write(out)
	return err
}

func renderText(r estimate.Result) []byte {
	var b strings.Builder
	fmt.Fprintf(&b, "%s  %s\n", r.Status, r.Migration)
	line := func(label, value string) {
		fmt.Fprintf(&b, "  %-11s%s\n", label+":", value)
	}
	if r.Status == estimate.StatusFails {
		b.WriteString("\n")
		if r.FailedSQL != "" {
			fmt.Fprintf(&b, "  %s\n", oneLine(r.FailedSQL))
		}
		if r.Error != "" {
			line("Error", strings.Join(strings.Fields(r.Error), " "))
		}
	} else {
		for _, s := range r.Statements {
			fmt.Fprintf(&b, "\n  %s\n", oneLine(s.SQL))
			for _, d := range details(s, plain) {
				line(d.label, d.value)
			}
		}
	}
	if r.Hint != "" {
		fmt.Fprintf(&b, "  Hint: %s\n", r.Hint)
	}
	if r.Load != nil {
		b.WriteString("\n")
		line("Delayed", delayed(*r.Load))
	}
	if w := warnings(r); len(w) > 0 {
		b.WriteString("\n")
		for _, warning := range w {
			fmt.Fprintf(&b, "  Warning: %s\n", warning)
		}
	}
	if r.Status != estimate.StatusFails {
		fmt.Fprintf(&b, "\n  %s\n", syntheticData)
	}
	return []byte(b.String())
}

// oneLine collapses the whitespace of sql and cuts it to maxSQL runes.
func oneLine(sql string) string {
	line := []rune(strings.Join(strings.Fields(sql), " "))
	if len(line) > maxSQL {
		return string(line[:maxSQL]) + "..."
	}
	return string(line)
}

// plain is the name format of the text report: names as they are.
func plain(name string) string { return name }

// The rest is shared by the text and Markdown reports.

type detail struct{ label, value string }

// details returns what a report says about a statement, apart from its SQL.
// Everything taken from the database, which is the table names and the --rows
// option that contains one, goes through format.
func details(s estimate.StatementReport, format func(string) string) []detail {
	var d []detail
	for _, l := range s.Locks {
		if lock := describeLock(l, format); lock != "" {
			lock += heldNote(l, s)
			d = append(d, detail{"Lock", lock})
		}
	}
	if len(d) == 0 {
		d = append(d, detail{"Lock", "none new"})
	}
	d = append(d, detail{"Rewrite", rewrite(s, format)})

	if s.SizeTable == "" {
		// The volumes differ only in other tables, so there is one measured time.
		return append(d, detail{"Measured", formatDuration(max(s.Small, s.Large))})
	}
	growth := "does not grow with table size"
	if s.Grows {
		growth = "grows with table size"
	}
	measured := fmt.Sprintf("%s at %s rows, %s at %s rows (%s)",
		formatDuration(s.Small), FormatRows(s.Sizes.Small),
		formatDuration(s.Large), FormatRows(s.Sizes.Large), growth)
	estimated := fmt.Sprintf("~%s at %s rows", formatDuration(s.Estimate), FormatRows(s.Sizes.Prod))
	if s.Sizes.Assumed {
		estimated += fmt.Sprintf(" (assumed, set %s)", format("--rows "+shortName(s.SizeTable)+"=N"))
	}
	return append(d, detail{"Measured", measured}, detail{"Estimate", estimated})
}

// heldNote says how long l lasts, if that reads differently from the estimate
// of s. Without it a lock that outlasts its statement would not show.
func heldNote(l estimate.LockReport, s estimate.StatementReport) string {
	held := formatDuration(l.Estimate)
	switch {
	case held == formatDuration(s.Estimate):
		return ""
	case s.Sampled: // ran outside a transaction, so there is no commit
		return ", held ~" + held
	}
	return ", held until commit, ~" + held
}

// lockNames are the Postgres names of the modes worth showing. The modes that
// every ordinary query takes are not among them.
var lockNames = map[string]string{
	"ShareUpdateExclusiveLock": "SHARE UPDATE EXCLUSIVE",
	"ShareLock":                "SHARE",
	"ShareRowExclusiveLock":    "SHARE ROW EXCLUSIVE",
	"ExclusiveLock":            "EXCLUSIVE",
	"AccessExclusiveLock":      "ACCESS EXCLUSIVE",
}

// describeLock returns what a report says about l, or "" if it leaves it out.
func describeLock(l estimate.LockReport, format func(string) string) string {
	if l.Mode == observe.RowLocks {
		return fmt.Sprintf("row locks on %s (blocks writes to the changed rows)", format(shortName(l.Table)))
	}
	name, ok := lockNames[l.Mode]
	if !ok {
		return ""
	}
	effect := "neither reads nor writes"
	switch {
	case l.BlocksReads && l.BlocksWrites:
		effect = "reads and writes"
	case l.BlocksWrites:
		effect = "writes"
	}
	return fmt.Sprintf("%s on %s (blocks %s)", name, format(shortName(l.Table)), effect)
}

// rewrite says whether s rewrites tables, and names them unless it is only the
// one that the sizes belong to.
func rewrite(s estimate.StatementReport, format func(string) string) string {
	if len(s.Rewritten) == 0 {
		return "no"
	}
	if !slices.ContainsFunc(s.Rewritten, func(t string) bool { return t != s.SizeTable }) {
		return "yes"
	}
	names := make([]string, len(s.Rewritten))
	for i, table := range s.Rewritten {
		names[i] = format(shortName(table))
	}
	return "yes (" + strings.Join(names, ", ") + ")"
}

func shortName(table string) string {
	return strings.TrimPrefix(table, "public.")
}

func delayed(l estimate.LoadReport) string {
	s := fmt.Sprintf("%d of %d queries at %s rows", l.Delayed, l.Total, FormatRows(l.Rows))
	if l.Failed > 0 {
		s += fmt.Sprintf(", %d failed", l.Failed)
	}
	return s
}

// warnings returns the warnings of r and the ones that follow from it.
func warnings(r estimate.Result) []string {
	if slices.ContainsFunc(r.Statements, func(s estimate.StatementReport) bool { return s.Sampled }) {
		return append(slices.Clip(r.Warnings), sampledLocks)
	}
	return r.Warnings
}

// formatDuration writes d as "400ms", "1.6s", "80s" or "4m10s".
func formatDuration(d time.Duration) string {
	// Each range is chosen by the rounded value, so that 999.6ms is "1s".
	switch {
	case d.Round(time.Millisecond) < time.Second:
		return fmt.Sprintf("%dms", d.Round(time.Millisecond).Milliseconds())
	case d.Round(100*time.Millisecond) < 10*time.Second:
		return strconv.FormatFloat(d.Round(100*time.Millisecond).Seconds(), 'f', -1, 64) + "s"
	case d.Round(time.Second) < 2*time.Minute:
		return fmt.Sprintf("%.0fs", d.Round(time.Second).Seconds())
	}
	return d.Round(time.Second).String()
}

// FormatRows writes a row count as "500", "62.5k" or "50M".
func FormatRows(n int64) string {
	unit, suffix := 1.0, ""
	switch {
	case n >= 999_950: // would round to 1000k
		unit, suffix = 1e6, "M"
	case n >= 1000:
		unit, suffix = 1e3, "k"
	}
	return strconv.FormatFloat(math.Round(float64(n)/unit*10)/10, 'f', -1, 64) + suffix
}
