// Package migration reads a Postgres migration file and splits it into transactions.
package migration

import (
	"fmt"
	"os"

	"golang.org/x/text/encoding/unicode"
	"golang.org/x/text/transform"
)

// ReadFile returns the content of a migration file as UTF-8. A byte order mark
// selects UTF-8 or UTF-16 and is removed: PowerShell redirection writes both.
// A file without one is returned byte for byte.
func ReadFile(path string) (string, error) {
	data, err := os.ReadFile(path)
	if err != nil {
		return "", fmt.Errorf("read migration: %w", err)
	}
	text, _, err := transform.Bytes(unicode.BOMOverride(transform.Nop), data)
	if err != nil {
		return "", fmt.Errorf("decode migration %s: %w", path, err)
	}
	return string(text), nil
}
