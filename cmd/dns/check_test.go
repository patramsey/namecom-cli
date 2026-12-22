package dns

import (
	"encoding/json"
	"errors"
	"fmt"
	"net/http/httptest"
	"slices"
	"strings"
	"testing"

	"golang.org/x/net/dns/dnsmessage"

	"github.com/patramsey/namecom-cli/cmd/cmdutil"
	"github.com/patramsey/namecom-cli/internal/dnsquery/dnstest"
	"github.com/patramsey/namecom-cli/internal/output"
)

// checkDNS delegates example.com to nameservers called names and points the
// commands at them.
func checkDNS(t *testing.T, names ...string) []*dnstest.Server {
	t.Helper()
	n := dnstest.New(t)
	servers := n.Delegate("example.com", names...)
	t.Cleanup(StubDNS(n.Client()))
	return servers
}

type checkFlags struct {
	host, rtype string
	exitStatus  bool
	quiet       bool
}

func runCheckWith(t *testing.T, srv *httptest.Server, o runOpts, f checkFlags) (stdout, stderr string, err error) {
	t.Helper()
	cmd, out, errOut := commandFor(t, srv, o)
	cmdutil.Out(cmd).QuietMode = f.quiet
	checkHost, checkType, checkExitStatus = f.host, f.rtype, f.exitStatus
	t.Cleanup(func() { checkHost, checkType, checkExitStatus = "", "", false })
	err = runCheck(cmd, []string{"example.com"})
	return out.String(), errOut.String(), err
}

// checkRows runs `dns check -o json` and returns its rows by record ID.
func checkRows(t *testing.T, srv *httptest.Server) map[int]checkedRecord {
	t.Helper()
	stdout, _, err := runCheckWith(t, srv, runOpts{format: output.FormatJSON}, checkFlags{})
	if err != nil {
		t.Fatal(err)
	}
	var doc struct {
		Data []checkedRecord `json:"data"`
	}
	if err := json.Unmarshal([]byte(stdout), &doc); err != nil {
		t.Fatalf("%v\n%s", err, stdout)
	}
	rows := map[int]checkedRecord{}
	for _, r := range doc.Data {
		rows[r.ID] = r
	}
	return rows
}

