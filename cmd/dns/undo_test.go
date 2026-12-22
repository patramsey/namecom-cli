package dns

import (
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"reflect"
	"slices"
	"strings"
	"testing"

	"github.com/patramsey/namecom-cli/cmd/cmdutil"
	"github.com/patramsey/namecom-cli/internal/api"
	"github.com/patramsey/namecom-cli/internal/journal"
	"github.com/patramsey/namecom-cli/internal/output"
)

// ownJournal gives a test its own journal.
func ownJournal(t *testing.T) string {
	t.Helper()
	dir := t.TempDir()
	t.Setenv(journal.EnvDir, dir)
	return dir
}

func historyOf(t *testing.T, srv *httptest.Server) []*journal.Entry {
	t.Helper()
	es, bad, err := journal.List(journal.Scope{Endpoint: srv.URL, Account: os.Getenv("NAMECOM_USERNAME"), Domain: "example.com"})
	if err != nil || bad != 0 {
		t.Fatalf("journal: %d unreadable, %v", bad, err)
	}
	return es
}

func mustRun(t *testing.T, srv *httptest.Server, args ...string) (stdout, stderr string) {
	t.Helper()
	stdout, stderr, err := runLine(t, srv, runOpts{yes: true}, args...)
	if err != nil {
		t.Fatalf("dns %v: %v", args, err)
	}
	return stdout, stderr
}

func undoZone(t *testing.T) (*fakeZone, *httptest.Server) {
	return newFakeZone(t,
		fakeRecord{ID: 1, Host: "www", Type: "A", Answer: "192.0.2.1", TTL: 300},
		fakeRecord{ID: 2, Host: "", Type: "MX", Answer: "mail.example.com", TTL: 600, Priority: prio(10)},
		fakeRecord{ID: 3, Host: "t", Type: "TXT", Answer: `say \"hi\" now`, TTL: 300},
	)
}

// TestUndo_StepsBackThroughEveryKindOfChange makes one change with each
// command, then undoes them all: every step restores the zone before it, a
// record that comes back with a new ID included, and undoing never redoes.
func TestUndo_StepsBackThroughEveryKindOfChange(t *testing.T) {
	ownJournal(t)
	z, srv := undoZone(t)
	z.txtAsAPI = true
	file := writeFile(t, "r.json", `[{"type":"A","host":"i1","answer":"192.0.2.11","ttl":300},{"type":"A","host":"i2","answer":"192.0.2.12","ttl":300}]`)
	zone := writeFile(t, "z.zone", "$ORIGIN example.com.\n$TTL 300\nwww 900 IN A 192.0.2.2\nnew IN A 192.0.2.8\n")

	sorted := func() []string { s := z.state(); slices.Sort(s); return s }
	states := [][]string{sorted()}
	for _, args := range [][]string{
		{"update", "example.com", "1", "--answer", "192.0.2.2"},
		{"update", "example.com", "1", "--host", "web", "--type", "TXT", "--answer", "x"},
		{"update", "example.com", "1", "--host", "www", "--type", "A", "--answer", "192.0.2.2"},
		{"delete", "example.com", "1", "2", "3"},
		{"create", "example.com", "--type", "A", "--host", "www", "--answer", "192.0.2.2"},
		{"import", "example.com", "--file", file},
		{"sync", "example.com", "--file", zone, "--prune"},
	} {
		_, stderr := mustRun(t, srv, args...)
		if hinted := strings.Contains(stderr, "namecom dns undo example.com"); hinted != (args[0] != "create") {
			t.Errorf("dns %s: undo hint shown = %v:\n%s", args[0], hinted, stderr)
		}
		states = append(states, sorted())
	}
	for i := len(states) - 2; i >= 0; i-- {
		stdout, _ := mustRun(t, srv, "undo", "example.com")
		if got := sorted(); !reflect.DeepEqual(got, states[i]) {
			t.Fatalf("undo to state %d left\n  %q\nwant\n  %q\n%s", i, got, states[i], stdout)
		}
	}

	before := len(z.requestLog())
	_, _, err := runLine(t, srv, runOpts{yes: true}, "undo", "example.com")
	if err == nil || !strings.Contains(err.Error(), "every recorded change") {
		t.Errorf("undo past the start: %v", err)
	}
	if n := len(z.requestLog()); n != before {
		t.Errorf("undo with nothing to undo sent %d requests", n-before)
	}

	// A new change is the next one undone, not an old one again.
	mustRun(t, srv, "create", "example.com", "--type", "A", "--host", "n", "--answer", "192.0.2.50")
	mustRun(t, srv, "undo", "example.com")
	if got := sorted(); !reflect.DeepEqual(got, states[0]) {
		t.Errorf("zone = %q, want %q", got, states[0])
	}
}

