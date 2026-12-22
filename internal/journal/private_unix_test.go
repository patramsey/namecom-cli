//go:build !windows

package journal

import (
	"io/fs"
	"os"
	"path/filepath"
	"testing"
)

// TestAdd_Private: entries are 0600 in 0700 directories, one left open is
// closed, and a link is not followed.
func TestAdd_Private(t *testing.T) {
	state := filepath.Join(t.TempDir(), "state")
	t.Setenv(EnvDir, state)
	if err := os.MkdirAll(filepath.Join(state, "journal"), 0o755); err != nil { //nolint:gosec // the loose mode is the case under test
		t.Fatal(err)
	}
	if err := Add(newEntry(testScope(), "192.0.2.1")); err != nil {
		t.Fatal(err)
	}
	files := 0
	err := filepath.WalkDir(filepath.Join(state, "journal"), func(path string, d fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		info, err := d.Info()
		if err != nil {
			return err
		}
		want := fs.FileMode(0o600)
		if d.IsDir() {
			want = 0o700
		} else {
			files++
		}
		if got := info.Mode().Perm(); got != want {
			t.Errorf("%s is %#o, want %#o", path, got, want)
		}
		return nil
	})
	if err != nil || files != 1 {
		t.Errorf("found %d files, %v; want 1", files, err)
	}

	linked := t.TempDir()
	if err := os.Symlink(t.TempDir(), filepath.Join(linked, "journal")); err != nil {
		t.Fatal(err)
	}
	t.Setenv(EnvDir, linked)
	if err := Add(newEntry(testScope(), "192.0.2.1")); err == nil {
		t.Error("a journal directory that is a link was used")
	}
}
