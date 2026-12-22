//go:build !windows

package pager

import (
	"bytes"
	"errors"
	"strings"
	"testing"
)

func TestRun(t *testing.T) {
	// More than a pipe holds, so a pager that quits early leaves some unread.
	long := []byte(strings.Repeat("$(touch pwned) line\n", 20000))
	t.Run("a shell command line, with the content on stdin", func(t *testing.T) {
		var out, stderr bytes.Buffer
		if err := run("sed 's/^/> /' | tail -n 1", []byte("a\n$(echo b)\n"), &out, &stderr); err != nil {
			t.Fatal(err)
		}
		if out.String() != "> $(echo b)\n" {
			t.Errorf("out = %q", out.String())
		}
	})
	t.Run("quitting early is not an error", func(t *testing.T) {
		var out, stderr bytes.Buffer
		if err := run("head -n 1", long, &out, &stderr); err != nil || stderr.Len() > 0 {
			t.Errorf("err = %v, stderr = %q", err, stderr.String())
		}
	})
	t.Run("nor is the pager's exit code", func(t *testing.T) {
		if err := run("exit 3", long, &bytes.Buffer{}, &bytes.Buffer{}); err != nil {
			t.Error(err)
		}
	})
	t.Run("a pager that is not there is", func(t *testing.T) {
		if err := run("namecom-no-such-pager", long, &bytes.Buffer{}, &bytes.Buffer{}); !errors.Is(err, errNotStarted) {
			t.Errorf("err = %v, want errNotStarted", err)
		}
	})
}
