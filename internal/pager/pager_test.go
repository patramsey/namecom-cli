package pager

import (
	"bytes"
	"errors"
	"io"
	"slices"
	"strings"
	"testing"
)

func TestChoose(t *testing.T) {
	type env map[string]string
	for _, tc := range []struct {
		name   string
		env    env
		noLess bool
		goos   string
		want   string
	}{
		{name: "less by default", want: "less"},
		{name: "less not installed", noLess: true, want: ""},
		{name: "PAGER", env: env{"PAGER": "more"}, want: "more"},
		{name: "NAMECOM_PAGER first", env: env{"NAMECOM_PAGER": "bat --plain", "PAGER": "more"}, want: "bat --plain"},
		{name: "empty NAMECOM_PAGER is off, not PAGER", env: env{"NAMECOM_PAGER": "", "PAGER": "more"}, want: ""},
		{name: "cat is off", env: env{"NAMECOM_PAGER": "cat"}, want: ""},
		{name: "PAGER=cat is off", env: env{"PAGER": "cat"}, want: ""},
		{name: "dumb terminal", env: env{"TERM": "dumb", "NAMECOM_PAGER": "less"}, want: ""},
		{name: "windows has no default", goos: "windows", want: ""},
		{name: "windows with a variable", goos: "windows", env: env{"PAGER": "less"}, want: "less"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			lookup := func(k string) (string, bool) { v, ok := tc.env[k]; return v, ok }
			look := func(string) (string, error) {
				if tc.noLess {
					return "", errors.New("not found")
				}
				return "/usr/bin/less", nil
			}
			if got := Choose(lookup, look, tc.goos); got != tc.want {
				t.Errorf("Choose = %q, want %q", got, tc.want)
			}
		})
	}
}

// buffer returns a Buffer on a 10x5 terminal whose streams and pager all
// write to one log, in order.
func buffer(runErr error) (b *Buffer, log *bytes.Buffer) {
	log = &bytes.Buffer{}
	b = New("less", 10, 5, tag{log, "o:"}, tag{log, "e:"})
	b.run = func(_ string, content []byte, _, _ io.Writer) error {
		if runErr == nil {
			log.WriteString("PAGER[" + string(content) + "]")
		}
		return runErr
	}
	return b, log
}

type tag struct {
	w      *bytes.Buffer
	prefix string
}

func (t tag) Write(p []byte) (int, error) {
	if len(p) > 0 {
		t.w.WriteString(t.prefix)
	}
	return t.w.Write(p)
}

func TestBuffer(t *testing.T) {
	for _, tc := range []struct {
		name   string
		out    string
		runErr error
		want   string
	}{
		{name: "fits: printed in the order written", out: "1\n2\n3\n4\n", want: "e:warn\no:1\n2\n3\ne:note\no:4\ne:foot\n"},
		{name: "too long: paged, footer after", out: "1\n2\n3\n4\n5\n", want: "e:warn\nPAGER[1\n2\n3\n4\n5\n]e:note\nfoot\n"},
		{name: "wrapped lines count", out: "1\n2\n3\n" + strings.Repeat("x", 21) + "\n", want: "e:warn\nPAGER[1\n2\n3\n" + strings.Repeat("x", 21) + "\n]e:note\nfoot\n"},
		{name: "pager cannot start: nothing lost", out: "1\n2\n3\n4\n5\n", runErr: errNotStarted, want: "e:warn\no:1\n2\n3\n4\ne:note\no:5\ne:foot\n"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			b, log := buffer(tc.runErr)
			_, _ = io.WriteString(b.Stderr(), "warn\n")
			// The last line goes out after a note, as `dns list` prints its
			// tables with a note under each.
			cut := strings.LastIndex(strings.TrimSuffix(tc.out, "\n"), "\n") + 1
			_, _ = io.WriteString(b.Stdout(), tc.out[:cut])
			_, _ = io.WriteString(b.Stderr(), "note\n")
			_, _ = io.WriteString(b.Stdout(), tc.out[cut:])
			_, _ = io.WriteString(b.Stderr(), "foot\n")
			if err := b.Close(); err != nil {
				t.Fatal(err)
			}
			if log.String() != tc.want {
				t.Errorf("got  %q\nwant %q", log.String(), tc.want)
			}
		})
	}
}

func TestRows_ColourTakesNoWidth(t *testing.T) {
	if n := rows([]byte("\x1b[38;5;8m1234567890\x1b[0m\n"), 10); n != 1 {
		t.Errorf("a full-width coloured line is %d rows, want 1", n)
	}
	if n := rows([]byte("\n\n"), 10); n != 2 {
		t.Errorf("two empty lines are %d rows, want 2", n)
	}
}

func TestEnviron(t *testing.T) {
	got := environ([]string{"PATH=/bin", "NAMECOM_TOKEN=secret", "NAMECOM_PAGER=less"})
	slices.Sort(got)
	if want := []string{"LESS=FRX", "LESSCHARSET=utf-8", "LV=-c", "NAMECOM_PAGER=less", "PATH=/bin"}; !slices.Equal(got, want) {
		t.Errorf("environ = %q, want %q", got, want)
	}
	if got := environ([]string{"LESS=", "LV=-x", "LESSCHARSET=latin1"}); len(got) != 3 {
		t.Errorf("the user's own settings were changed: %q", got)
	}
}
