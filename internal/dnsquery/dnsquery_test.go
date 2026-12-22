package dnsquery_test

import (
	"context"
	"errors"
	"slices"
	"strings"
	"testing"
	"time"

	"golang.org/x/net/dns/dnsmessage"

	"github.com/patramsey/namecom-cli/internal/dnsquery"
	"github.com/patramsey/namecom-cli/internal/dnsquery/dnstest"
)

// one sets up example.com with a single nameserver and returns both ends.
func one(t *testing.T) (*dnstest.Server, *dnsquery.Server) {
	t.Helper()
	n := dnstest.New(t)
	stub := n.Delegate("example.com", "ns1.name.com")[0]
	servers, err := n.Client().Nameservers(t.Context(), "example.com")
	if err != nil || len(servers) != 1 {
		t.Fatalf("Nameservers = %v, %v; want one", servers, err)
	}
	return stub, servers[0]
}

func values(a *dnsquery.Answer) []string {
	var v []string
	for _, r := range a.Records {
		v = append(v, r.Value)
	}
	return v
}

func TestQuery_Values(t *testing.T) {
	stub, srv := one(t)
	const d = "example.com"
	stub.Set(
		dnstest.A(d, 300, "192.0.2.1"), dnstest.A(d, 300, "192.0.2.2"),
		dnstest.AAAA(d, 300, "2001:db8::1"),
		dnstest.MX(d, 300, 10, "Mail.Example.com"), dnstest.MX(d, 300, 0, "."),
		dnstest.NS(d, 300, "NS1.name.com"),
		dnstest.TXT(d, 300, "part one ", "part two"),
		dnstest.CAA(d, 300, 0, "issue", "letsencrypt.org"),
		dnstest.SRV(d, 300, 5, 10, 5060, "sip.example.com"),
		dnstest.CNAME("www.example.com", 60, "example.com"),
	)
	for rtype, want := range map[string][]string{
		"A":    {"192.0.2.1", "192.0.2.2"},
		"AAAA": {"2001:db8::1"},
		"MX":   {"mail.example.com", "."},
		"NS":   {"ns1.name.com"},
		"TXT":  {"part one part two"},
		"CAA":  {"0 issue letsencrypt.org"},
		"SRV":  {"10 5060 sip.example.com"},
	} {
		ans, err := srv.Query(t.Context(), "EXAMPLE.com", rtype)
		if err != nil {
			t.Errorf("%s: %v", rtype, err)
			continue
		}
		if got := values(ans); !slices.Equal(got, want) {
			t.Errorf("%s = %q, want %q", rtype, got, want)
		}
		if !ans.Authoritative || ans.Records[0].TTL != 300 {
			t.Errorf("%s: authoritative %v, TTL %d", rtype, ans.Authoritative, ans.Records[0].TTL)
		}
	}

	ans, err := srv.Query(t.Context(), "www.example.com", "A")
	if err != nil || len(ans.Records) != 0 || ans.CNAME != "example.com" {
		t.Errorf("A at an alias = %+v, %v; want no records and the CNAME", ans, err)
	}
	ans, err = srv.Query(t.Context(), "nope.example.com", "A")
	if err != nil || !ans.NXDomain {
		t.Errorf("missing name = %+v, %v; want NXDomain", ans, err)
	}
}

func TestQuery_TruncatedGoesToTCP(t *testing.T) {
	stub, srv := one(t)
	stub.Set(dnstest.TXT("example.com", 300, "long"))
	stub.OnReply(func(_ dnsmessage.Question, tcp bool, m *dnsmessage.Message) bool {
		if !tcp {
			m.Truncated, m.Answers = true, nil
		}
		return true
	})
	ans, err := srv.Query(t.Context(), "example.com", "TXT")
	if err != nil || !slices.Equal(values(ans), []string{"long"}) {
		t.Fatalf("answer = %+v, %v; want the TCP one", ans, err)
	}
	if q := stub.Queries(); len(q) != 2 || !strings.HasPrefix(q[1], "tcp ") {
		t.Errorf("queries = %q, want UDP then TCP", q)
	}
}

