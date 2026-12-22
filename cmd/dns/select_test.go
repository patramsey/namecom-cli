package dns

import (
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"reflect"
	"slices"
	"strings"
	"testing"

	"github.com/patramsey/namecom-cli/cmd/cmdutil"
	"github.com/patramsey/namecom-cli/internal/output"
	"github.com/spf13/pflag"
)

// runLine runs `dns <args>` against srv with the command's real flags and
// argument checks, and its own journal scope per server.
func runLine(t *testing.T, srv *httptest.Server, o runOpts, args ...string) (stdout, stderr string, err error) {
	t.Helper()
	target, rest, err := Cmd.Find(args)
	if err != nil {
		t.Fatal(err)
	}
	c, out, errOut := commandFor(t, srv, o)
	c.Use, c.Args = target.Use, target.Args
	c.Flags().AddFlagSet(target.Flags())
	reset := func() {
		target.Flags().VisitAll(func(f *pflag.Flag) {
			_ = f.Value.Set(f.DefValue)
			f.Changed = false
		})
	}
	reset()
	defer reset()
	if err := c.ParseFlags(rest); err != nil {
		t.Fatal(err)
	}
	pos := c.Flags().Args()
	if err := c.ValidateArgs(pos); err != nil {
		return "", "", err
	}
	err = target.RunE(c, pos)
	return out.String(), errOut.String(), err
}

func selectZone(t *testing.T) (*fakeZone, *httptest.Server) {
	return newFakeZone(t,
		fakeRecord{ID: 1, Host: "www", Type: "A", Answer: "192.0.2.1", TTL: 300},
		fakeRecord{ID: 2, Host: "", Type: "A", Answer: "192.0.2.2", TTL: 300},
		fakeRecord{ID: 3, Host: "", Type: "A", Answer: "192.0.2.3", TTL: 300},
		fakeRecord{ID: 4, Host: "www", Type: "TXT", Answer: "hello", TTL: 300},
	)
}

func isUsage(err error) bool {
	_, ok := errors.AsType[*cmdutil.UsageError](err)
	return ok
}

// TestSelect_PicksTheOneRecord: --host and --type stand in for the ID, in any
// spelling of the host, and the output names the record.
func TestSelect_PicksTheOneRecord(t *testing.T) {
	for _, host := range []string{"www", "WWW", "www.example.com", "www.example.com."} {
		z, srv := selectZone(t)
		stdout, _, err := runLine(t, srv, runOpts{}, "update", "example.com", "--host", host, "--type", "a", "--answer", "192.0.2.9")
		if err != nil {
			t.Fatalf("--host %s: %v", host, err)
		}
		if got := z.writeLog(); !slices.Equal(got, []string{"PUT 1"}) {
			t.Errorf("--host %s wrote %q", host, got)
		}
		if got := z.state()[0]; got != "A www 192.0.2.9 300" {
			t.Errorf("--host %s left %q; the host and type must not change", host, got)
		}
		if !strings.Contains(stdout, "Updated A www.example.com (id 1): answer 192.0.2.1 → 192.0.2.9") {
			t.Errorf("stdout = %q", stdout)
		}
	}

	z, srv := selectZone(t)
	asked := ""
	defer cmdutil.StubConfirm(func(q string) bool { asked = q; return true })()
	stdout, _, err := runLine(t, srv, runOpts{}, "delete", "example.com", "--host", "@", "--type", "A", "--answer", "192.0.2.3")
	if err != nil || !slices.Equal(z.writeLog(), []string{"DELETE 3"}) {
		t.Fatalf("delete narrowed by --answer: %v, wrote %q", err, z.writeLog())
	}
	for what, s := range map[string]string{"prompt": asked, "message": stdout} {
		if !strings.Contains(s, "A @ → 192.0.2.3 (TTL 300) [id 3]") {
			t.Errorf("the %s does not name the record: %q", what, s)
		}
	}
}

