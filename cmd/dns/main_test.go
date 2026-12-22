package dns

import (
	"os"
	"testing"

	"github.com/patramsey/namecom-cli/internal/journal"
)

// TestMain points the DNS journal at a temporary directory for the whole
// package, so no test adds to the developer's own history or undoes from it.
func TestMain(m *testing.M) {
	dir, err := os.MkdirTemp("", "namecom-state-")
	if err != nil {
		panic(err)
	}
	if err := os.Setenv(journal.EnvDir, dir); err != nil {
		panic(err)
	}
	code := m.Run()
	_ = os.RemoveAll(dir)
	os.Exit(code)
}
