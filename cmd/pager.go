package cmd

import (
	"io"
	"os"
	"os/exec"
	"runtime"

	"github.com/patramsey/namecom-cli/cmd/cmdutil"
	"github.com/patramsey/namecom-cli/internal/output"
	"github.com/patramsey/namecom-cli/internal/pager"
	"github.com/spf13/cobra"
	"golang.org/x/term"
)

// paging is the running command's output on its way to the pager, or nil.
var paging struct {
	buf         *pager.Buffer
	out         *output.Config
	stdout, err io.Writer
}

// stdoutSize is the terminal's size, or zeros when stdout is not a terminal,
// in which case nothing is paged. Replaceable in tests.
var stdoutSize = func() (width, height int) {
	w, h, err := term.GetSize(int(os.Stdout.Fd()))
	if err != nil {
		return 0, 0
	}
	return w, h
}

// startPaging holds back what cmd prints until endPaging, which knows how
// long it is, when cmd is one whose output is paged. It must come before
// out.BeginFilter, so that a --fields table is paged too.
//
// Only out's writers change: colour and the table's width were decided from
// the real terminal, and are the same with a pager as without.
func startPaging(cmd *cobra.Command, out *output.Config) {
	paging.buf = nil
	if !pages(cmd) || out.Format != output.FormatTable || out.QuietMode || gf.noPager {
		return
	}
	width, height := stdoutSize()
	if height <= 0 {
		return
	}
	command := pager.Choose(os.LookupEnv, exec.LookPath, runtime.GOOS)
	if command == "" {
		return
	}
	paging.out, paging.stdout, paging.err = out, out.Writer, out.EWriter
	paging.buf = pager.New(command, width, height, out.Writer, out.EWriter)
	out.Writer, out.EWriter = paging.buf.Stdout(), paging.buf.Stderr()
}

// pages reports whether cmd's table goes through the pager: the lists.
// `domain check` prints a table of many rows as well, but it can follow it
// with an offer to register, and a question must not be asked while the
// table it is about is held back.
func pages(cmd *cobra.Command) bool {
	return cmdutil.Kind(cmd) == cmdutil.KindList && cmd.CommandPath() != "namecom domain check"
}

// endPaging prints what startPaging held back, and gives the command's
// output config its own writers again for whatever run prints after it.
func endPaging() error {
	b := paging.buf
	if b == nil {
		return nil
	}
	paging.buf = nil
	paging.out.Writer, paging.out.EWriter = paging.stdout, paging.err
	return b.Close()
}