// TestUndo_RefusesWhenTheZoneMoved: a record edited, deleted or created again
// since is never overwritten, and the error says what differs.
func TestUndo_RefusesWhenTheZoneMoved(t *testing.T) {
	for name, tc := range map[string]struct {
		change []string
		meddle func(z *fakeZone)
		want   string
	}{
		"updated record edited": {
			[]string{"update", "example.com", "1", "--answer", "192.0.2.2"},
			func(z *fakeZone) { z.records[0].Answer = "192.0.2.66" },
			"expected A www → 192.0.2.2 (TTL 300) [id 1], found A www → 192.0.2.66 (TTL 300) [id 1]",
		},
		"only its TTL": {
			[]string{"update", "example.com", "1", "--answer", "192.0.2.2"},
			func(z *fakeZone) { z.records[0].TTL = 900 },
			"found A www → 192.0.2.2 (TTL 900)",
		},
		"updated record gone": {
			[]string{"update", "example.com", "1", "--answer", "192.0.2.2"},
			func(z *fakeZone) { z.records = z.records[1:] },
			"found no record",
		},
		"created record edited": {
			[]string{"create", "example.com", "--type", "MX", "--host", "m", "--answer", "a.example.net", "--priority", "5"},
			func(z *fakeZone) { z.records[3].Priority = prio(6) },
			"found MX m → a.example.net (priority 6",
		},
		"deleted record back with another TTL": {
			[]string{"delete", "example.com", "1"},
			func(z *fakeZone) {
				z.records = append(z.records, fakeRecord{ID: 70, Host: "www", Type: "A", Answer: "192.0.2.1", TTL: 900})
			},
			"expected it to be gone, found A www → 192.0.2.1 (TTL 900) [id 70]",
		},
		"one of two put back by hand": {
			[]string{"delete", "example.com", "1", "3"},
			func(z *fakeZone) {
				z.records = append(z.records, fakeRecord{ID: 70, Host: "www", Type: "A", Answer: "192.0.2.1", TTL: 300})
			},
			"[id 70]",
		},
		"the old value taken by another record": {
			[]string{"update", "example.com", "1", "--answer", "192.0.2.2"},
			func(z *fakeZone) {
				z.records = append(z.records, fakeRecord{ID: 70, Host: "www", Type: "A", Answer: "192.0.2.1", TTL: 300})
			},
			"there is already another A www → 192.0.2.1",
		},
	} {
		t.Run(name, func(t *testing.T) {
			ownJournal(t)
			z, srv := undoZone(t)
			mustRun(t, srv, tc.change...)
			tc.meddle(z)
			wrote := len(z.writeLog())
			_, _, err := runLine(t, srv, runOpts{yes: true}, "undo", "example.com")
			var c *cmdutil.ConflictError
			if !errors.As(err, &c) || !strings.Contains(c.Hint, tc.want) {
				t.Fatalf("got %v, want a conflict naming %q; %+v", err, tc.want, c)
			}
			if b, _ := json.Marshal(c.Details); !strings.Contains(string(b), `"conflicts":[{"expected":`) {
				t.Errorf("details = %s", b)
			}
			if len(z.writeLog()) != wrote {
				t.Errorf("a refused undo wrote %q", z.writeLog()[wrote:])
			}
			if !historyOf(t, srv)[0].Open() {
				t.Error("a refused undo marked the change undone")
			}
		})
	}
}

