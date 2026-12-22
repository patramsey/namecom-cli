//go:build windows

package pager

import (
	"os/exec"
	"syscall"
)

// shell runs command through cmd.exe, whose command line is passed exactly
// as written: Go's own quoting is not what cmd.exe reads. /d skips AutoRun
// commands, and /s makes cmd strip only the outer quotes.
func shell(command string) *exec.Cmd {
	c := exec.Command("cmd.exe") //nolint:gosec // the user's own NAMECOM_PAGER or PAGER; no server data is in it
	c.SysProcAttr = &syscall.SysProcAttr{CmdLine: `cmd.exe /d /s /c "` + command + `"`}
	return c
}

// notStarted reports whether the pager may not have run. cmd.exe exits 1 for
// a command it cannot find, which a pager can also exit with, so any failure
// counts: output printed twice is better than output lost.
func notStarted(code int) bool { return code != 0 }
