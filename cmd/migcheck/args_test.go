package main

import (
	"bytes"
	"context"
	"maps"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
	"unicode/utf16"

	"github.com/LucaFlorinMihai/migcheck/internal/migration"
)

const (
	shopSchema = "../../testdata/shop/schema.sql"
	shopSeed   = "../../testdata/shop/seed.sql"
)

// file writes content to a new file and returns its path.
func file(t *testing.T, name, content string) string {
	t.Helper()
	path := filepath.Join(t.TempDir(), name)
	if err := os.WriteFile(path, []byte(content), 0o600); err != nil {
		t.Fatal(err)
	}
	return path
}

func TestParseArgsDefaults(t *testing.T) {
	path := file(t, "001_add.sql", "ALTER TABLE orders ADD c int;")

	cfg, format, err := parseArgs([]string{path, "--schema", shopSchema})
	if err != nil {
		t.Fatalf("parseArgs: %v", err)
	}

	if cfg.Name != "001_add.sql" || cfg.Migration != "ALTER TABLE orders ADD c int;" {
		t.Errorf("Name, Migration = %q, %q", cfg.Name, cfg.Migration)
	}
	if !strings.Contains(cfg.Schema, "CREATE TABLE orders") || cfg.Seed != "" {
		t.Errorf("Schema, Seed = %q, %q", cfg.Schema, cfg.Seed)
	}
	if cfg.Tx != migration.TxSingle || cfg.MaxBlock != time.Second || cfg.PGVersion != "17" || format != "text" {
		t.Errorf("Tx, MaxBlock, PGVersion, format = %q, %s, %q, %q", cfg.Tx, cfg.MaxBlock, cfg.PGVersion, format)
	}
	if len(cfg.Rows) != 0 || cfg.SampleLarge != 0 {
		t.Errorf("Rows, SampleLarge = %v, %d, want none", cfg.Rows, cfg.SampleLarge)
	}
}

func TestParseArgsOptionsAroundTheFile(t *testing.T) {
	path := file(t, "m.sql", "SELECT 1;")

	cfg, format, err := parseArgs([]string{
		"--schema", shopSchema, "--rows", "orders=5", "--tx=none", path,
		"--seed", shopSeed, "--rows", "audit.events=1000000000000", "--rows", "empty=0", "--max-block", "250ms",
		"--pg", "16.4", "--format", "json",
	})
	if err != nil {
		t.Fatalf("parseArgs: %v", err)
	}

	want := map[string]int64{"public.orders": 5, "audit.events": 1_000_000_000_000, "public.empty": 0}
	if !maps.Equal(cfg.Rows, want) {
		t.Errorf("Rows = %v, want %v", cfg.Rows, want)
	}
	if cfg.Name != "m.sql" || !strings.Contains(cfg.Seed, ":rows") {
		t.Errorf("Name, Seed = %q, %q", cfg.Name, cfg.Seed)
	}
	if cfg.Tx != migration.TxNone || cfg.MaxBlock != 250*time.Millisecond || cfg.PGVersion != "16.4" || format != "json" {
		t.Errorf("Tx, MaxBlock, PGVersion, format = %q, %s, %q, %q", cfg.Tx, cfg.MaxBlock, cfg.PGVersion, format)
	}
}

func TestParseArgsReadsUTF16(t *testing.T) {
	data := []byte{0xff, 0xfe}
	for _, u := range utf16.Encode([]rune("SELECT 1;")) {
		data = append(data, byte(u), byte(u>>8))
	}
	path := file(t, "m.sql", string(data))

	cfg, _, err := parseArgs([]string{path, "--schema", path, "--seed", path})
	if err != nil {
		t.Fatalf("parseArgs: %v", err)
	}
	if cfg.Migration != "SELECT 1;" || cfg.Schema != "SELECT 1;" || cfg.Seed != "SELECT 1;" {
		t.Errorf("Migration, Schema, Seed = %q, %q, %q", cfg.Migration, cfg.Schema, cfg.Seed)
	}
}