// TestUndo_AlreadyBack: a change put back by hand is nothing to undo, and
// does not stop the one before it from being undone.
func TestUndo_AlreadyBack(t *testing.T) {
	ownJournal(t)
	z, srv := undoZone(t)
	mustRun(t, srv, "update", "example.com", "1", "--ttl", "900")
	mustRun(t, srv, "delete", "example.com", "3")
	z.records = append(z.records, fakeRecord{ID: 71, Host: "t", Type: "TXT", Answer: `say \"hi\" now`, TTL: 300})
	stdout, _, err := runLine(t, srv, runOpts{format: output.FormatJSON}, "undo", "example.com") // nothing to confirm
	if err != nil || !strings.Contains(stdout, `"changed": false`) {
		t.Fatalf("%v\n%s", err, stdout)
	}
	mustRun(t, srv, "undo", "example.com")
	if got := z.state()[0]; got != "A www 192.0.2.1 300" {
		t.Errorf("www is %q", got)
	}
}

// flaky answers a POST with a 500, after carrying it out when lands is set.
func flaky(t *testing.T, z *fakeZone, lands bool) *httptest.Server {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodPost {
			z.ServeHTTP(w, r)
			return
		}
		if lands {
			z.ServeHTTP(httptest.NewRecorder(), r)
		}
		w.WriteHeader(http.StatusInternalServerError)
		_, _ = w.Write([]byte(`{"message":"Internal Error"}`))
	}))
	t.Cleanup(srv.Close)
	return srv
}

// TestUndo_UnknownOutcome: a create answered with a 500 is settled by the
// live zone. One that landed is undone; one that did not leaves nothing to do,
// and the next undo goes on to the change before it.
func TestUndo_UnknownOutcome(t *testing.T) {
	for _, lands := range []bool{true, false} {
		ownJournal(t)
		z, _ := undoZone(t)
		srv := flaky(t, z, lands)
		mustRun(t, srv, "update", "example.com", "1", "--ttl", "900")
		if _, _, err := runLine(t, srv, runOpts{yes: true}, "create", "example.com", "--type", "A", "--host", "n", "--answer", "192.0.2.50"); err == nil {
			t.Fatal("the create did not fail")
		}
		if got := historyOf(t, srv)[0].Changes[0].Status; got != journal.Unknown {
			t.Fatalf("recorded as %q, want unknown", got)
		}
		wrote := len(z.writeLog())
		_, stderr := mustRun(t, srv, "undo", "example.com")
		var want []string
		if lands {
			want = []string{"DELETE 100"}
		}
		if got := z.writeLog()[wrote:]; !slices.Equal(got, want) {
			t.Errorf("lands=%v: undo wrote %q, want %q", lands, got, want)
		}
		if lands != strings.Contains(stderr, "outcome of 1 change was unknown") {
			t.Errorf("lands=%v: stderr = %q", lands, stderr)
		}
		mustRun(t, srv, "undo", "example.com")
		if got := z.state(); len(got) != 3 || got[0] != "A www 192.0.2.1 300" {
			t.Errorf("lands=%v: zone = %q", lands, got)
		}
	}
}

// TestUndo_AfterAPartialFailure: only what a stopped sync applied is undone.
// An undo that itself stops partway is finished by the next one.
func TestUndo_AfterAPartialFailure(t *testing.T) {
	ownJournal(t)
	z, srv := undoZone(t)
	zone := writeFile(t, "z.zone", "$ORIGIN example.com.\n$TTL 300\na IN A 192.0.2.8\nb IN A 192.0.2.9\nwww 900 IN A 192.0.2.1\n")
	z.fail = func(method string, _ fakeRecord) bool { return method == http.MethodPut }
	if _, _, err := runLine(t, srv, runOpts{yes: true}, "sync", "example.com", "--file", zone, "--prune"); err == nil {
		t.Fatal("the sync did not fail")
	}
	var got []string
	for _, c := range historyOf(t, srv)[0].Changes {
		got = append(got, c.Status)
	}
	if want := []string{"applied", "applied", "failed", "not_attempted", "not_attempted"}; !slices.Equal(got, want) {
		t.Fatalf("recorded %q, want %q", got, want)
	}

	deletes := 0
	z.fail = func(string, fakeRecord) bool {
		deletes++
		return deletes == 2
	}
	stdout, _, err := runLine(t, srv, runOpts{yes: true, format: output.FormatJSON}, "undo", "example.com")
	if err == nil || !strings.Contains(stdout, `"failed"`) || !strings.Contains(stdout, `"undoes"`) {
		t.Fatalf("the undo should have stopped: %v\n%s", err, stdout)
	}
	z.fail = nil
	mustRun(t, srv, "undo", "example.com")
	if got := z.state(); len(got) != 3 {
		t.Errorf("zone = %q, want the three records it began with", got)
	}
}

