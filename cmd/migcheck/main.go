// Command migcheck reports whether a Postgres migration would block production.
//
// It exits with 0 if the migration stays under the limit, 1 if it blocks longer
// or fails, and 2 if it could not be measured.
package main

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"io"
	"io/fs"
	"os"
	"os/signal"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"syscall"
	"time"

	"github.com/LucaFlorinMihai/migcheck/internal/check"
	"github.com/LucaFlorinMihai/migcheck/internal/estimate"
	"github.com/LucaFlorinMihai/migcheck/internal/migration"
	"github.com/LucaFlorinMihai/migcheck/internal/report"
)

const (
	exitOK         = 0
	exitVerdict    = 1 // BLOCKS or FAILS
	exitUnmeasured = 2

	minPGMajor = 14
	maxRows    = 1_000_000_000_000
)

const usage = `Usage: migcheck run <migration.sql> --schema <schema.sql> [options]

Runs a Postgres migration in a throwaway container and reports whether it would
block production.

Options:
  --schema file     the schema before the migration (required)
  --seed file       SQL that fills the tables; :rows is the number of rows
                    (default: data generated from the schema)
  --rows table=N    rows of a table in production, 0 or more, repeatable
                    (default 10000000)
  --tx single|none  run the file in one transaction or statement by statement
                    (default single)
  --max-block d     how long reads or writes may be blocked (default 1s)
  --pg version      Postgres version, 14 or newer (default 17)
  --format f        text, markdown or json (default text)

Exit codes: 0 under the limit, 1 over the limit or the migration fails,
2 the migration could not be measured.
`

var pgVersion = regexp.MustCompile(`^([1-9][0-9]*)(\.[0-9]+)?$`)

func main() {
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	code := run(ctx, os.Args[1:], os.Stdout, os.Stderr)
	stop()
	os.Exit(code)
}

// run executes a command line without the program name and returns the exit
// code. stdout only gets the report or the usage that was asked for.
func run(ctx context.Context, args []string, stdout, stderr io.Writer) int {
	if len(args) > 0 {
		switch args[0] {
		case "-h", "-help", "--help":
			fmt.Fprint(stdout, usage)
			return exitOK
		}
	}
	if len(args) == 0 || args[0] != "run" {
		fmt.Fprint(stderr, usage)
		return exitUnmeasured
	}

	cfg, format, err := parseArgs(args[1:])
	if errors.Is(err, flag.ErrHelp) {
		fmt.Fprint(stdout, usage)
		return exitOK
	}
	var result estimate.Result
	if err == nil {
		result, err = check.Run(ctx, cfg, stderr)
	}
	if err != nil {
		// Whatever failed after Ctrl+C failed because of it.
		if ctx.Err() != nil {
			err = errors.New("interrupted")
		}
		fmt.Fprintf(stderr, "migcheck: %v\n", err)
		return exitUnmeasured
	}
	if err := report.Write(stdout, result, format); err != nil {
		fmt.Fprintf(stderr, "migcheck: write the report: %v\n", err)
		return exitUnmeasured
	}
	if result.Status == estimate.StatusOK {
		return exitOK
	}
	return exitVerdict
}

// parseArgs reads the arguments of "run" and the files they name. It returns
// what to check and the format of the report.
func parseArgs(args []string) (check.Config, string, error) {
	var none check.Config
	cfg := check.Config{Rows: map[string]int64{}}
	var schema, seed, tx, format string

	flags := flag.NewFlagSet("run", flag.ContinueOnError)
	flags.SetOutput(io.Discard) // run reports the error
	flags.StringVar(&schema, "schema", "", "")
	flags.StringVar(&seed, "seed", "", "")
	flags.Func("rows", "", func(value string) error { return addRows(cfg.Rows, value) })
	flags.StringVar(&tx, "tx", string(migration.TxSingle), "")
	flags.DurationVar(&cfg.MaxBlock, "max-block", time.Second, "")
	flags.StringVar(&cfg.PGVersion, "pg", "17", "")
	flags.StringVar(&format, "format", "text", "")

	// Parse stops at the first argument that is not an option, and options may
	// also follow the file.
	var files []string
	for {
		if err := flags.Parse(args); err != nil {
			return none, "", err
		}
		if flags.NArg() == 0 {
			break
		}
		files = append(files, flags.Arg(0))
		args = flags.Args()[1:]
	}

	cfg.Tx = migration.TxMode(tx)
	switch {
	case len(files) != 1:
		return none, "", fmt.Errorf("want one migration file, got %d", len(files))
	case schema == "":
		return none, "", errors.New("--schema is required")
	case cfg.Tx != migration.TxSingle && cfg.Tx != migration.TxNone:
		return none, "", fmt.Errorf("unknown --tx %q: use single or none", tx)
	case format != "text" && format != "markdown" && format != "json":
		return none, "", fmt.Errorf("unknown --format %q: use text, markdown or json", format)
	case cfg.MaxBlock < 0:
		return none, "", fmt.Errorf("--max-block %s is negative", cfg.MaxBlock)
	}
	if err := checkPGVersion(cfg.PGVersion); err != nil {
		return none, "", err
	}

	cfg.Name = filepath.Base(files[0])
	for _, f := range []struct {
		what, path string
		text       *string
	}{
		{"the migration", files[0], &cfg.Migration},
		{"--schema", schema, &cfg.Schema},
		{"--seed", seed, &cfg.Seed},
	} {
		if f.path == "" { // only --seed can be
			continue
		}
		text, err := migration.ReadFile(f.path)
		if err != nil {
			// ReadFile calls every file a migration.
			var pathErr *fs.PathError
			if errors.As(err, &pathErr) {
				err = pathErr
			}
			return none, "", fmt.Errorf("read %s: %w", f.what, err)
		}
		// The generator would take the place of an empty seed without a word.
		if f.what == "--seed" && strings.TrimSpace(text) == "" {
			return none, "", fmt.Errorf("--seed %s is empty: leave --seed out to generate data", f.path)
		}
		*f.text = text
	}
	return cfg, format, nil
}

// addRows adds the value of a --rows option, "orders=N" or "schema.table=N".
func addRows(rows map[string]int64, value string) error {
	table, count, _ := strings.Cut(value, "=")
	schema, name, qualified := strings.Cut(table, ".")
	if !qualified {
		schema, name = "public", table
	}
	n, err := strconv.ParseInt(count, 10, 64)
	if schema == "" || name == "" || strings.Contains(name, ".") || err != nil || n < 0 || n > maxRows {
		return fmt.Errorf("want table=N or schema.table=N with N from 0 to %d", int64(maxRows))
	}
	rows[schema+"."+name] = n
	return nil
}

// checkPGVersion accepts a major or major.minor version and nothing else,
// because it becomes part of an image name.
func checkPGVersion(version string) error {
	if m := pgVersion.FindStringSubmatch(version); m != nil {
		if major, err := strconv.Atoi(m[1]); err == nil && major >= minPGMajor {
			return nil
		}
	}
	return fmt.Errorf("unsupported --pg %q: use a version such as 17 or 17.2, %d or newer", version, minPGMajor)
}