// A reply with another ID, or to another question, is not believed.
func TestQuery_MismatchedReplies(t *testing.T) {
	for name, forge := range map[string]func(m *dnsmessage.Message){
		"id":       func(m *dnsmessage.Message) { m.ID++ },
		"name":     func(m *dnsmessage.Message) { m.Questions[0].Name = dnsmessage.MustNewName("evil.example.") },
		"type":     func(m *dnsmessage.Message) { m.Questions[0].Type = dnsmessage.TypeMX },
		"not a qr": func(m *dnsmessage.Message) { m.Response = false },
	} {
		t.Run(name, func(t *testing.T) {
			n := dnstest.New(t)
			stub := n.Delegate("example.com", "ns1.name.com")[0]
			stub.Set(dnstest.A("example.com", 300, "192.0.2.66"))
			c := n.Client()
			servers, err := c.Nameservers(t.Context(), "example.com")
			if err != nil {
				t.Fatal(err)
			}
			c.Timeout = 30 * time.Millisecond
			stub.OnReply(func(_ dnsmessage.Question, _ bool, m *dnsmessage.Message) bool { forge(m); return true })
			if ans, err := servers[0].Query(t.Context(), "example.com", "A"); err == nil {
				t.Errorf("a forged reply was believed: %+v", ans)
			}
		})
	}
}

func TestQuery_ErrorCodesAndEDNSFallback(t *testing.T) {
	stub, srv := one(t)
	stub.Set(dnstest.A("example.com", 300, "192.0.2.1"))
	code := dnsmessage.RCodeRefused
	stub.OnReply(func(_ dnsmessage.Question, _ bool, m *dnsmessage.Message) bool { m.RCode = code; return true })
	_, err := srv.Query(t.Context(), "example.com", "A")
	if err == nil || !strings.Contains(err.Error(), "REFUSED") {
		t.Errorf("err = %v, want REFUSED", err)
	}
	if n := len(stub.Queries()); n != 1 {
		t.Errorf("a refusal was asked %d times, want 1", n)
	}

	first := true
	stub.OnReply(func(_ dnsmessage.Question, _ bool, m *dnsmessage.Message) bool {
		if first {
			first, m.RCode = false, dnsmessage.RCodeFormatError
		}
		return true
	})
	if ans, err := srv.Query(t.Context(), "example.com", "A"); err != nil || len(ans.Records) != 1 {
		t.Errorf("after FORMERR: %+v, %v; want the plain query's answer", ans, err)
	}
}

// A nameserver that answers nothing is asked a bounded number of times, and
// again after Retry.
func TestQuery_DeadServerIsLeftAlone(t *testing.T) {
	n := dnstest.New(t)
	stub := n.Delegate("example.com", "ns1.name.com")[0]
	c := n.Client()
	servers, err := c.Nameservers(t.Context(), "example.com")
	if err != nil {
		t.Fatal(err)
	}
	c.Timeout = 10 * time.Millisecond
	stub.OnReply(func(dnsmessage.Question, bool, *dnsmessage.Message) bool { return false })
	for range 10 {
		if _, err := servers[0].Query(t.Context(), "example.com", "A"); err == nil || !strings.Contains(err.Error(), "in time") {
			t.Fatalf("err = %v, want a timeout", err)
		}
	}
	if n := len(stub.Queries()); n > 4 {
		t.Errorf("a dead server was sent %d queries, want at most 4 (two tries each for two questions)", n)
	}
	stub.OnReply(nil)
	servers[0].Retry()
	c.Timeout = 2 * time.Second
	if _, err := servers[0].Query(t.Context(), "example.com", "A"); err != nil {
		t.Errorf("after Retry: %v", err)
	}
}

func TestQuery_CancelledContext(t *testing.T) {
	stub, srv := one(t)
	ctx, cancel := context.WithCancel(t.Context())
	stub.OnReply(func(dnsmessage.Question, bool, *dnsmessage.Message) bool { cancel(); return false })
	start := time.Now()
	if _, err := srv.Query(ctx, "example.com", "A"); err == nil {
		t.Error("a cancelled query succeeded")
	}
	if d := time.Since(start); d > time.Second {
		t.Errorf("cancelling took %s", d)
	}
}

// An unreachable IPv6 address does not make a nameserver unreachable, and an
// IPv4 one is tried first.
func TestQuery_AddressFallback(t *testing.T) {
	n := dnstest.New(t)
	n.Delegate("example.com", "ns1.name.com")[0].Set(dnstest.A("example.com", 300, "192.0.2.1"))
	n.SetHost("ns1.name.com", "2001:db8::53", "203.0.113.9", "192.0.2.1")
	servers, err := n.Client().Nameservers(t.Context(), "example.com")
	if err != nil {
		t.Fatal(err)
	}
	if ans, err := servers[0].Query(t.Context(), "example.com", "A"); err != nil || len(ans.Records) != 1 {
		t.Errorf("answer = %+v, %v", ans, err)
	}

	n.SetHost("ns1.name.com", "2001:db8::53")
	servers, err = n.Client().Nameservers(t.Context(), "example.com")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := servers[0].Query(t.Context(), "example.com", "A"); err == nil || !strings.Contains(err.Error(), "could not be reached") {
		t.Errorf("err = %v, want unreachable", err)
	}
}

