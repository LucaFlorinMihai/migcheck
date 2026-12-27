package migration

import (
	"errors"
	"io/fs"
	"os"
	"path/filepath"
	"testing"
)

func TestReadFileDecodesByByteOrderMark(t *testing.T) {
	cases := []struct {
		name string
		data []byte
	}{
		{"utf-8", []byte("SELECT 1;")},
		{"utf-8 with BOM", []byte("\xEF\xBB\xBFSELECT 1;")},
		{"utf-16 LE with BOM", []byte("\xFF\xFES\x00E\x00L\x00E\x00C\x00T\x00 \x001\x00;\x00")},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			path := filepath.Join(t.TempDir(), "m.sql")
			if err := os.WriteFile(path, c.data, 0o600); err != nil {
				t.Fatal(err)
			}
			got, err := ReadFile(path)
			if err != nil {
				t.Fatal(err)
			}
			if got != "SELECT 1;" {
				t.Errorf("ReadFile = %q, want %q", got, "SELECT 1;")
			}
		})
	}
}

func TestReadFileMissing(t *testing.T) {
	_, err := ReadFile(filepath.Join(t.TempDir(), "missing.sql"))
	if !errors.Is(err, fs.ErrNotExist) {
		t.Errorf("err = %v, want fs.ErrNotExist", err)
	}
}
