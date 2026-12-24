package cmd

import (
	"slices"
	"strings"
	"testing"
)

// name.com assigns its own nameservers in place of its aliases: a domain set
// to ns1.name.com comes back on ns1vwx.name.com. set-ns reported the aliases,
// and a second run did not see that they were already in place.
func TestSetNSAliases(t *testing.T) {
	domain := func(name, ns string) reply {
		return reply{body: `{"domainName":"` + name + `","nameservers":["` + strings.ReplaceAll(ns, ",", `","`) + `"]}`}
	}
	const (
		getA, getB = "GET /core/v1/domains/a.com", "GET /core/v1/domains/b.com"
		setA, setB = "POST /core/v1/domains/a.com:setNameservers", "POST /core/v1/domains/b.com:setNameservers"
		aliases    = " --ns ns1.name.com,ns2.name.com --yes"
	)
	old, abc, xyz := "ns1.old.com,ns2.old.com", "ns1abc.name.com,ns2def.name.com", "ns1xyz.name.com,ns2uvw.name.com"
	for _, tc := range []struct {
		name, args string
		a, b       string // nameservers before
		setsB      string // nameservers b.com is assigned; a.com gets abc
		writes     []string
		want       string
	}{
		{"one", "a.com" + aliases, old, old, abc, []string{setA}, "Set nameservers for a.com: ns1abc.name.com, ns2def.name.com (assigned for ns1.name.com, ns2.name.com)"},
		{"one, dry run, in place", "a.com --dry-run" + aliases, abc, old, abc, nil, "a.com already uses ns1abc.name.com, ns2def.name.com; nothing to change"},
		{"several", "a.com b.com" + aliases, old, old, abc, []string{setA, setB}, "Set nameservers for 2 domains: ns1abc.name.com, ns2def.name.com (assigned for"},
		{"several, assigned different ones", "a.com b.com" + aliases, old, old, xyz, []string{setA, setB}, `Set nameservers for 2 domains: ns1.name.com, ns2.name.com"`},
		{"several, in place", "a.com b.com" + aliases, abc, xyz, abc, nil, `"changed": false`},
		{"one of two in place", "a.com b.com" + aliases, "NS2def.name.com.,ns1abc.name.com", old, xyz, []string{setB}, "a.com already uses ns2def.name.com, ns1abc.name.com"},
		{"other numbers", "a.com b.com" + aliases, "ns3abc.name.com,ns4def.name.com", abc, abc, []string{setA}, "b.com already uses"},
		{"more than asked for", "a.com b.com" + aliases, abc + ",ns3ghi.name.com", abc, abc, []string{setA}, "b.com already uses"},
		{"one alias, two of its number", "a.com b.com" + aliases, "ns1abc.name.com,ns1xyz.name.com", abc, abc, []string{setA}, "b.com already uses"},
		{"a lookalike", "a.com b.com" + aliases, "ns1abc.name.com.evil.com,ns2def.name.com", abc, abc, []string{setA}, "b.com already uses"},
		{"alias and assigned name", "a.com b.com --ns ns2.name.com,ns1abc.name.com --yes", abc, xyz, abc, []string{setB}, "a.com already uses"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			routes := map[string]reply{
				getA: domain("a.com", tc.a), getB: domain("b.com", tc.b),
				setA: domain("a.com", abc), setB: domain("b.com", tc.setsB),
			}
			stdout, stderr, code, reqs := run383(t, routes, append([]string{"domain", "set-ns"}, strings.Fields(tc.args)...)...)
			if code != 0 || !slices.Equal(writesOf(reqs), tc.writes) || !strings.Contains(stdout, tc.want) {
				t.Errorf("exit %d, writes %v, want %v and %q\n%s%s", code, writesOf(reqs), tc.writes, tc.want, stdout, stderr)
			}
		})
	}
}