// Every type, spelled as the API stores it and served as DNS carries it, is
// the same record.
func TestDNSCheck_LiveInEverySpelling(t *testing.T) {
	long := strings.Repeat("k", 300)
	_, srv := newFakeZone(t,
		fakeRecord{ID: 1, Type: "A", Answer: "192.0.2.1", TTL: 300},
		fakeRecord{ID: 2, Type: "A", Answer: "192.0.2.2", TTL: 600}, // one RRset, one TTL
		fakeRecord{ID: 3, Host: "WWW", Type: "CNAME", Answer: "Example.NET", TTL: 300},
		fakeRecord{ID: 4, Type: "MX", Answer: "mail.example.net", TTL: 300, Priority: prio(10)},
		fakeRecord{ID: 5, Host: "_sip._tcp", Type: "SRV", Answer: "10 5060 sip.example.net", TTL: 300, Priority: prio(20)},
		fakeRecord{ID: 6, Host: "q", Type: "TXT", Answer: `has \"quotes\" and ; semicolon`, TTL: 300},
		fakeRecord{ID: 7, Host: "q", Type: "TXT", Answer: `"say \"x\""`, TTL: 300},
		fakeRecord{ID: 8, Host: "q", Type: "TXT", Answer: `"part one ""part two"`, TTL: 300},
		fakeRecord{ID: 9, Host: "dkim", Type: "TXT", Answer: long, TTL: 300},
		fakeRecord{ID: 10, Type: "AAAA", Answer: "2001:DB8:0:0::1", TTL: 300},
		fakeRecord{ID: 11, Type: "CAA", Answer: `0 issue "letsencrypt.org"`, TTL: 300},
		fakeRecord{ID: 12, Host: "*", Type: "A", Answer: "192.0.2.9", TTL: 300},
		fakeRecord{ID: 13, Host: "bücher", Type: "A", Answer: "192.0.2.10", TTL: 300},
		fakeRecord{ID: 14, Host: "sub", Type: "NS", Answer: "ns.example.net", TTL: 300},
	)
	ns := checkDNS(t, "ns1.name.com")[0]
	ns.Set(
		dnstest.A("example.com", 300, "192.0.2.2"), dnstest.A("example.com", 300, "192.0.2.1"),
		dnstest.CNAME("www.example.com", 300, "example.net"),
		dnstest.MX("example.com", 300, 10, "MAIL.example.net"),
		dnstest.SRV("_sip._tcp.example.com", 300, 20, 10, 5060, "sip.example.net"),
		dnstest.TXT("q.example.com", 300, `has "quotes" and ; semicolon`),
		dnstest.TXT("q.example.com", 300, `say "x"`),
		dnstest.TXT("q.example.com", 300, "part one ", "part two"),
		dnstest.TXT("dkim.example.com", 300, long[:255], long[255:]),
		dnstest.AAAA("example.com", 300, "2001:db8::1"),
		dnstest.CAA("example.com", 300, 0, "issue", "letsencrypt.org"),
		dnstest.A("*.example.com", 300, "192.0.2.9"),
		dnstest.A("xn--bcher-kva.example.com", 300, "192.0.2.10"),
	)
	// A delegation below the apex is a referral, not an answer.
	ns.OnReply(func(q dnsmessage.Question, _ bool, m *dnsmessage.Message) bool {
		if q.Name.String() == "sub.example.com." {
			refer(m, "sub.example.com.", "ns.example.net.")
		}
		return true
	})
	rows := checkRows(t, srv)
	if len(rows) != 14 {
		t.Fatalf("%d rows, want 14", len(rows))
	}
	for id, r := range rows {
		if r.Status != servedLive || r.Detail != "" || len(r.Nameservers[0].Unlisted) > 0 {
			t.Errorf("record %d (%s %q %q) = %s %q, unlisted %q", id, r.Type, r.Host, r.Answer, r.Status, r.Detail, r.Nameservers[0].Unlisted)
		}
	}
}

// refer turns m into a referral of owner to nameserver ns.
func refer(m *dnsmessage.Message, owner, ns string) {
	m.Authoritative, m.RCode, m.Answers = false, dnsmessage.RCodeSuccess, nil
	m.Authorities = []dnsmessage.Resource{{
		Header: dnsmessage.ResourceHeader{Name: dnsmessage.MustNewName(owner), Class: dnsmessage.ClassINET, TTL: 300},
		Body:   &dnsmessage.NSResource{NS: dnsmessage.MustNewName(ns)},
	}}
}

