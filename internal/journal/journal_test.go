package journal

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"
)

func testScope() Scope {
	return Scope{Endpoint: "https://api.example.test", Account: "alice", Domain: "example.com"}
}

func newEntry(s Scope, answer string) *Entry {
	return &Entry{Scope: s, Command: "dns create", Changes: []Change{{
		Action: Create, Status: Unknown,
		After: &Record{Type: "A", Host: "www", Answer: answer, TTL: 300},
	}}}
}

func mustList(t *testing.T, s Scope) []*Entry {
	t.Helper()
	es, bad, err := List(s)
	if err != nil || bad != 0 {
		t.Fatalf("List: %d unreadable, %v", bad, err)
	}
	return es
}

// TestAddSaveList: entries come back newest first, a Save replaces, and each
// scope sees only its own.
func TestAddSaveList(t *testing.T) {
	t.Setenv(EnvDir, t.TempDir())
	s := testScope()
	if es := mustList(t, s); len(es) != 0 {
		t.Fatalf("an empty journal lists %d entries", len(es))
	}
	// A clock that does not advance, as one tick of a coarse one looks.
	at := time.Date(2026, 12, 21, 10, 0, 0, 0, time.UTC)
	now = func() time.Time { return at }
	t.Cleanup(func() { now = time.Now })

	for i := range 12 {
		if err := Add(newEntry(s, fmt.Sprintf("192.0.2.%d", i))); err != nil {
			t.Fatal(err)
		}
	}
	at = at.Add(-time.Hour) // set back
	if err := Add(newEntry(s, "192.0.2.12")); err != nil {
		t.Fatal(err)
	}
	es := mustList(t, s)
	if len(es) != 13 {
		t.Fatalf("listed %d entries, want 13", len(es))
	}
	for i, e := range es {
		if want := fmt.Sprintf("192.0.2.%d", 12-i); e.Changes[0].After.Answer != want {
			t.Errorf("entry %d is %s, want %s", i, e.Changes[0].After.Answer, want)
		}
	}

	es[0].Changes[0].Status = Applied
	if err := Save(es[0]); err != nil {
		t.Fatal(err)
	}
	if es := mustList(t, s); len(es) != 13 || es[0].Changes[0].Status != Applied {
		t.Errorf("Save did not replace the entry: %+v", es[0])
	}

	for _, other := range []Scope{
		{Endpoint: s.Endpoint, Account: "bob", Domain: s.Domain},
		{Endpoint: "https://api.dev.example.test", Account: s.Account, Domain: s.Domain},
		{Endpoint: s.Endpoint, Account: s.Account, Domain: "example.net"},
	} {
		if es := mustList(t, other); len(es) != 0 {
			t.Errorf("%+v lists another scope's %d entries", other, len(es))
		}
	}
	if got := OtherScopes(Scope{Endpoint: s.Endpoint, Account: "bob", Domain: s.Domain}); len(got) != 1 || got[0] != s {
		t.Errorf("OtherScopes = %+v, want alice's", got)
	}
	if got := OtherScopes(s); len(got) != 0 {
		t.Errorf("OtherScopes lists the scope itself: %+v", got)
	}
}

func TestAdd_KeepsTheLastFifty(t *testing.T) {
	t.Setenv(EnvDir, t.TempDir())
	s := testScope()
	for i := range Keep + 3 {
		if err := Add(newEntry(s, fmt.Sprintf("192.0.2.%d", i))); err != nil {
			t.Fatal(err)
		}
	}
	es := mustList(t, s)
	if len(es) != Keep || es[Keep-1].Changes[0].After.Answer != "192.0.2.3" {
		t.Errorf("kept %d entries, oldest %+v; want %d, from the fourth", len(es), es[len(es)-1].Changes[0].After, Keep)
	}
}

// TestAdd_Concurrent: writers in parallel lose nothing.
func TestAdd_Concurrent(t *testing.T) {
	t.Setenv(EnvDir, t.TempDir())
	s := testScope()
	var wg sync.WaitGroup
	for i := range 20 {
		wg.Go(func() {
			e := newEntry(s, fmt.Sprintf("192.0.2.%d", i))
			if err := Add(e); err != nil {
				t.Error(err)
				return
			}
			e.Changes[0].Status = Applied
			if err := Save(e); err != nil {
				t.Error(err)
			}
		})
	}
	wg.Wait()
	es := mustList(t, s)
	if len(es) != 20 {
		t.Errorf("listed %d entries, want 20", len(es))
	}
	for _, e := range es {
		if e.Changes[0].Status != Applied {
			t.Errorf("entry %s lost its outcome", e.ID)
		}
	}
}