func names(servers []*dnsquery.Server) []string {
	var out []string
	for _, s := range servers {
		out = append(out, s.Name)
	}
	return out
}

func TestNameservers(t *testing.T) {
	t.Run("the parent's delegation wins over the resolver", func(t *testing.T) {
		n := dnstest.New(t)
		n.Delegate("example.com", "ns2.name.com", "ns1.name.com")
		n.SetNS("example.com", "stale.example.net")
		got, err := n.Client().Nameservers(t.Context(), "Example.com.")
		if err != nil || !slices.Equal(names(got), []string{"ns1.name.com", "ns2.name.com"}) {
			t.Errorf("got %q, %v", names(got), err)
		}
	})
	t.Run("not delegated", func(t *testing.T) {
		n := dnstest.New(t)
		n.Delegate("example.com")
		if _, err := n.Client().Nameservers(t.Context(), "example.com"); !errors.Is(err, dnsquery.ErrNotDelegated) {
			t.Errorf("err = %v, want ErrNotDelegated", err)
		}
	})
	t.Run("the resolver when the parent cannot be reached", func(t *testing.T) {
		n := dnstest.New(t)
		n.SetNS("com", "gone.nic.com")
		n.SetNS("example.com", "NS1.name.com")
		got, err := n.Client().Nameservers(t.Context(), "example.com")
		if err != nil || !slices.Equal(names(got), []string{"ns1.name.com"}) {
			t.Errorf("got %q, %v", names(got), err)
		}
	})
	t.Run("a parent that is not a zone is skipped", func(t *testing.T) {
		n := dnstest.New(t)
		n.Delegate("example.gen.in", "ns1.name.com")
		n.SetNS("gen.in")
		n.SetNS("in", "a.nic.gen.in")
		got, err := n.Client().Nameservers(t.Context(), "example.gen.in")
		if err != nil || len(got) != 1 {
			t.Errorf("got %q, %v", names(got), err)
		}
	})
	// Some home resolvers answer NS for every TLD with nothing. The stale
	// answer they have cached for the domain must not be used instead.
	t.Run("the root when the resolver knows no parent", func(t *testing.T) {
		for _, delegated := range []bool{true, false} {
			n := dnstest.New(t)
			if delegated {
				n.Delegate("example.com", "ns1.name.com")
			} else {
				n.Delegate("example.com")
			}
			n.SetNS("com")
			n.SetNS("example.com", "stale.example.net")
			root := n.AddServer("a.root-servers.net", "198.41.0.4")
			root.OnReply(func(_ dnsmessage.Question, _ bool, m *dnsmessage.Message) bool {
				m.Authoritative, m.RCode = false, dnsmessage.RCodeSuccess
				m.Authorities = []dnsmessage.Resource{{
					Header: dnsmessage.ResourceHeader{Name: dnsmessage.MustNewName("com."), Type: dnsmessage.TypeNS, Class: dnsmessage.ClassINET, TTL: 60},
					Body:   &dnsmessage.NSResource{NS: dnsmessage.MustNewName("a.nic.com.")},
				}}
				return true
			})
			got, err := n.Client().Nameservers(t.Context(), "example.com")
			if delegated && (err != nil || !slices.Equal(names(got), []string{"ns1.name.com"})) {
				t.Errorf("got %q, %v", names(got), err)
			}
			if !delegated && !errors.Is(err, dnsquery.ErrNotDelegated) {
				t.Errorf("err = %v, want ErrNotDelegated", err)
			}
		}
	})
	t.Run("no DNS at all", func(t *testing.T) {
		if _, err := dnstest.New(t).Client().Nameservers(t.Context(), "example.com"); err == nil || errors.Is(err, dnsquery.ErrNotDelegated) {
			t.Errorf("err = %v, want a lookup failure", err)
		}
	})
}

func TestRunBy(t *testing.T) {
	for _, tc := range []struct {
		name, ns, primary string
		want              bool
	}{
		{"by nameserver name", "ns1abc.name.com", "other.example.net", true},
		{"vanity nameserver, by SOA", "ns1.example.com", "ns1.name.com", true},
		{"another provider", "ns1.cloudflare.example", "ns1.cloudflare.example", false},
		{"a lookalike", "ns1.notname.com", "ns1.notname.com", false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			n := dnstest.New(t)
			n.Delegate("example.com", tc.ns)[0].Set(dnstest.SOA("example.com", tc.primary, "hostmaster.example.net"))
			servers, err := n.Client().Nameservers(t.Context(), "example.com")
			if err != nil {
				t.Fatal(err)
			}
			if got := dnsquery.RunBy(t.Context(), servers, "example.com", "name.com"); got != tc.want {
				t.Errorf("RunBy = %v, want %v", got, tc.want)
			}
		})
	}
}