// TestUndo_InterruptedUndo: an undo killed before it could record what it did
// is completed by the next one, whichever writes had gone through.
func TestUndo_InterruptedUndo(t *testing.T) {
	ownJournal(t)
	z, srv := undoZone(t)
	mustRun(t, srv, "delete", "example.com", "1", "3")
	e := historyOf(t, srv)[0]
	for i := range e.Changes {
		e.Changes[i].Undo = journal.UndoUnknown
	}
	if err := journal.Save(e); err != nil {
		t.Fatal(err)
	}
	z.records = append(z.records, fakeRecord{ID: 80, Host: "t", Type: "TXT", Answer: `say \"hi\" now`, TTL: 300})
	wrote := len(z.writeLog())
	mustRun(t, srv, "undo", "example.com")
	if got := z.writeLog()[wrote:]; !slices.Equal(got, []string{"POST"}) || len(z.state()) != 3 {
		t.Errorf("wrote %q, zone %q", got, z.state())
	}
}

// TestUndo_CAA: a deleted CAA record cannot come back. The plan says so
// before anything is sent, the rest is restored, and one alone is an error.
func TestUndo_CAA(t *testing.T) {
	caa := fakeRecord{ID: 9, Host: "", Type: "CAA", Answer: `0 issue "letsencrypt.org"`, TTL: 300}
	ownJournal(t)
	z, srv := undoZone(t)
	z.records = append(z.records, caa)
	mustRun(t, srv, "delete", "example.com", "1", "9")

	stdout, stderr, err := runLine(t, srv, runOpts{dryRun: true}, "undo", "example.com")
	if err != nil || strings.Contains(stdout, "CAA") || !strings.Contains(stderr, `CAA @ → 0 issue "letsencrypt.org" (TTL 300) will not be restored`) {
		t.Errorf("dry run: %v\n%s%s", err, stdout, stderr)
	}
	stdout, _, err = runLine(t, srv, runOpts{yes: true, format: output.FormatJSON}, "undo", "example.com")
	if err != nil || !strings.Contains(stdout, `"notRestored": [
    {
      "id": 9`) {
		t.Errorf("undo: %v\n%s", err, stdout)
	}
	if len(z.state()) != 3 || historyOf(t, srv)[1].Open() {
		t.Errorf("zone = %q; the change is still open: %v", z.state(), historyOf(t, srv)[1].Open())
	}

	z.records = append(z.records, caa)
	mustRun(t, srv, "delete", "example.com", "9")
	wrote := len(z.writeLog())
	if _, _, err := runLine(t, srv, runOpts{yes: true}, "undo", "example.com"); err == nil || !strings.Contains(err.Error(), "CAA record it deleted") {
		t.Errorf("a CAA record alone: %v", err)
	}
	if len(z.writeLog()) != wrote {
		t.Error("it wrote something")
	}
}

// TestUndo_ApexNSWarns: the API may refuse the zone's delegation, which is
// said before the confirmation.
func TestUndo_ApexNSWarns(t *testing.T) {
	ownJournal(t)
	z, srv := undoZone(t)
	z.records = append(z.records, fakeRecord{ID: 9, Host: "", Type: "NS", Answer: "ns1.name.com", TTL: 300})
	mustRun(t, srv, "delete", "example.com", "9")
	_, stderr, err := runLine(t, srv, runOpts{}, "undo", "example.com")
	if !isUsage(err) || !strings.Contains(stderr, "NS records at the apex") {
		t.Errorf("%v\n%s", err, stderr)
	}
}