func TestDNSCheck_Problems(t *testing.T) {
	_, srv := newFakeZone(t,
		fakeRecord{ID: 1, Host: "gone", Type: "A", Answer: "192.0.2.1", TTL: 300},
		fakeRecord{ID: 2, Host: "old", Type: "A", Answer: "192.0.2.1", TTL: 300},
		fakeRecord{ID: 3, Host: "ttl", Type: "A", Answer: "192.0.2.1", TTL: 600},
		fakeRecord{ID: 4, Host: "mx", Type: "MX", Answer: "mail.example.net", TTL: 300, Priority: prio(10)},
		fakeRecord{ID: 5, Host: "alias", Type: "A", Answer: "192.0.2.1", TTL: 300},
		fakeRecord{ID: 6, Host: "two", Type: "A", Answer: "192.0.2.1", TTL: 300},
		fakeRecord{ID: 7, Host: "two", Type: "A", Answer: "192.0.2.2", TTL: 300},
		fakeRecord{ID: 8, Host: "refused", Type: "A", Answer: "192.0.2.1", TTL: 300},
		fakeRecord{ID: 9, Host: "a.sub", Type: "A", Answer: "192.0.2.1", TTL: 300},
		fakeRecord{ID: 10, Host: "aname", Type: "ANAME", Answer: "example.net", TTL: 300},
		fakeRecord{ID: 11, Host: "noaname", Type: "ANAME", Answer: "example.net", TTL: 300},
		fakeRecord{ID: 12, Host: "cached", Type: "A", Answer: "192.0.2.1", TTL: 300},
		fakeRecord{ID: 13, Host: "odd", Type: "HTTPS", Answer: "x", TTL: 300},
	)
	ns := checkDNS(t, "ns1.name.com")[0]
	ns.Set(
		dnstest.A("old.example.com", 300, "192.0.2.66"),
		dnstest.A("ttl.example.com", 300, "192.0.2.1"),
		dnstest.MX("mx.example.com", 300, 20, "mail.example.net"),
		dnstest.CNAME("alias.example.com", 300, "example.net"),
		dnstest.A("two.example.com", 300, "192.0.2.1"),
		dnstest.A("aname.example.com", 300, "198.51.100.7"),
		dnstest.A("cached.example.com", 300, "192.0.2.1"),
	)
	ns.OnReply(func(q dnsmessage.Question, _ bool, m *dnsmessage.Message) bool {
		switch q.Name.String() {
		case "refused.example.com.":
			m.RCode = dnsmessage.RCodeRefused
		case "a.sub.example.com.":
			refer(m, "sub.example.com.", "ns.example.net.")
		case "cached.example.com.":
			m.Authoritative = false
		}
		return true
	})
	rows := checkRows(t, srv)
	for id, want := range map[int][2]string{
		1:  {servedMissing, "no such name"},
		2:  {servedStale, "serves 192.0.2.66"},
		3:  {servedStale, "TTL 300, not 600"},
		4:  {servedStale, "priority 20, not 10"},
		5:  {servedStale, "CNAME to example.net"},
		6:  {servedLive, ""},
		7:  {servedMissing, "only the other values"},
		8:  {servedError, "REFUSED"},
		9:  {servedMissing, "delegated to ns.example.net"},
		10: {servedUnverifiable, "198.51.100.7"},
		11: {servedMissing, "no address"},
		12: {servedError, "without authority"},
		13: {servedUnverifiable, "HTTPS"},
	} {
		if r := rows[id]; r.Status != want[0] || !strings.Contains(r.Detail, want[1]) {
			t.Errorf("record %d (%s) = %s %q, want %s %q", id, r.Host, r.Status, r.Detail, want[0], want[1])
		}
	}
}

// Nameservers that disagree are named, and the outputs people and scripts
// read say which records are not served.
func TestDNSCheck_OutputsAndExitStatus(t *testing.T) {
	z, srv := newFakeZone(t,
		fakeRecord{ID: 1, Host: "www", Type: "A", Answer: "192.0.2.1", TTL: 300},
		fakeRecord{ID: 2, Host: "api", Type: "A", Answer: "192.0.2.2", TTL: 300},
	)
	servers := checkDNS(t, "ns1.name.com", "ns2.name.com")
	servers[0].Set(dnstest.A("www.example.com", 300, "192.0.2.1"), dnstest.A("www.example.com", 300, "192.0.2.7"), dnstest.A("api.example.com", 300, "192.0.2.2"))
	servers[1].Set(dnstest.A("www.example.com", 300, "192.0.2.1"))

	stdout, stderr, err := runCheckWith(t, srv, runOpts{}, checkFlags{})
	if err != nil {
		t.Fatalf("without --exit-status: %v", err)
	}
	if !strings.Contains(stdout, "ns2.name.com: has no such name") || strings.Contains(stdout, "ns1.name.com") {
		t.Errorf("table should name the nameserver that differs:\n%s", stdout)
	}
	for _, want := range []string{"2 records", "1 live", "1 missing", "asked ns1.name.com, ns2.name.com", "A www is also served as 192.0.2.7, which the API does not list"} {
		if !strings.Contains(stderr, want) {
			t.Errorf("stderr lacks %q:\n%s", want, stderr)
		}
	}
	if got := z.requestLog(); len(got) != 1 {
		t.Errorf("API requests = %q, want one", got)
	}

	stdout, _, err = runCheckWith(t, srv, runOpts{}, checkFlags{quiet: true, exitStatus: true})
	if stdout != "2\n" {
		t.Errorf("-q = %q, want the ID of the record not served", stdout)
	}
	if _, ok := errors.AsType[*cmdutil.NotServedError](err); !ok {
		t.Errorf("--exit-status = %v, want NotServedError", err)
	}

	stdout, _, err = runCheckWith(t, srv, runOpts{format: output.FormatTSV}, checkFlags{host: "www.example.com", rtype: "a", exitStatus: true})
	if want := "ID\tTYPE\tHOST\tANSWER\tSTATUS\tDETAIL\n1\tA\twww\t192.0.2.1\tlive\t\n"; err != nil || stdout != want {
		t.Errorf("tsv = %q, %v; want %q", stdout, err, want)
	}

	// Nothing matches: no DNS is asked, and the JSON is still a list.
	before := len(servers[0].Queries())
	stdout, _, err = runCheckWith(t, srv, runOpts{format: output.FormatJSON}, checkFlags{host: "nope"})
	if err != nil || canonical(stdout) != `{"data":[]}` {
		t.Errorf("no match = %q, %v", stdout, err)
	}
	if len(servers[0].Queries()) != before {
		t.Error("nameservers were asked about nothing")
	}
}