func TestParseArgsErrors(t *testing.T) {
	path := file(t, "m.sql", "SELECT 1;")
	missing := filepath.Join(t.TempDir(), "missing.sql")
	with := func(args ...string) []string { return append([]string{path, "--schema", shopSchema}, args...) }

	tests := []struct {
		name string
		args []string
		want string // part of the error
	}{
		{"no schema", []string{path}, "--schema"},
		{"no file", []string{"--schema", shopSchema}, "migration file"},
		{"two files", with(path), "migration file"},
		{"unknown option", with("--nope"), "nope"},
		{"rows without a number", with("--rows", "orders"), "orders"},
		{"rows without a table", with("--rows", "=5"), "=5"},
		{"rows with too many dots", with("--rows", "a.b.c=5"), "a.b.c"},
		{"rows with an empty schema", with("--rows", ".orders=5"), ".orders"},
		{"negative rows", with("--rows", "orders=-1"), "orders=-1"},
		{"too many rows", with("--rows", "orders=1000000000001"), "1000000000001"},
		{"unknown tx mode", with("--tx", "maybe"), "maybe"},
		{"unknown format", with("--format", "xml"), "xml"},
		{"old postgres", with("--pg", "12"), "12"},
		{"image tag", with("--pg", "17-alpine"), "17-alpine"},
		{"other image", with("--pg", "17@sha256:abc"), "sha256"},
		{"patch version", with("--pg", "17.1.2"), "17.1.2"},
		{"negative limit", with("--max-block", "-1s"), "-1s"},
		{"missing migration", []string{missing, "--schema", shopSchema}, "missing.sql"},
		{"missing schema", []string{path, "--schema", missing}, "--schema"},
		{"missing seed", with("--seed", missing), "--seed"},
		// The generator must not silently replace the user's file.
		{"empty seed", with("--seed", file(t, "empty.sql", "")), "empty"},
		{"blank seed", with("--seed", file(t, "blank.sql", "\ufeff \r\n\t\n")), "empty"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			_, _, err := parseArgs(tt.args)
			if err == nil {
				t.Fatalf("parseArgs(%q) succeeded, want an error", tt.args)
			}
			if !strings.Contains(err.Error(), tt.want) {
				t.Errorf("error = %q, want it to mention %q", err, tt.want)
			}
		})
	}
}

// Every case here fails or ends before Docker is needed.
func TestRunWithoutServer(t *testing.T) {
	path := file(t, "m.sql", "SELECT 1;")
	down := file(t, "down.sql", "-- +goose Up\nSELECT 1;\n-- +goose Down\nSELECT 2;\n")

	tests := []struct {
		name           string
		args           []string
		code           int
		stdout, stderr string // part of each; "" means that nothing is written
	}{
		{"no command", nil, 2, "", "Usage:"},
		{"unknown command", []string{"walk"}, 2, "", "Usage:"},
		{"help", []string{"--help"}, 0, "Usage:", ""},
		{"help of run", []string{"run", "--help"}, 0, "Usage:", ""},
		{"bad argument", []string{"run", path}, 2, "", "--schema"},
		{"empty seed", []string{"run", path, "--schema", shopSchema, "--seed", file(t, "empty.sql", "\n")}, 2, "", "--seed"},
		{"down section", []string{"run", down, "--schema", shopSchema, "--seed", shopSeed}, 2, "", "down section"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			var stdout, stderr bytes.Buffer
			code := run(context.Background(), tt.args, &stdout, &stderr)
			if code != tt.code {
				t.Errorf("exit code = %d, want %d", code, tt.code)
			}
			for _, out := range []struct{ name, got, want string }{
				{"stdout", stdout.String(), tt.stdout},
				{"stderr", stderr.String(), tt.stderr},
			} {
				if (out.want == "" && out.got != "") || !strings.Contains(out.got, out.want) {
					t.Errorf("%s = %q, want %q", out.name, out.got, out.want)
				}
			}
		})
	}
}
