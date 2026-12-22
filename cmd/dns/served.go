package dns

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"strconv"
	"strings"

	coreapigo "github.com/namedotcom/core-api-go"
	"github.com/patramsey/namecom-cli/cmd/cmdutil"
	"github.com/patramsey/namecom-cli/internal/dnsquery"
	"github.com/patramsey/namecom-cli/internal/output"
)

// This file compares records as the API lists them with what a nameserver
// serves. `dns check` and --wait both decide by it.

// What a nameserver does with a record.
const (
	// servedLive: it serves the record as the API lists it, TTL included.
	servedLive = "live"
	// servedMissing: it does not serve the record, and serves nothing else
	// in its place.
	servedMissing = "missing"
	// servedStale: it serves something else in its place: another value,
	// priority or TTL, or a CNAME.
	servedStale = "stale"
	// servedUnverifiable: what it serves cannot be compared with the
	// record. An ANAME is served as the addresses its target has.
	servedUnverifiable = "unverifiable"
	// servedError: it was not asked, or gave no usable answer.
	servedError = "error"
)

// newDNSClient makes the client that queries nameservers. StubDNS replaces it.
var newDNSClient = func() *dnsquery.Client { return &dnsquery.Client{} }

// StubDNS makes the commands query nameservers through c, and returns a
// function that restores the real DNS. It is for tests:
//
//	defer dns.StubDNS(dnstest.New(t).Client())()
func StubDNS(c *dnsquery.Client) func() {
	prev := newDNSClient
	newDNSClient = func() *dnsquery.Client { return c }
	return func() { newDNSClient = prev }
}

// servedWant is a record as a nameserver should serve it.
type servedWant struct {
	value    string // as normAnswer gives it
	priority int64
	ttl      int64 // 0 when any will do
}

// wanted is what a nameserver should serve for r.
func wanted(r *coreapigo.Record) servedWant {
	rtype := strings.ToUpper(derefStr(r.Type))
	w := servedWant{value: normAnswer(rtype, derefStr(r.Answer)), ttl: r.TTL}
	if typeHasPriority(rtype) {
		w.priority = derefInt64(r.Priority)
	}
	return w
}

// servedValue is a served record's value in the form normAnswer gives the
// API's, so the two compare equal whichever way a TXT value was stored.
func servedValue(rtype string, r dnsquery.Record) string {
	if rtype == "TXT" {
		return unescapeStoredTXT(r.Value)
	}
	return normAnswer(rtype, r.Value)
}

// servedText is a served record's value for people.
func servedText(rtype string, r dnsquery.Record) string {
	if typeHasPriority(rtype) {
		return fmt.Sprintf("%d %s", r.Priority, r.Value)
	}
	return r.Value
}

// verdict is what one nameserver does with one record.
type verdict struct {
	status, detail string
}

// rrset is what one nameserver answered for one host and type.
type rrset struct {
	rtype   string
	records []dnsquery.Record
	// problem is why records is empty, when it is.
	problem verdict
}

// readAnswer reads a nameserver's answer, or its failure to give one, to a
// question about the rtype records at fqdn, a name in domain.
func readAnswer(rtype, fqdn, domain string, ans *dnsquery.Answer, err error) rrset {
	set := rrset{rtype: rtype}
	fail := func(status, detail string) rrset {
		set.problem = verdict{status, detail}
		return set
	}
	if err != nil {
		return fail(servedError, err.Error())
	}
	if len(ans.Records) == 0 && len(ans.Referral) > 0 && !ans.Authoritative {
		// The zone hands a name below its apex to other nameservers. That is
		// how NS records there are served, and why others there are not.
		owner := ans.Referral[0].Name
		if owner != domain && dnsquery.InZone(owner, domain) {
			if rtype == "NS" && owner == fqdn {
				set.records = ans.Referral
				return set
			}
			var to []string
			for _, r := range ans.Referral {
				to = append(to, r.Value)
			}
			return fail(servedMissing, fmt.Sprintf("%s is delegated to %s, which answer for it instead", owner, strings.Join(to, ", ")))
		}
	}
	if !ans.Authoritative {
		// Either the server does not host the zone, or something on the way
		// — a router or firewall that intercepts DNS — answered from a cache.
		return fail(servedError, "answered without authority: it does not host the domain, or something on this network answers DNS in its place")
	}
	switch {
	case len(ans.Records) > 0:
		set.records = ans.Records
	case ans.CNAME != "":
		return fail(servedStale, "serves a CNAME to "+ans.CNAME+" instead")
	case ans.NXDomain:
		return fail(servedMissing, "has no such name")
	default:
		return fail(servedMissing, "has no "+rtype+" record there")
	}
	return set
}