// TestUndo_DryRunMatchesTheRequests: the preview is what is sent, and neither
// it nor a declined prompt touches the zone or the history.
func TestUndo_DryRunMatchesTheRequests(t *testing.T) {
	ownJournal(t)
	z, srv := undoZone(t)
	zone := writeFile(t, "z.zone", "$ORIGIN example.com.\n$TTL 300\nwww 900 IN A 192.0.2.1\nnew IN A 192.0.2.8\n")
	mustRun(t, srv, "sync", "example.com", "--file", zone, "--prune")
	recorded, _ := json.Marshal(historyOf(t, srv))
	wrote := len(z.sentLog())

	stdout, _, err := runLine(t, srv, runOpts{dryRun: true, format: output.FormatJSON}, "undo", "example.com")
	if err != nil {
		t.Fatal(err)
	}
	var doc struct {
		DryRun bool    `json:"dryRun"`
		Undoes undoRef `json:"undoes"`
		Data   []struct {
			Method, Path string
			Body         json.RawMessage
		} `json:"data"`
	}
	if err := json.Unmarshal([]byte(stdout), &doc); err != nil || !doc.DryRun || doc.Undoes.Command != "dns sync" {
		t.Fatalf("%v: %s", err, stdout)
	}

	restore := cmdutil.StubConfirm(func(string) bool { return false })
	_, _, err = runLine(t, srv, runOpts{}, "undo", "example.com")
	restore()
	if !errors.Is(err, cmdutil.ErrAborted) {
		t.Errorf("declined: %v", err)
	}
	if now, _ := json.Marshal(historyOf(t, srv)); string(now) != string(recorded) || len(z.sentLog()) != wrote {
		t.Errorf("a dry run or a declined prompt left a trace:\n%s\n%s", recorded, now)
	}

	mustRun(t, srv, "undo", "example.com")
	sent := z.sentLog()[wrote:]
	if len(sent) != len(doc.Data) || len(sent) != 4 {
		t.Fatalf("previewed %d requests, sent %q", len(doc.Data), sent)
	}
	for i, d := range doc.Data {
		want := strings.TrimSpace(d.Method + " " + d.Path + " " + canonical(string(d.Body)))
		if sent[i] != want {
			t.Errorf("request %d:\n sent      %s\n previewed %s", i, sent[i], want)
		}
	}
}

// TestUndo_OtherAccountsAndAPIs: another account's change, or one made
// against another API, is never undone.
func TestUndo_OtherAccountsAndAPIs(t *testing.T) {
	ownJournal(t)
	t.Setenv("NAMECOM_USERNAME", "alice")
	z, srv := undoZone(t)
	mustRun(t, srv, "update", "example.com", "1", "--ttl", "900")
	refused := func(srv *httptest.Server) {
		t.Helper()
		_, _, err := runLine(t, srv, runOpts{yes: true}, "undo", "example.com")
		var u *undoError
		if !errors.As(err, &u) || !strings.Contains(u.hint, "alice at ") {
			t.Errorf("got %v, want nothing to undo and where the change is", err)
		}
	}
	otherZone, other := undoZone(t)
	refused(other)
	t.Setenv("NAMECOM_USERNAME", "bob")
	refused(srv)
	if len(z.writeLog()) != 1 || len(otherZone.writeLog()) != 0 {
		t.Errorf("wrote %q and %q", z.writeLog(), otherZone.writeLog())
	}
}

