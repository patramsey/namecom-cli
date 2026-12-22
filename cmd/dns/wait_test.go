package dns

import (
	"context"
	"errors"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"golang.org/x/net/dns/dnsmessage"

	"github.com/patramsey/namecom-cli/cmd/cmdutil"
	"github.com/patramsey/namecom-cli/internal/dnsquery/dnstest"
	"github.com/patramsey/namecom-cli/internal/output"
	"github.com/spf13/cobra"
)

// waitFor turns --wait on with this timeout and no real pauses.
func waitFor(t *testing.T, timeout time.Duration) {
	t.Helper()
	first, most := waitFirst, waitMost
	waitServed, waitTimeout = true, timeout
	waitFirst, waitMost = time.Millisecond, 2*time.Millisecond
	t.Cleanup(func() {
		waitServed, waitTimeout = false, 5*time.Minute
		waitFirst, waitMost = first, most
	})
}

func createWWW(t *testing.T, srv *httptest.Server, o runOpts, rtype string, mod func(*cobra.Command)) (stdout, stderr string, err error) {
	t.Helper()
	cmd, out, errOut := commandFor(t, srv, o)
	createType, createHost, createAnswer, createTTL = rtype, "www", "192.0.2.1", 300
	if rtype != "A" {
		createAnswer = "example.net"
	}
	t.Cleanup(func() {
		createType, createHost, createAnswer, createTTL, createIfNotExists = "", "@", "", defaultTTL, false
	})
	if mod != nil {
		mod(cmd)
	}
	err = runCreate(cmd, []string{"example.com"})
	return out.String(), errOut.String(), err
}

// The wait ends when the last nameserver serves the record, and the record
// prints as it does without --wait.
func TestDNSCreate_Wait(t *testing.T) {
	z, srv := newFakeZone(t)
	servers := checkDNS(t, "ns1.name.com", "ns2.name.com")
	servers[0].Set(dnstest.A("www.example.com", 300, "192.0.2.1"))
	asked := 0
	servers[1].OnReply(func(q dnsmessage.Question, _ bool, m *dnsmessage.Message) bool {
		if asked++; asked > 3 {
			m.RCode = dnsmessage.RCodeSuccess
			m.Answers = []dnsmessage.Resource{{
				Header: dnsmessage.ResourceHeader{Name: q.Name, Class: q.Class, TTL: 300},
				Body:   &dnsmessage.AResource{A: [4]byte{192, 0, 2, 1}},
			}}
		}
		return true
	})
	waitFor(t, time.Minute)
	stdout, stderr, err := createWWW(t, srv, runOpts{}, "A", nil)
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(stdout, "Created A www.example.com → 192.0.2.1 (id 100)") || !strings.Contains(stderr, "Served by all 2 nameservers") {
		t.Errorf("stdout %q, stderr %q", stdout, stderr)
	}
	if n := len(servers[0].Queries()); n != 1 {
		t.Errorf("a nameserver that serves the record was asked %d times, want 1", n)
	}
	if got := z.requestLog(); len(got) != 1 {
		t.Errorf("API requests = %q, want the POST alone", got)
	}
}

// On a timeout the record is still printed, and the error says the change was
// made.
func TestDNSCreate_WaitTimeout(t *testing.T) {
	_, srv := newFakeZone(t)
	checkDNS(t, "ns1.name.com")
	waitFor(t, 250*time.Millisecond)
	stdout, _, err := createWWW(t, srv, runOpts{format: output.FormatJSON}, "A", nil)
	if !strings.Contains(stdout, `"id": 100`) || !strings.Contains(stdout, `"changed": true`) {
		t.Errorf("the record's own output is missing: %q", stdout)
	}
	e, ok := errors.AsType[*cmdutil.WaitIncompleteError](err)
	if !ok {
		t.Fatalf("err = %v, want WaitIncompleteError", err)
	}
	for _, want := range []string{"the record is saved", "--wait-timeout of 250ms", "ns1.name.com has no such name"} {
		if !strings.Contains(e.Msg, want) {
			t.Errorf("message lacks %q: %s", want, e.Msg)
		}
	}
	if !strings.Contains(e.Hint, "do not run the command again") || !strings.Contains(e.Hint, "dns check example.com --host www --type A") {
		t.Errorf("hint = %q", e.Hint)
	}
}

