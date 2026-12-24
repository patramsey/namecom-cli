package cmd

import (
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/spf13/cobra"
)

// apexReply is what the API answers for a name under example.com: example.com.
var apexReply = map[string]reply{
	"GET /core/v1/domains/www.example.com": {body: `{"domainName":"example.com"}`},
}

// Commands whose <domain> need not be in the account, or, for undo and
// history, that look it up in the local journal.
var anyDomainCommands = map[string]bool{
	"dns history": true, "dns undo": true, "open": true,
	"domain check": true, "domain claims": true, "domain register": true,
	"transfer create": true, "transfer internal-in": true, "transfer get": true,
	"transfer cancel": true, "transfer eligibility": true,
}

// The API takes www.example.com for example.com, so every command on a domain
// in the account refuses one, having sent only the read that says so. A new
// command with a <domain> must do the same or be listed above.
func TestSubdomainIsRefused(t *testing.T) {
	dir := t.TempDir()
	zone := filepath.Join(dir, "z.zone")
	contacts := filepath.Join(dir, "c.json")
	for f, s := range map[string]string{zone: "www 300 IN A 192.0.2.1\n", contacts: `{"registrant":{"firstName":"A"}}`} {
		if err := os.WriteFile(f, []byte(s), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	flags := map[string][]string{
		"dns create":          {"--type", "A", "--answer", "192.0.2.1"},
		"dns update":          {"--answer", "192.0.2.1"},
		"dns import":          {"--file", zone},
		"dns sync":            {"--file", zone, "--prune"},
		"dnssec create":       {"--key-tag", "1", "--algorithm", "13", "--digest-type", "2", "--digest", strings.Repeat("ab", 32)},
		"domain contacts set": {"--contacts-file", contacts},
		"domain set-ns":       {"--ns", "ns1.example.net,ns2.example.net"},
		"domain update":       {"--autorenew"},
		"email create":        {"--to", "a@example.net"},
		"email update":        {"--to", "a@example.net"},
		"url create":          {"--to", "https://example.net"},
		"url update":          {"--to", "https://example.net"},
		"vanity-ns create":    {"--hostname", "ns1", "--ips", "192.0.2.1"},
		"vanity-ns update":    {"--ips", "192.0.2.1"},
	}
	values := strings.NewReplacer("<domain>", "www.example.com", "<on|off>", "on", "<id>", "1",
		"<mailbox>", "info", "<hostname>", "ns1", "<digest>", strings.Repeat("ab", 32))

	n := 0
	var walk func(c *cobra.Command)
	walk = func(c *cobra.Command) {
		for _, sub := range c.Commands() {
			walk(sub)
		}
		path := strings.TrimPrefix(c.CommandPath(), "namecom ")
		if !c.Runnable() || !strings.Contains(c.Use, "<domain>") || anyDomainCommands[path] {
			return
		}
		n++
		args := strings.Fields(path)
		for _, f := range strings.Fields(c.Use)[1:] {
			if strings.HasPrefix(f, "<") {
				args = append(args, values.Replace(f))
			} else if strings.HasPrefix(f, "[<id>") {
				args = append(args, "1")
			}
		}
		args = append(args, flags[path]...)
		for _, mode := range []string{"--yes", "--dry-run"} {
			t.Run(path+" "+mode, func(t *testing.T) {
				_, stderr, code, reqs := run383(t, apexReply, append(args, mode)...)
				if code != 2 || !strings.Contains(stderr, "it is a name under example.com") {
					t.Errorf("exit %d, want 2 naming example.com; stderr:\n%s", code, stderr)
				}
				if len(reqs) != 1 || !strings.HasPrefix(reqs[0].line, http.MethodGet) {
					t.Errorf("sent %v, want one read", reqs)
				}
			})
		}
	}
	walk(rootCmd)
	if n < 30 {
		t.Errorf("checked %d commands; the walk is missing some", n)
	}
}

func TestSubdomainHint(t *testing.T) {
	for _, tc := range []struct{ args, want string }{
		{"dns create www.example.com --type A --answer 192.0.2.1", `"hint": "pass example.com --host www"`},
		{"dns create www.example.com --host api --type A --answer 192.0.2.1", `"hint": "pass example.com"`},
		{"dns list WWW.example.com", `"hint": "pass example.com --host www"`},
		{"domain renew www.example.com --yes", `"hint": "pass example.com; what you change there applies to the whole domain"`},
		{"domain lock on example.net www.example.com --yes", "www.example.com is not a domain in your account"},
	} {
		_, stderr, code, _ := run383(t, apexReply, strings.Fields(tc.args)...)
		if code != 2 || !strings.Contains(stderr, tc.want) {
			t.Errorf("%s: exit %d, want 2 and %s:\n%s", tc.args, code, tc.want, stderr)
		}
	}
}

// A name is refused only when the API says it is a different domain, and an
// ordinary name costs no request to check.
func TestSubdomainCheckLetsDomainsThrough(t *testing.T) {
	const get, list = "GET /core/v1/domains/", "/records"
	for _, tc := range []struct {
		name  string
		reply *reply
		code  int
		reqs  int
	}{
		{"example.com", nil, 0, 1},
		{"example.co.uk", nil, 0, 1},
		{"example.uk.com", nil, 0, 1},
		{"xn--bcher-kva.com", nil, 0, 1},
		// Registered under a suffix the list does not know.
		{"shop.newsuffix.com", &reply{body: `{"domainName":"shop.newsuffix.com"}`}, 0, 2},
		// Not in the account: the command reports that itself.
		{"www.example.org", &reply{status: 404, body: `{"message":"Not Found"}`}, 0, 2},
		// The check could not be made, so nothing else is sent.
		{"www.example.com", &reply{status: 403, body: `{"message":"Permission Denied"}`}, 3, 1},
	} {
		routes := map[string]reply{get + tc.name + list: {body: `{"records":[]}`}}
		if tc.reply != nil {
			routes[get+tc.name] = *tc.reply
		}
		_, stderr, code, reqs := run383(t, routes, "dns", "list", tc.name)
		if code != tc.code || len(reqs) != tc.reqs {
			t.Errorf("%s: exit %d after %d requests, want %d after %d; stderr:\n%s", tc.name, code, len(reqs), tc.code, tc.reqs, stderr)
		}
	}
}