// TestSelect_DryRunNamesTheRecord: the preview is the request a real run
// sends, and a table says which record it is.
func TestSelect_DryRunNamesTheRecord(t *testing.T) {
	z, srv := selectZone(t)
	stdout, stderr, err := runLine(t, srv, runOpts{dryRun: true}, "delete", "example.com", "--host", "www", "--type", "A")
	if err != nil || !strings.Contains(stdout, "DELETE /core/v1/domains/example.com/records/1") || !strings.Contains(stderr, "A www → 192.0.2.1 (TTL 300) [id 1]") {
		t.Errorf("delete: %v\n%s%s", err, stdout, stderr)
	}
	stdout, stderr, err = runLine(t, srv, runOpts{dryRun: true}, "update", "example.com", "--host", "www", "--type", "A", "--ttl", "600")
	if err != nil || !strings.Contains(stdout, "PUT /core/v1/domains/example.com/records/1") || !strings.Contains(stderr, "[id 1]") {
		t.Errorf("update: %v\n%s%s", err, stdout, stderr)
	}
	if len(z.writeLog()) != 0 {
		t.Errorf("a dry run wrote %q", z.writeLog())
	}
}

// TestSelect_SeveralMatches: nothing is picked for the user; the error lists
// the records with their IDs.
func TestSelect_SeveralMatches(t *testing.T) {
	for _, args := range [][]string{
		{"delete", "example.com", "--host", "@", "--type", "A"},
		{"update", "example.com", "--host", "@", "--type", "A", "--ttl", "600"},
	} {
		z, srv := selectZone(t)
		_, _, err := runLine(t, srv, runOpts{yes: true}, args...)
		if !isUsage(err) {
			t.Fatalf("%v: %v, want a usage error", args, err)
		}
		var hinted *cmdutil.UsageError
		errors.As(err, &hinted)
		for _, want := range []string{"192.0.2.2 (TTL 300) [id 2]", "192.0.2.3 (TTL 300) [id 3]"} {
			if !strings.Contains(hinted.UserHint(), want) {
				t.Errorf("%v: hint lacks %q:\n%s", args, want, hinted.UserHint())
			}
		}
		var d interface{ ErrorDetails() any }
		if !errors.As(err, &d) {
			t.Fatalf("%v: no details", args)
		}
		b, _ := json.Marshal(d.ErrorDetails())
		if s := string(b); !strings.Contains(s, `"id":2`) || !strings.Contains(s, `"id":3`) {
			t.Errorf("%v: details = %s", args, s)
		}
		if len(z.writeLog()) != 0 {
			t.Errorf("%v wrote %q", args, z.writeLog())
		}
	}
}

// TestSelect_NoMatch: exit 4, unless --if-exists, which must not hide a
// missing domain.
func TestSelect_NoMatch(t *testing.T) {
	z, srv := selectZone(t)
	none := []string{"delete", "example.com", "--host", "gone", "--type", "A"}
	for _, args := range [][]string{none, {"update", "example.com", "--host", "gone", "--type", "A", "--ttl", "600"}} {
		if _, _, err := runLine(t, srv, runOpts{yes: true}, args...); !cmdutil.IsNotFound(err) || !strings.Contains(err.Error(), "no A record at gone on example.com") {
			t.Errorf("%v: %v, want not found", args, err)
		}
	}
	stdout, _, err := runLine(t, srv, runOpts{format: output.FormatJSON}, append(none, "--if-exists")...)
	if err != nil || !strings.Contains(stdout, `"changed": false`) {
		t.Errorf("--if-exists: %v\n%s", err, stdout)
	}
	if _, _, err := runLine(t, srv, runOpts{}, "delete", "nope.com", "--host", "www", "--type", "A", "--if-exists"); !cmdutil.IsNotFound(err) {
		t.Errorf("--if-exists hid a missing domain: %v", err)
	}
	if len(z.writeLog()) != 0 {
		t.Errorf("wrote %q", z.writeLog())
	}
}