// TestJournal_FailureOnlyWarns: a journal that cannot be written costs a
// warning, not the DNS change, and nothing claims it can be undone.
func TestJournal_FailureOnlyWarns(t *testing.T) {
	file := filepath.Join(t.TempDir(), "file")
	if err := os.WriteFile(file, nil, 0o600); err != nil {
		t.Fatal(err)
	}
	t.Setenv(journal.EnvDir, file) // a file where a directory must go
	z, srv := undoZone(t)
	records := writeFile(t, "r.json", `[{"type":"A","host":"i1","answer":"192.0.2.11","ttl":300}]`)
	for _, args := range [][]string{
		{"create", "example.com", "--type", "A", "--host", "n", "--answer", "192.0.2.50"},
		{"update", "example.com", "1", "--ttl", "900"},
		{"delete", "example.com", "1"},
		{"import", "example.com", "--file", records},
	} {
		wrote := len(z.writeLog())
		_, stderr := mustRun(t, srv, args...)
		if len(z.writeLog()) != wrote+1 {
			t.Errorf("dns %s wrote %d records", args[0], len(z.writeLog())-wrote)
		}
		if strings.Count(stderr, "could not record this change") != 1 || strings.Contains(stderr, "to undo this") {
			t.Errorf("dns %s: stderr = %q", args[0], stderr)
		}
	}
}

// TestJournal_NothingRecordedWithoutAWrite: a dry run, a no-op and a refusal
// before sending leave no trace.
func TestJournal_NothingRecordedWithoutAWrite(t *testing.T) {
	dir := ownJournal(t)
	_, srv := undoZone(t)
	records := writeFile(t, "r.json", `[{"type":"A","host":"i1","answer":"192.0.2.11","ttl":300}]`)
	for _, args := range [][]string{
		{"create", "example.com", "--type", "A", "--host", "n", "--answer", "192.0.2.50"},
		{"update", "example.com", "1", "--ttl", "900"},
		{"delete", "example.com", "1"},
		{"import", "example.com", "--file", records},
		{"sync", "example.com", "--file", records},
	} {
		if _, _, err := runLine(t, srv, runOpts{dryRun: true}, args...); err != nil {
			t.Fatal(err)
		}
	}
	mustRun(t, srv, "update", "example.com", "1", "--ttl", "300")
	if _, _, err := runLine(t, srv, runOpts{}, "delete", "example.com", "1"); !isUsage(err) {
		t.Fatalf("delete without --yes: %v", err)
	}
	if files, _ := os.ReadDir(dir); len(files) != 0 {
		t.Errorf("the state directory holds %v", files)
	}
}

// TestFailedForSure: only an answer that rules the change out is recorded as
// a failure.
func TestFailedForSure(t *testing.T) {
	client, err := api.New(api.Options{BaseURL: "http://127.0.0.1:1"})
	if err != nil {
		t.Fatal(err)
	}
	for _, tc := range []struct {
		action string
		err    error
		want   bool
	}{
		{journal.Create, &api.APIError{StatusCode: 400}, true},
		{journal.Create, &api.APIError{StatusCode: 404}, true},
		{journal.Delete, &api.APIError{StatusCode: 429}, true},
		{journal.Delete, &api.APIError{StatusCode: 404}, false}, // a retry of one that worked
		{journal.Update, &api.APIError{StatusCode: 408}, false},
		{journal.Update, &api.APIError{StatusCode: 502}, false},
		{journal.Create, &api.UnexpectedResponseError{Reason: "x"}, false},
	} {
		if got := failedForSure(client, tc.action, tc.err); got != tc.want {
			t.Errorf("%s, %v: %v, want %v", tc.action, tc.err, got, tc.want)
		}
	}
}

// TestResendAnswer: a stored TXT value goes back in the form the API stores
// as the same bytes.
func TestResendAnswer(t *testing.T) {
	for stored, want := range map[string]string{
		`v=spf1 -all`:    `v=spf1 -all`,
		`say \"hi\" now`: `say "hi" now`,
		`"a""b"`:         `"a""b"`,
		`back\slash`:     `back\slash`,
		`\"quoted\"`:     `"quoted"`,
	} {
		if got := resendAnswer(planRecord{Type: "TXT", Answer: stored}); got != want {
			t.Errorf("resendAnswer(%s) = %s, want %s", stored, got, want)
		}
	}
	if got := resendAnswer(planRecord{Type: "CNAME", Answer: "a.example.net"}); got != "a.example.net" {
		t.Errorf("CNAME: %s", got)
	}
}