// An interrupt, which reaches the wait as a cancelled context, says the same.
func TestDNSCreate_WaitInterrupted(t *testing.T) {
	_, srv := newFakeZone(t)
	ns := checkDNS(t, "ns1.name.com")[0]
	waitFor(t, time.Minute)
	stdout, _, err := createWWW(t, srv, runOpts{}, "A", func(cmd *cobra.Command) {
		ctx, cancel := context.WithCancel(cmd.Context())
		cmd.SetContext(ctx)
		ns.OnReply(func(dnsmessage.Question, bool, *dnsmessage.Message) bool { cancel(); return true })
	})
	if e, ok := errors.AsType[*cmdutil.WaitIncompleteError](err); !ok || !strings.Contains(e.Msg, "interrupted") || !strings.Contains(stdout, "Created") {
		t.Errorf("err = %v, stdout %q", err, stdout)
	}
}

// What --wait cannot do is refused before anything is sent.
func TestDNSCreate_WaitRefusedBeforeTheWrite(t *testing.T) {
	for _, tc := range []struct {
		name, ns, rtype string
		timeout         time.Duration
		want            string
		usage           bool
	}{
		{"another provider's nameservers", "ns1.other.example", "A", time.Minute, "not to name.com's nameservers", true},
		{"no delegation", "", "A", time.Minute, "nothing was sent", false},
		{"ANAME", "ns1.name.com", "ANAME", time.Minute, "ANAME", true},
		{"timeout", "ns1.name.com", "A", -time.Second, "must be positive", true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			z, srv := newFakeZone(t)
			if tc.ns == "" {
				checkDNS(t)
			} else {
				checkDNS(t, tc.ns)
			}
			waitFor(t, tc.timeout)
			_, _, err := createWWW(t, srv, runOpts{}, tc.rtype, nil)
			if err == nil || !strings.Contains(err.Error(), tc.want) {
				t.Errorf("err = %v, want %q", err, tc.want)
			}
			if _, usage := errors.AsType[*cmdutil.UsageError](err); usage != tc.usage {
				t.Errorf("usage error = %v, want %v", usage, tc.usage)
			}
			if got := z.requestLog(); len(got) != 0 {
				t.Errorf("sent %q", got)
			}
		})
	}
}

func TestDNSCreate_WaitDryRunAsksNoDNS(t *testing.T) {
	z, srv := newFakeZone(t)
	ns := checkDNS(t, "ns1.name.com")[0]
	waitFor(t, time.Minute)
	if _, _, err := createWWW(t, srv, runOpts{dryRun: true}, "A", nil); err != nil {
		t.Fatal(err)
	}
	if len(ns.Queries()) != 0 || len(z.writeLog()) != 0 {
		t.Errorf("queries %q, writes %q", ns.Queries(), z.writeLog())
	}
}

func TestDNSCreate_WaitForExisting(t *testing.T) {
	z, srv := newFakeZone(t, fakeRecord{ID: 7, Host: "www", Type: "A", Answer: "192.0.2.1", TTL: 300})
	ns := checkDNS(t, "ns1.name.com")[0]
	waitFor(t, 40*time.Millisecond)
	createIfNotExists = true
	stdout, _, err := createWWW(t, srv, runOpts{}, "A", nil)
	if _, ok := errors.AsType[*cmdutil.WaitIncompleteError](err); !ok || !strings.Contains(stdout, "already exists") {
		t.Errorf("err %v, stdout %q; want the wait to time out", err, stdout)
	}
	ns.Set(dnstest.A("www.example.com", 300, "192.0.2.1"))
	waitTimeout = time.Minute
	createIfNotExists = true
	if _, _, err := createWWW(t, srv, runOpts{}, "A", nil); err != nil {
		t.Error(err)
	}
	if len(z.writeLog()) != 0 {
		t.Errorf("wrote %q", z.writeLog())
	}
}