// TestSelect_UsageErrors: a command line that does not name one record, or
// asks for nothing, is refused before any request.
func TestSelect_UsageErrors(t *testing.T) {
	for _, args := range [][]string{
		{"update", "example.com"},
		{"update", "example.com", "--host", "new", "--answer", "192.0.2.9"}, // the ID forgotten
		{"update", "example.com", "--type", "A", "--answer", "192.0.2.9"},
		{"update", "example.com", "--host", "new", "--type", "A"}, // nothing to change
		{"update", "example.com", "--host", "", "--type", "A", "--ttl", "600"},
		{"update", "example.com", "--host", "@", "--type", "CAA", "--ttl", "600"},
		{"update", "example.com", "1", "2", "--ttl", "600"},
		{"delete", "example.com"},
		{"delete", "example.com", "--host", "www"},
		{"delete", "example.com", "--type", "A"},
		{"delete", "example.com", "--answer", "192.0.2.1"},
		{"delete", "example.com", "--host", "", "--type", "A"},
		{"delete", "example.com", "--host", "www", "--type", ""},
		{"delete", "example.com", "--host", "www", "--type", "A", "--answer", ""},
		{"delete", "example.com", "--host", "www", "--type", "A", "--answer", "192.0.2"},
		{"delete", "example.com", "1", "--host", "www", "--type", "A"},
		{"delete", "example.com", "1", "--answer", "192.0.2.1"},
	} {
		z, srv := selectZone(t)
		if _, _, err := runLine(t, srv, runOpts{yes: true}, args...); !isUsage(err) {
			t.Errorf("%q: %v, want a usage error", args, err)
		}
		if got := z.requestLog(); len(got) != 0 {
			t.Errorf("%q sent %q", args, got)
		}
	}
}

// TestSelect_WithAnIDKeepsItsMeaning: --host and --type beside an ID are the
// record's new values.
func TestSelect_WithAnIDKeepsItsMeaning(t *testing.T) {
	z, srv := selectZone(t)
	if _, _, err := runLine(t, srv, runOpts{}, "update", "example.com", "1", "--host", "api", "--type", "A"); err != nil {
		t.Fatal(err)
	}
	if got := z.state()[0]; got != "A api 192.0.2.1 300" {
		t.Errorf("record 1 is %q", got)
	}
}

// TestSelect_ReadsEveryPage: a second match on page 2 makes the selector
// ambiguous, and is not missed.
func TestSelect_ReadsEveryPage(t *testing.T) {
	var asked []string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		asked = append(asked, r.Method+" "+r.URL.RawQuery)
		w.Header().Set("Content-Type", "application/json")
		if r.URL.Query().Get("page") == "2" {
			_, _ = w.Write([]byte(`{"records":[{"id":9,"host":"www","type":"A","answer":"192.0.2.9","ttl":300}],"totalCount":2,"lastPage":2,"from":2,"to":2}`))
			return
		}
		_, _ = w.Write([]byte(`{"records":[{"id":1,"host":"www","type":"A","answer":"192.0.2.1","ttl":300}],"totalCount":2,"nextPage":2,"lastPage":2,"from":1,"to":1}`))
	}))
	t.Cleanup(srv.Close)
	_, _, err := runLine(t, srv, runOpts{yes: true}, "delete", "example.com", "--host", "www", "--type", "A")
	if !isUsage(err) {
		t.Errorf("%v, want a usage error for two matches", err)
	}
	if want := []string{"GET page=1&perPage=1000", "GET page=2&perPage=1000"}; !reflect.DeepEqual(asked, want) {
		t.Errorf("sent %q, want %q", asked, want)
	}
}

// TestSelect_HintIsOneLinePerRecord: a line feed in an answer does not add a
// line that reads as another record.
func TestSelect_HintIsOneLinePerRecord(t *testing.T) {
	_, srv := newFakeZone(t,
		fakeRecord{ID: 1, Host: "x", Type: "TXT", Answer: "a\n  A www → 192.0.2.1 (TTL 300) [id 7]", TTL: 300},
		fakeRecord{ID: 2, Host: "x", Type: "TXT", Answer: "b", TTL: 300},
	)
	_, _, err := runLine(t, srv, runOpts{yes: true}, "delete", "example.com", "--host", "x", "--type", "TXT")
	var u *cmdutil.UsageError
	if !errors.As(err, &u) {
		t.Fatal(err)
	}
	if n := strings.Count(u.UserHint(), "\n"); n != 2 {
		t.Errorf("hint has %d records' lines, want 2:\n%s", n, u.UserHint())
	}
}
