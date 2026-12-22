package cmd

import (
	"strings"
	"testing"
)

// Each mistake is answered with what was meant, before anything is sent
// (#397). `domain unlock` used to be offered `domain lock`, its opposite.
func TestSuggestionsForLikelyGuesses(t *testing.T) {
	for _, tc := range []struct {
		args      string
		want, not string
	}{
		{"domain unlock example.com", "did you mean 'namecom domain lock off'?", "'namecom domain lock'"},
		{"domain info example.com", "'namecom domain get'", ""},
		{"dns get example.com 1", "'namecom dns list'", ""},
		{"domain lock example.com", "on or off is required", "domain is required"},
		{"domain autorenew example.com", "namecom domain autorenew off example.com", "domain is required"},
		{"domain privacy example.com", "on or off is required", "domain is required"},
		{"domain lock on", "domain is required", "on or off is required"},
		{"dns create example.com --type A --value 192.0.2.1", "did you mean --answer?", ""},
		{"dns create example.com --type A --content 192.0.2.1", "did you mean --answer?", ""},
		{"dns create example.com --name www", "did you mean --host?", ""},
		{"domain get example.com --json", "did you mean -o json?", ""},
	} {
		t.Run(tc.args, func(t *testing.T) {
			_, stderr, code, reqs := run383(t, nil, strings.Fields(tc.args)...)
			if code != 2 || len(reqs) != 0 {
				t.Errorf("exit %d after %d requests, want 2 after none", code, len(reqs))
			}
			if !strings.Contains(stderr, tc.want) {
				t.Errorf("stderr lacks %q:\n%s", tc.want, stderr)
			}
			if tc.not != "" && strings.Contains(stderr, tc.not) {
				t.Errorf("stderr has %q:\n%s", tc.not, stderr)
			}
		})
	}
}

// A JSON list cut short without --page or --limit warns on stderr, --jq
// included, since nextPage comes after data or is filtered out. A page that
// was asked for does not, so a script walking pages sees an empty stderr.
func TestJSONListWarnsWhenCutShort(t *testing.T) {
	const more = "--page 2 for more"
	page := map[string]reply{"GET /core/v1/domains": {body: `{"domains":[{"domainName":"a.com"}],"totalCount":2,"from":1,"to":1,"nextPage":2,"lastPage":2}`}}
	records := map[string]reply{"GET /core/v1/domains/a.com/records": {body: `{"records":[{"id":1,"domainName":"a.com","type":"A","answer":"192.0.2.1"}],"totalCount":2,"from":1,"to":1,"nextPage":2,"lastPage":2}`}}
	last := map[string]reply{"GET /core/v1/domains": {body: `{"domains":[{"domainName":"a.com"}],"totalCount":1,"from":1,"to":1}`}}
	for _, tc := range []struct {
		args   string
		routes map[string]reply
		warns  bool
	}{
		{"domain list -o json", page, true},
		{"domain list -o yaml", page, true},
		{"dns list a.com -o yaml", records, true},
		{"dns list a.com -o json --type A", records, true},
		{"domain list --jq .data[].domainName", page, true},
		{"domain list -o json --fields domainName", page, true},
		{"domain list -o json --limit 1", page, false},
		{"domain list -o json --page 1", page, false},
		{"domain list -o json", last, false},
	} {
		t.Run(tc.args, func(t *testing.T) {
			stdout, stderr, code, _ := run383(t, tc.routes, strings.Fields(tc.args)...)
			if code != 0 || !strings.Contains(stdout, "a.com") {
				t.Fatalf("exit %d, stdout %q", code, stdout)
			}
			if got := strings.Contains(stderr, more); got != tc.warns {
				t.Errorf("warned = %v, want %v; stderr:\n%s", got, tc.warns, stderr)
			}
			if tc.warns && strings.Contains(stdout, more) {
				t.Errorf("the note is on stdout:\n%s", stdout)
			}
		})
	}
}