func TestDNSCheck_NotNamecomNameservers(t *testing.T) {
	_, srv := newFakeZone(t, fakeRecord{ID: 1, Host: "www", Type: "A", Answer: "192.0.2.1", TTL: 300})
	checkDNS(t, "ns1.other.example")[0].Set(dnstest.SOA("example.com", "ns1.other.example", "dns.other.example"))
	_, stderr, err := runCheckWith(t, srv, runOpts{}, checkFlags{})
	if err != nil || !strings.Contains(stderr, "delegated to ns1.other.example, not to name.com's nameservers") {
		t.Errorf("err %v, stderr:\n%s", err, stderr)
	}
}

func TestDNSCheck_NotDelegated(t *testing.T) {
	_, srv := newFakeZone(t, fakeRecord{ID: 1, Host: "www", Type: "A", Answer: "192.0.2.1", TTL: 300})
	checkDNS(t)
	stdout, _, err := runCheckWith(t, srv, runOpts{}, checkFlags{})
	if err == nil || !strings.Contains(err.Error(), "not delegated") || stdout != "" {
		t.Errorf("err = %v, stdout %q", err, stdout)
	}
}

// A nameserver's answer cannot send escape sequences to the terminal.
func TestDNSCheck_ServedValuesAreSanitized(t *testing.T) {
	_, srv := newFakeZone(t, fakeRecord{ID: 1, Host: "t", Type: "TXT", Answer: "v", TTL: 300})
	checkDNS(t, "ns1.name.com")[0].Set(dnstest.TXT("t.example.com", 300, "\x1b[2Jevil\nline"))
	stdout, stderr, err := runCheckWith(t, srv, runOpts{}, checkFlags{})
	if err != nil || strings.Contains(stdout+stderr, "\x1b") || !strings.Contains(stdout, `\x1b[2Jevil\nline`) {
		t.Errorf("err %v, output:\n%q", err, stdout)
	}
}

// A large zone is not asked about without limit, and what was left out does
// not pass for checked.
func TestDNSCheck_BoundsQueries(t *testing.T) {
	var recs []fakeRecord
	var served []dnstest.Record
	for i := range maxCheckSets + 5 {
		host := fmt.Sprintf("h%d", i)
		recs = append(recs, fakeRecord{ID: i + 1, Host: host, Type: "A", Answer: "192.0.2.1", TTL: 300})
		served = append(served, dnstest.A(host+".example.com", 300, "192.0.2.1"))
	}
	_, srv := newFakeZone(t, recs...)
	ns := checkDNS(t, "ns1.name.com")[0]
	ns.Set(served...)
	stdout, stderr, err := runCheckWith(t, srv, runOpts{}, checkFlags{quiet: true, exitStatus: true})
	if err == nil || strings.Count(stdout, "\n") != 5 || !strings.Contains(stderr, "only the first 250 of 255") {
		t.Errorf("err %v, stdout %q, stderr %q", err, stdout, stderr)
	}
	if n := len(ns.Queries()); n != maxCheckSets {
		t.Errorf("%d queries, want %d", n, maxCheckSets)
	}
	if q := ns.Queries(); len(slices.Compact(slices.Sorted(slices.Values(q)))) != len(q) {
		t.Error("a question was asked twice")
	}
}