// TestList_SkipsWhatItCannotRead: a truncated file, a later format and an
// entry copied from another account are counted, not used.
func TestList_SkipsWhatItCannotRead(t *testing.T) {
	t.Setenv(EnvDir, t.TempDir())
	s := testScope()
	var es [4]*Entry
	for i := range es {
		es[i] = newEntry(s, fmt.Sprintf("192.0.2.%d", i))
		if err := Add(es[i]); err != nil {
			t.Fatal(err)
		}
	}
	r, err := root(false)
	if err != nil {
		t.Fatal(err)
	}
	dir := dirFor(r, s)
	path := func(e *Entry) string { return filepath.Join(dir, e.ID+entryExt) }
	if err := os.WriteFile(path(es[0]), []byte(`{"version":1`), 0o600); err != nil {
		t.Fatal(err)
	}
	es[1].Version = version + 1
	if err := write(dir, es[1]); err != nil {
		t.Fatal(err)
	}
	es[2].Account = "mallory"
	if err := write(dir, es[2]); err != nil {
		t.Fatal(err)
	}
	got, bad, err := List(s)
	if err != nil || bad != 3 || len(got) != 1 || got[0].ID != es[3].ID {
		t.Errorf("List = %d entries, %d unreadable, %v; want 1 and 3", len(got), bad, err)
	}
}

// TestDomainDir: no domain names a path outside its directory, or a Windows
// device.
func TestDomainDir(t *testing.T) {
	for in, want := range map[string]string{
		"Example.com":     "d_example.com",
		"nul.org":         "d_nul.org",
		"../../etc":       "d_..%2F..%2Fetc",
		`a\b:c`:           "d_a%5Cb%3Ac",
		"trailing.":       "d_trailing%2E",
		"a\x00b":          "d_a%00b",
		"xn--bcher-kva.x": "d_xn--bcher-kva.x",
	} {
		if got := domainDir(in); got != want {
			t.Errorf("domainDir(%q) = %q, want %q", in, got, want)
		}
	}
}

// TestEndpoint_DropsSecrets: a base URL's user info and query never reach the
// journal.
func TestEndpoint_DropsSecrets(t *testing.T) {
	for in, want := range map[string]string{
		"https://api.name.com":                          "https://api.name.com",
		"HTTPS://API.name.com/":                         "https://api.name.com",
		"http://user:hunter2@127.0.0.1:8080/x/?t=s3#f0": "http://127.0.0.1:8080/x",
	} {
		if got := Endpoint(in); got != want {
			t.Errorf("Endpoint(%q) = %q, want %q", in, got, want)
		}
	}
}

func TestStateDir(t *testing.T) {
	t.Setenv(EnvDir, "")
	if dir, err := StateDir(); err == nil {
		t.Errorf("StateDir in a test without %s = %q, want an error", EnvDir, dir)
	}

	abs := t.TempDir()
	home := func() (string, error) { return abs, nil }
	for _, tc := range []struct {
		goos string
		env  map[string]string
		want string
	}{
		{"linux", nil, filepath.Join(abs, ".local", "state", "namecom")},
		{"linux", map[string]string{"XDG_STATE_HOME": filepath.Join(abs, "xdg")}, filepath.Join(abs, "xdg", "namecom")},
		{"linux", map[string]string{"XDG_STATE_HOME": "relative"}, filepath.Join(abs, ".local", "state", "namecom")},
		{"darwin", nil, filepath.Join(abs, "Library", "Application Support", "namecom")},
		{"windows", map[string]string{"LocalAppData": abs}, filepath.Join(abs, "namecom")},
	} {
		got, err := defaultStateDir(tc.goos, func(k string) string { return tc.env[k] }, home)
		if err != nil || got != tc.want {
			t.Errorf("%s %v: %q, %v; want %q", tc.goos, tc.env, got, err, tc.want)
		}
	}
	if _, err := defaultStateDir("windows", func(string) string { return "" }, home); err == nil {
		t.Error("windows without LocalAppData: want an error")
	}
	if _, err := defaultStateDir("linux", func(string) string { return "" }, func() (string, error) { return "", errors.New("no home") }); err == nil {
		t.Error("no home directory: want an error")
	}
}

func TestPrune_RemovesStaleTemporaryFiles(t *testing.T) {
	dir := t.TempDir()
	stale, fresh := filepath.Join(dir, "a"+tmpExt), filepath.Join(dir, "b"+tmpExt)
	for _, p := range []string{stale, fresh} {
		if err := os.WriteFile(p, nil, 0o600); err != nil {
			t.Fatal(err)
		}
	}
	old := time.Now().Add(-2 * time.Hour)
	if err := os.Chtimes(stale, old, old); err != nil {
		t.Fatal(err)
	}
	prune(dir, nil)
	files, _ := os.ReadDir(dir)
	if len(files) != 1 || !strings.HasPrefix(files[0].Name(), "b") {
		t.Errorf("left %v, want only the fresh one", files)
	}
}
