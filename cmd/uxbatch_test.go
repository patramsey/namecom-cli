package cmd

import (
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"
)

// The API ignores a sort key it does not know, case included, and answers in
// its default order.
func TestDomainListSortKey(t *testing.T) {
	for _, tc := range []struct {
		key, sent string
		warns     bool
	}{
		{"expiredate", "sort=expireDate", false},
		{"domainName", "sort=domainName", false},
		{"bogus", "sort=bogus", true},
	} {
		_, stderr, code, reqs := run383(t, nil, "domain", "list", "--sort", tc.key)
		if code != 0 || len(reqs) != 1 || !strings.Contains(reqs[0].line, tc.sent) {
			t.Errorf("%s: exit %d, sent %v, want %s", tc.key, code, reqs, tc.sent)
		}
		if got := strings.Contains(stderr, "--sort bogus is probably ignored"); got != tc.warns {
			t.Errorf("%s: warned %t, want %t: %s", tc.key, got, tc.warns, stderr)
		}
	}
}

// Expiry days count forward and creation days back. "before" is sent a day
// later, since the API's end is exclusive.
func TestRelativeDatesAreSent(t *testing.T) {
	for _, tc := range []struct {
		args, param string
		days        int
	}{
		{"domain list --expiring-before 30d", "expireDateEnd=", 31},
		{"domain list --expiring-after -7d", "expireDateStart=", -7},
		{"domain list --created-after 30d", "createDateStart=", -30},
		{"domain list --created-before 0d", "createDateEnd=", 1},
		{"order list --since 7d", "createDateStart=", -7},
		{"order list --until 7d", "createDateEnd=", -6},
	} {
		day := func() string { return time.Now().UTC().AddDate(0, 0, tc.days).Format("2006-01-02") }
		want := []string{day()}
		_, stderr, code, reqs := run383(t, nil, strings.Fields(tc.args)...)
		want = append(want, day()) // the test may run across midnight
		if code != 0 || len(reqs) != 1 {
			t.Errorf("%s: exit %d, %d requests: %s", tc.args, code, len(reqs), stderr)
			continue
		}
		if !slices.ContainsFunc(want, func(d string) bool { return strings.Contains(reqs[0].line, tc.param+d) }) {
			t.Errorf("%s: sent %s, want %s%s", tc.args, reqs[0].line, tc.param, want[0])
		}
	}
	_, stderr, code, reqs := run383(t, nil, "domain", "list", "--expiring-after", "30d", "--expiring-before", "10d")
	if code != 2 || len(reqs) != 0 || !strings.Contains(stderr, "no date can match both") {
		t.Errorf("backwards range: exit %d after %d requests: %s", code, len(reqs), stderr)
	}
}

// A group run bare prints its help without credentials.
func TestBareGroupNeedsNoLogin(t *testing.T) {
	t.Setenv("NAMECOM_TOKEN", "")
	t.Setenv("NAMECOM_USERNAME", "")
	t.Setenv("NAMECOM_CONFIG", filepath.Join(t.TempDir(), "none.yaml"))
	for _, args := range [][]string{{"dns"}, {"domain"}, {"domain", "contacts"}, {"order"}} {
		resetFlags(t, args)
		stdout, stderr, code := runContract(t, args...)
		if code != 0 || !strings.Contains(stdout, "Usage:") {
			t.Errorf("%v: exit %d, want its help; stderr: %s", args, code, stderr)
		}
	}
	args := []string{"dns", "list", "example.com"}
	resetFlags(t, args)
	if _, _, code := runContract(t, args...); code != 3 {
		t.Errorf("%v: exit %d, want 3", args, code)
	}
}

// The default page of domains is large in JSON, mostly contacts, so its
// warning says how to ask for less — unless that was done.
func TestDomainListSuggestsFields(t *testing.T) {
	page := map[string]reply{"GET /core/v1/domains": {body: `{"domains":[{"domainName":"a.com"}],"totalCount":2,"from":1,"to":1,"nextPage":2,"lastPage":2}`}}
	const hint = "--fields domainName,expireDate for less output"
	for args, want := range map[string]bool{
		"domain list":                       true,
		"domain list -o yaml":               true,
		"domain list --fields domainName":   false,
		"domain list --jq .data[].locked":   false,
		"domain list -o table":              false,
		"domain list --page 1 --limit 1000": false,
	} {
		_, stderr, _, _ := run383(t, page, strings.Fields(args)...)
		if strings.Contains(stderr, hint) != want {
			t.Errorf("%s: hint wanted %t; stderr: %s", args, want, stderr)
		}
	}
}

func TestPastedDomainIsAnsweredWithTheName(t *testing.T) {
	for in, want := range map[string]string{
		"https://example.com/":            "pass example.com",
		"http://Example.com:8080/a?b=c#d": "pass example.com",
		"example.com.":                    "pass example.com",
		"example.com/path":                "pass example.com",
		"https://":                        "",
		"a?x=1.com":                       "",
		"user@example.com":                "",
		"exa mple.com":                    "",
	} {
		_, stderr, code, reqs := run383(t, nil, "domain", "get", in)
		if code != 2 || len(reqs) != 0 {
			t.Errorf("%s: exit %d after %d requests, want 2 after none", in, code, len(reqs))
		}
		if want == "" && strings.Contains(stderr, `"pass `) || !strings.Contains(stderr, want) {
			t.Errorf("%s: want hint %q; stderr: %s", in, want, stderr)
		}
	}
}

func TestRootHelpPointsAgentsToTheGuide(t *testing.T) {
	stdout, _, code := runContract(t, "--help")
	guide, flags := strings.Index(stdout, "namecom help agents"), strings.Index(stdout, "Exit codes:")
	if code != 0 || guide < 0 || guide > flags {
		t.Errorf("exit %d: the guide is at %d, exit codes at %d", code, guide, flags)
	}
}