// judge compares w with what the nameserver served. listed is every record
// the API has at that host and type, w among them.
func (s rrset) judge(w servedWant, listed []servedWant) verdict {
	if len(s.records) == 0 {
		return s.problem
	}
	for _, r := range s.records {
		if servedValue(s.rtype, r) != w.value {
			continue
		}
		if r.Priority != w.priority {
			return verdict{servedStale, fmt.Sprintf("serves priority %d, not %d", r.Priority, w.priority)}
		}
		// A nameserver answers a set of records with one TTL (RFC 2181), so
		// when the API holds several, any of theirs is right for all.
		ttl := int64(r.TTL)
		if w.ttl != 0 && !slices.ContainsFunc(listed, func(l servedWant) bool { return l.ttl == ttl }) {
			return verdict{servedStale, fmt.Sprintf("serves TTL %d, not %d", ttl, w.ttl)}
		}
		return verdict{status: servedLive}
	}
	if other := s.unlisted(listed); len(other) > 0 {
		return verdict{servedStale, "serves " + strings.Join(other, ", ")}
	}
	return verdict{servedMissing, "serves only the other values there"}
}

// unlisted is the values served that listed does not have.
func (s rrset) unlisted(listed []servedWant) []string {
	var out []string
	for _, r := range s.records {
		v := servedValue(s.rtype, r)
		if !slices.ContainsFunc(listed, func(l servedWant) bool { return l.value == v }) {
			out = append(out, servedText(s.rtype, r))
		}
	}
	return out
}

// texts is every value served.
func (s rrset) texts() []string {
	out := make([]string, 0, len(s.records))
	for _, r := range s.records {
		out = append(out, servedText(s.rtype, r))
	}
	return out
}

// readANAME is readAnswer for an ANAME, which no nameserver serves as such:
// it answers A and AAAA queries with the addresses the target has now. That
// it answers can be seen, but not that the target is the right one.
func readANAME(domain, fqdn string, ask func(rtype string) (*dnsquery.Answer, error)) rrset {
	var set rrset
	for _, rtype := range []string{"A", "AAAA"} {
		ans, err := ask(rtype)
		set = readAnswer(rtype, fqdn, domain, ans, err)
		if len(set.records) > 0 {
			break
		}
		if set.problem.status != servedMissing {
			return set
		}
	}
	if len(set.records) == 0 {
		set.problem.detail = "serves no address for it"
	}
	return set
}

// recordFQDN is the name a record at host is served under, in the ASCII
// form DNS carries.
func recordFQDN(host, domain string) (string, error) {
	h := normHost(host)
	if h == "" {
		return domain, nil
	}
	if !isASCII(h) {
		a, err := cmdutil.ASCIIHostname(h, "host")
		if err != nil {
			return "", err
		}
		h = a
	}
	return strings.ToLower(h) + "." + domain, nil
}

func isASCII(s string) bool {
	return !strings.ContainsFunc(s, func(r rune) bool { return r >= 0x80 })
}

// dnsError is a failure to find a domain's nameservers. Its hint replaces the
// generic one for a network failure, which is about reaching the API.
type dnsError struct{ msg, hint string }

func (e *dnsError) Error() string    { return e.msg }
func (e *dnsError) UserHint() string { return e.hint }

// nameservers finds the nameservers domain is delegated to, and whether they
// are name.com's: whether they serve the records the API holds at all.
func nameservers(ctx context.Context, out *output.Config, domain string) (servers []*dnsquery.Server, ours bool, err error) {
	servers, err = newDNSClient().Nameservers(ctx, domain)
	if errors.Is(err, dnsquery.ErrNotDelegated) {
		hint := fmt.Sprintf("a new registration can take a few minutes to appear; 'namecom domain get %s' shows the nameservers it has", domain)
		if out.Sandbox {
			hint = "domains registered in the sandbox do not exist in the public DNS"
		}
		return nil, false, &dnsError{domain + " is not delegated in the public DNS, so none of its records are served", hint}
	}
	if err != nil {
		return nil, false, &dnsError{fmt.Sprintf("could not find the nameservers of %s: %v", domain, err),
			"this asks DNS, not the API; check that this machine can look up names and send DNS queries (port 53)"}
	}
	return servers, dnsquery.RunBy(ctx, servers, domain, "name.com"), nil
}

// serverNames lists servers for a message.
func serverNames(servers []*dnsquery.Server) string {
	names := make([]string, len(servers))
	for i, s := range servers {
		names[i] = s.Name
	}
	return strings.Join(names, ", ")
}

// serverCount is "all 4 nameservers", "the nameserver".
func serverCount(n int) string {
	if n == 1 {
		return "the nameserver"
	}
	return "all " + strconv.Itoa(n) + " nameservers"
}
