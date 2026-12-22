package cmd

import (
	"runtime"
	"strings"
	"testing"

	"github.com/patramsey/namecom-cli/cmd/dns"
	"github.com/patramsey/namecom-cli/internal/dnsquery/dnstest"
)

// stubTerminal makes stdout count as a terminal of this many rows, and the
// pager a command that marks what goes through it.
func stubTerminal(t *testing.T, rows int) {
	t.Helper()
	if runtime.GOOS == "windows" {
		t.Skip("the stub pager is a sh command")
	}
	prev := stdoutSize
	stdoutSize = func() (int, int) { return 80, rows }
	t.Cleanup(func() { stdoutSize = prev })
	t.Setenv("TERM", "xterm")
	t.Setenv("NAMECOM_PAGER", "sed 's/^/P>/'")
}

var pagerRoutes = map[string]reply{
	"GET /core/v1/domains/example.com/records": {body: spinDNSList},
	"GET /core/v1/domains":                     {body: `{"totalCount":1,"domains":[{"domainName":"example.com"}]}`},
}

func TestPager_WhichOutputIsPaged(t *testing.T) {
	list := []string{"dns", "list", "example.com"}
	for _, tc := range []struct {
		name  string
		args  []string
		rows  int
		paged bool
	}{
		{name: "a long list", args: append(list, "-o", "table"), rows: 4, paged: true},
		{name: "a list that fits", args: append(list, "-o", "table"), rows: 100},
		{name: "stdout not a terminal", args: append(list, "-o", "table"), rows: 0},
		{name: "--no-pager", args: append(list, "-o", "table", "--no-pager"), rows: 4},
		{name: "-q", args: append(list, "-o", "table", "-q"), rows: 1},
		{name: "json", args: append(list, "-o", "json"), rows: 4},
		{name: "yaml", args: append(list, "-o", "yaml"), rows: 4},
		{name: "tsv", args: append(list, "-o", "tsv"), rows: 1},
		{name: "--jq", args: append(list, "--jq", ".data[].id"), rows: 1},
		{name: "a --fields table", args: append(list, "-o", "table", "--fields", "id,answer"), rows: 3, paged: true},
		{name: "not a list", args: []string{"domain", "get", "example.com", "-o", "table"}, rows: 1},
		{name: "domain check, which can ask", args: []string{"domain", "check", "example.com", "-o", "table"}, rows: 1},
	} {
		t.Run(tc.name, func(t *testing.T) {
			stubTerminal(t, tc.rows)
			stdout, _, _ := runFormatting(t, pagerRoutes, tc.args...)
			if got := strings.Contains(stdout, "P>"); got != tc.paged {
				t.Errorf("paged = %v, want %v:\n%s", got, tc.paged, stdout)
			}
		})
	}
}

// The table is the same with a pager as without, the footer stays on stderr,
// and the exit code is the command's.
func TestPager_SameOutput(t *testing.T) {
	stubTerminal(t, 4)
	args := []string{"dns", "list", "example.com", "-o", "table"}
	plain, plainErr, _ := runFormatting(t, pagerRoutes, append(args, "--no-pager")...)
	paged, pagedErr, code := runFormatting(t, pagerRoutes, args...)
	if got := strings.ReplaceAll("\n"+paged, "\nP>", "\n")[1:]; got != plain {
		t.Errorf("paged:\n%s\nplain:\n%s", got, plain)
	}
	// After the --base-url warning, which names each run's own stub.
	_, plainErr, _ = strings.Cut(plainErr, "\n")
	_, pagedErr, _ = strings.Cut(pagedErr, "\n")
	if pagedErr != plainErr || !strings.Contains(plainErr, "2 records") || code != 0 {
		t.Errorf("stderr %q, want %q; exit %d", pagedErr, plainErr, code)
	}

	t.Setenv("NAMECOM_PAGER", "exit 9")
	if _, _, code := runFormatting(t, pagerRoutes, args...); code != 0 {
		t.Errorf("the pager's exit code became the command's: %d", code)
	}
	t.Setenv("NAMECOM_PAGER", "namecom-no-such-pager 2>/dev/null")
	if stdout, _, _ := runFormatting(t, pagerRoutes, args...); stdout != plain {
		t.Errorf("a pager that is not there lost output:\n%s", stdout)
	}
}

// After the command, what run prints goes to the real stderr, not to a
// buffer nobody will print.
func TestPager_ErrorsAfterwards(t *testing.T) {
	stubTerminal(t, 3)
	n := dnstest.New(t)
	n.Delegate("example.com", "ns1.name.com")
	defer dns.StubDNS(n.Client())()
	stdout, stderr, code := runFormatting(t, pagerRoutes, "dns", "check", "example.com", "-o", "table", "--exit-status")
	if code != 1 || !strings.Contains(stdout, "P>") || !strings.Contains(stderr, "2 of 2 records not served as listed") {
		t.Errorf("exit %d, stdout:\n%s\nstderr:\n%s", code, stdout, stderr)
	}
	if paging.buf != nil {
		t.Error("the buffer outlived the command")
	}
}

// The two new failures in the JSON envelope, with their exit codes.
func TestDNSServed_ErrorTypes(t *testing.T) {
	n := dnstest.New(t)
	n.Delegate("example.com", "ns1.name.com")
	defer dns.StubDNS(n.Client())()

	_, stderr, code := runFormatting(t, pagerRoutes, "dns", "check", "example.com", "-o", "json", "--exit-status")
	if code != 1 || !strings.Contains(stderr, `"type": "not_served"`) {
		t.Errorf("dns check: exit %d, stderr %s", code, stderr)
	}

	routes := map[string]reply{"POST /core/v1/domains/example.com/records": {body: spinDNSRecord}}
	stdout, stderr, code := runFormatting(t, routes, "dns", "create", "example.com", "--type", "A", "--host", "www",
		"--answer", "192.0.2.1", "--wait", "--wait-timeout", "50ms", "-o", "json")
	if code != 7 || !strings.Contains(stderr, `"type": "wait_incomplete"`) || !strings.Contains(stderr, `"waiting": [`) {
		t.Errorf("dns create --wait: exit %d, stderr %s", code, stderr)
	}
	if strings.Contains(stderr, "idempotencyKey") || !strings.Contains(stdout, `"id": 42`) {
		t.Errorf("stdout %s\nstderr %s", stdout, stderr)
	}

	_, stderr, code = runFormatting(t, routes, "dns", "create", "example.com", "--type", "A", "--answer", "192.0.2.1", "--wait-timeout", "1m")
	if code != 2 || !strings.Contains(stderr, "needs --wait") {
		t.Errorf("--wait-timeout alone: exit %d, stderr %s", code, stderr)
	}
}
