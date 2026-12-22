//go:build !windows

package pager

import "os/exec"

func shell(command string) *exec.Cmd {
	return exec.Command("sh", "-c", command) //nolint:gosec // the user's own NAMECOM_PAGER or PAGER; no server data is in it
}

// notStarted reports whether a shell exiting with code could not run the
// command: 127 is not found and 126 not executable.
func notStarted(code int) bool { return code == 126 || code == 127 }
