// Package pager shows output that is longer than the terminal through the
// user's pager, as git does.
//
// A command writes to a Buffer, which holds everything until the command is
// done. Only then is the length known, so output that fits prints as it
// would have, and no pager starts for it.
package pager

import (
	"bytes"
	"errors"
	"io"
	"os"
	"os/exec"
	"os/signal"
	"strings"
	"sync"

	"github.com/charmbracelet/x/ansi"
)

// defaultPager is what runs when no variable names one. It is used only when
// it is installed, and never on Windows, whose `more` is not a pager anyone
// chose.
const defaultPager = "less"

// Choose returns the shell command to page with, or "" for no pager:
// NAMECOM_PAGER, else PAGER, else less when it is on PATH. An empty value or
// "cat" turns paging off, and so does a terminal that cannot be drawn on
// (TERM=dumb). lookup is os.LookupEnv and look exec.LookPath, except in tests.
func Choose(lookup func(string) (string, bool), look func(string) (string, error), goos string) string {
	if term, _ := lookup("TERM"); term == "dumb" {
		return ""
	}
	for _, name := range []string{"NAMECOM_PAGER", "PAGER"} {
		if v, ok := lookup(name); ok {
			if v = strings.TrimSpace(v); v == "cat" {
				return ""
			}
			return v
		}
	}
	if goos == "windows" {
		return ""
	}
	if _, err := look(defaultPager); err != nil {
		return ""
	}
	return defaultPager
}

// Buffer holds a command's output until Close, which prints it, through the
// pager when it is longer than the terminal.
//
// stderr written before any stdout — a spinner, a warning — passes straight
// through. After that it is held as well, since it is about the output: a
// list's footer would otherwise print above the table. When the pager runs,
// what was held prints once it exits, so it is the last thing on screen.
type Buffer struct {
	command       string
	width, height int
	out, err      io.Writer
	// run runs the pager. Tests replace it.
	run func(command string, content []byte, out, err io.Writer) error

	mu    sync.Mutex
	chunk []chunk
}

// chunk is consecutive output to one stream.
type chunk struct {
	stderr bool
	data   []byte
}

// New returns a Buffer in front of out and err, for a terminal of this size.
func New(command string, width, height int, out, err io.Writer) *Buffer {
	return &Buffer{command: command, width: width, height: height, out: out, err: err, run: run}
}

// Stdout is where the command's stdout goes.
func (b *Buffer) Stdout() io.Writer { return writer{b, false} }

// Stderr is where the command's stderr goes.
func (b *Buffer) Stderr() io.Writer { return writer{b, true} }

type writer struct {
	b      *Buffer
	stderr bool
}

func (w writer) Write(p []byte) (int, error) {
	b := w.b
	b.mu.Lock()
	defer b.mu.Unlock()
	if len(b.chunk) == 0 && w.stderr {
		return b.err.Write(p)
	}
	if n := len(b.chunk); n > 0 && b.chunk[n-1].stderr == w.stderr {
		b.chunk[n-1].data = append(b.chunk[n-1].data, p...)
	} else {
		b.chunk = append(b.chunk, chunk{w.stderr, bytes.Clone(p)})
	}
	return len(p), nil
}

// Close prints what was written. A pager that cannot be started loses
// nothing: the output prints as if there were none. How a pager that did run
// exited is not an error, since the command it is showing has already
// succeeded or failed.
func (b *Buffer) Close() error {
	b.mu.Lock()
	defer b.mu.Unlock()
	chunks := b.chunk
	b.chunk = nil

	var stdout, stderr []byte
	for _, c := range chunks {
		if c.stderr {
			stderr = append(stderr, c.data...)
		} else {
			stdout = append(stdout, c.data...)
		}
	}
	// One row is the shell prompt's, or the pager's own.
	if rows(stdout, b.width) >= b.height && b.run(b.command, stdout, b.out, b.err) == nil {
		_, err := b.err.Write(stderr)
		return err
	}
	for _, c := range chunks {
		w := b.out
		if c.stderr {
			w = b.err
		}
		if _, err := w.Write(c.data); err != nil {
			return err
		}
	}
	return nil
}

// rows is how many rows s takes on a terminal width columns wide, counting a
// line that wraps once for each row it covers.
func rows(s []byte, width int) int {
	n := 0
	for line := range bytes.Lines(s) {
		n++
		if width > 0 {
			n += max(0, ansi.StringWidth(string(bytes.TrimRight(line, "\r\n")))-1) / width
		}
	}
	return n
}

// errNotStarted is a pager command the shell could not run.
var errNotStarted = errors.New("the pager could not be started")

// run shows content through command, a line of shell as git reads
// GIT_PAGER, so "less -R" and "bat --plain" work. The user wrote the line;
// content, which holds data from the API, only ever reaches the pager's
// stdin.
func run(command string, content []byte, out, stderr io.Writer) error {
	c := shell(command)
	// Quitting early closes the pipe with output unread, which os/exec does
	// not report: it ignores EPIPE when copying to stdin.
	c.Stdin, c.Stdout, c.Stderr = bytes.NewReader(content), out, stderr
	c.Env = environ(os.Environ())

	// Ctrl-C goes to every process in the terminal's foreground group. less
	// uses it to stop a search; dying here would leave less running with
	// nobody waiting for it. Caught, not ignored: a child inherits ignoring.
	sig := make(chan os.Signal, 1)
	signal.Notify(sig, os.Interrupt)
	defer signal.Stop(sig)

	err := c.Run()
	if exit, ok := errors.AsType[*exec.ExitError](err); ok {
		if notStarted(exit.ExitCode()) {
			return errNotStarted
		}
		return nil
	}
	return err
}

// environ is the pager's environment: this one, with less told to quit when
// the output fits, to pass colour through and to leave the screen as it is
// (FRX), and lv likewise, unless the user has their own settings. These are
// git's defaults. LESSCHARSET is ours: output here is always UTF-8, and with
// no locale set less drew a table's borders as <E2><94><82>. The API token is left out, as a pager has no use for it.
func environ(env []string) []string {
	var out []string
	defaults := map[string]string{"LESS": "FRX", "LV": "-c", "LESSCHARSET": "utf-8"}
	for _, kv := range env {
		name, _, _ := strings.Cut(kv, "=")
		if name == "NAMECOM_TOKEN" {
			continue
		}
		delete(defaults, name)
		out = append(out, kv)
	}
	for name, v := range defaults {
		out = append(out, name+"="+v)
	}
	return out
}