func TestWaitVerdict(t *testing.T) {
	a := func(ttl int64, ip string) *fakeRecord {
		return &fakeRecord{Host: "www", Type: "A", Answer: ip, TTL: ttl}
	}
	for _, tc := range []struct {
		name   string
		served []dnstest.Record
		rec    *fakeRecord
		old    *fakeRecord
		live   bool
	}{
		{"new value", []dnstest.Record{dnstest.A("www.example.com", 300, "192.0.2.2")}, a(300, "192.0.2.2"), a(300, "192.0.2.1"), true},
		{"old value", []dnstest.Record{dnstest.A("www.example.com", 300, "192.0.2.1")}, a(300, "192.0.2.2"), a(300, "192.0.2.1"), false},
		{"both", []dnstest.Record{dnstest.A("www.example.com", 300, "192.0.2.1"), dnstest.A("www.example.com", 300, "192.0.2.2")}, a(300, "192.0.2.2"), a(300, "192.0.2.1"), false},
		{"old TTL", []dnstest.Record{dnstest.A("www.example.com", 300, "192.0.2.1")}, a(600, "192.0.2.1"), a(300, "192.0.2.1"), false},
		{"another record's TTL", []dnstest.Record{dnstest.A("www.example.com", 300, "192.0.2.1"), dnstest.A("www.example.com", 300, "192.0.2.9")}, a(600, "192.0.2.1"), nil, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			z, srv := newFakeZone(t, fakeRecord{ID: 7, Host: "www", Type: "A", Answer: "192.0.2.1", TTL: 300})
			if tc.old != nil {
				z.records[0].TTL = tc.old.TTL
			}
			checkDNS(t, "ns1.name.com")[0].Set(tc.served...)
			timeout := 40 * time.Millisecond
			if tc.live {
				timeout = time.Minute
			}
			waitFor(t, timeout)
			cmd, _, _ := commandFor(t, srv, runOpts{})
			w, err := prepareWait(cmd, "example.com", "A")
			if err != nil {
				t.Fatal(err)
			}
			rec := savedRecord(nil, "A", tc.rec.Host, tc.rec.Answer, &tc.rec.TTL, nil)
			var werr error
			if tc.old == nil {
				werr = w.after(nil, rec, nil)
			} else {
				werr = w.after(nil, rec, savedRecord(nil, "A", tc.old.Host, tc.old.Answer, &tc.old.TTL, nil))
			}
			if (werr == nil) != tc.live {
				t.Errorf("wait = %v, want served %v", werr, tc.live)
			}
		})
	}
}

// `dns update` waits for the change, and for a record already as asked.
func TestDNSUpdate_Wait(t *testing.T) {
	z, srv := newFakeZone(t, fakeRecord{ID: 7, Host: "www", Type: "A", Answer: "192.0.2.1", TTL: 300})
	ns := checkDNS(t, "ns1.name.com")[0]
	ns.Set(dnstest.A("www.example.com", 300, "192.0.2.2"))
	waitFor(t, time.Minute)
	update := func(answer string) (string, error) {
		cmd, out, _ := commandFor(t, srv, runOpts{})
		cmd.Flags().StringVar(&updateAnswer, "answer", "", "")
		if err := cmd.Flags().Set("answer", answer); err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { updateAnswer = "" })
		err := runUpdate(cmd, []string{"example.com", "7"})
		return out.String(), err
	}
	if stdout, err := update("192.0.2.2"); err != nil || !strings.Contains(stdout, "Updated A www.example.com") {
		t.Errorf("update = %q, %v", stdout, err)
	}
	if stdout, err := update("192.0.2.2"); err != nil || !strings.Contains(stdout, "nothing to change") {
		t.Errorf("no-op update = %q, %v", stdout, err)
	}
	if got := z.writeLog(); len(got) != 1 {
		t.Errorf("writes = %q, want one PUT", got)
	}
	waitTimeout = 40 * time.Millisecond
	if _, err := update("192.0.2.3"); err == nil {
		t.Error("an update that is not served did not time out")
	}
}
