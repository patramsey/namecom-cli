//go:build !windows

package journal

import (
	"fmt"
	"io/fs"
	"os"
	"syscall"
)

// checkPrivate refuses a journal directory another user owns, and closes one
// others can open.
func checkPrivate(dir string, info fs.FileInfo) error {
	if st, ok := info.Sys().(*syscall.Stat_t); ok && int(st.Uid) != os.Geteuid() {
		return fmt.Errorf("%s is owned by another user (uid %d)", dir, st.Uid)
	}
	if info.Mode().Perm()&0o077 != 0 {
		return os.Chmod(dir, 0o700) //nolint:gosec // G302: a directory needs its execute bit
	}
	return nil
}
