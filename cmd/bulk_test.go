package cmd

import (
	"encoding/json"
	"slices"
	"strings"
	"testing"

	"github.com/patramsey/namecom-cli/cmd/cmdutil"
)

// writesOf is the lines of the requests that change something.
func writesOf(reqs []sent) []string {
	var w []string
	for _, r := range reqs {
		if !strings.HasPrefix(r.line, "GET ") {
			w = append(w, r.line)
		}
	}
	return w
}

func renewRoutes(extra map[string]reply) map[string]reply {
	routes := map[string]reply{}
	for name, price := range map[string]string{"a.com": "10.10", "b.com": "20.20", "c.com": "30.30"} {
		routes["GET /core/v1/domains/"+name] = reply{body: `{"domainName":"` + name + `","expireDate":"2027-05-01T00:00:00Z"}`}
		routes["GET /core/v1/domains/"+name+":getPricing"] = reply{body: `{"renewalPrice":` + price + `,"premium":false}`}
		routes["POST /core/v1/domains/"+name+":renew"] = reply{body: `{"domain":{"domainName":"` + name + `","expireDate":"2028-05-01T00:00:00Z"},"order":7,"totalPaid":` + price + `}`}
	}
	for k, v := range extra {
		routes[k] = v
	}
	return routes
}

const (
	renewA = "POST /core/v1/domains/a.com:renew"
	renewB = "POST /core/v1/domains/b.com:renew"
	renewC = "POST /core/v1/domains/c.com:renew"
)

func TestRenewSeveral(t *testing.T) {
	stdout, stderr, code, reqs := run383(t, renewRoutes(nil), "domain", "renew", "a.com", "b.com", "A.com", "c.com", "--yes")
	if code != 0 || !slices.Equal(writesOf(reqs), []string{renewA, renewB, renewC}) {
		t.Fatalf("exit %d, writes %v; stderr: %s", code, writesOf(reqs), stderr)
	}
	var doc struct {
		Success, Changed bool
		Message          string
		Data             []struct {
			Domain     string
			Changed    bool
			Order      int
			TotalPaid  float64
			ExpireDate string
		}
	}
	if err := json.Unmarshal([]byte(stdout), &doc); err != nil {
		t.Fatal(err)
	}
	if !doc.Success || !doc.Changed || len(doc.Data) != 3 || doc.Message != "Renewed 3 domains, total $60.60" {
		t.Errorf("document %s", stdout)
	}
	if d := doc.Data[1]; d.Domain != "b.com" || !d.Changed || d.Order != 7 || d.TotalPaid != 20.2 || d.ExpireDate != "2028-05-01T00:00:00Z" {
		t.Errorf("item %+v", d)
	}
}

// Whatever is wrong with any of the domains, or with the total, is found
// before the first is charged.
func TestRenewSeveralRefusesBeforeCharging(t *testing.T) {
	for _, tc := range []struct {
		name, flags string
		routes      map[string]reply
		code        int
		want        string
	}{
		{"no --yes", "", nil, 2, "confirmation_required"},
		{"total above the cap", "--yes --max-price 60.59", nil, 2, "renewing 3 domains costs $60.60, above --max-price $60.59"},
		{"not in the account", "--yes", map[string]reply{"GET /core/v1/domains/c.com": {status: 404, body: `{"message":"Not Found"}`}}, 4, `domain \"c.com\" not found`},
		{"no price", "--yes", map[string]reply{"GET /core/v1/domains/c.com:getPricing": {body: `{"premium":false}`}}, 1, "no renewal price was quoted for c.com"},
		{"pricing fails", "--yes", map[string]reply{"GET /core/v1/domains/c.com:getPricing": {status: 400, body: `{"message":"no"}`}}, 1, "fetching pricing for c.com"},
		{"premium", "--yes", map[string]reply{"GET /core/v1/domains/c.com:getPricing": {body: `{"renewalPrice":900,"premium":true}`}}, 2, "c.com for $900.00 — pass --accept-premium"},
		{"--price", "--yes --price 1", nil, 2, "--price is the price of one renewal"},
		{"shared key", "--yes --idempotency-key k", nil, 2, "--idempotency-key names one request"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			args := append([]string{"domain", "renew", "a.com", "b.com", "c.com"}, strings.Fields(tc.flags)...)
			_, stderr, code, reqs := run383(t, renewRoutes(tc.routes), args...)
			if code != tc.code || !strings.Contains(stderr, tc.want) {
				t.Errorf("exit %d, want %d with %q; stderr: %s", code, tc.code, tc.want, stderr)
			}
			if w := writesOf(reqs); len(w) != 0 {
				t.Errorf("sent %v", w)
			}
		})
	}
}

// The total equal to the cap is allowed, and a premium name is sent with the
// price that was shown.
func TestRenewSeveralAtTheCap(t *testing.T) {
	routes := renewRoutes(map[string]reply{"GET /core/v1/domains/b.com:getPricing": {body: `{"renewalPrice":20.20,"premium":true}`}})
	_, stderr, code, reqs := run383(t, routes, "domain", "renew", "a.com", "b.com", "c.com", "--yes", "--max-price", "60.60", "--accept-premium")
	if code != 0 || len(writesOf(reqs)) != 3 {
		t.Fatalf("exit %d: %s", code, stderr)
	}
	for _, r := range reqs {
		if r.line == renewA && !sameJSON(t, r.body, `{"years":1}`) || r.line == renewB && !sameJSON(t, r.body, `{"years":1,"purchasePrice":20.2}`) {
			t.Errorf("%s %s", r.line, r.body)
		}
	}
}

// After a failure, the command in the hint renews what is left and nothing
// twice.
func TestRenewSeveralStopsAtAFailure(t *testing.T) {
	for _, tc := range []struct {
		name      string
		routes    map[string]reply
		code      int
		writes    []string
		want, not string
	}{
		{"refused", map[string]reply{renewB: {status: 402, body: `{"message":"Insufficient funds"}`}}, 1, []string{renewA, renewB},
			"run 'namecom domain renew b.com c.com --years 2'", "may have been"},
		{"unknown", map[string]reply{renewB: {status: 500, body: `{"message":"Internal Error"}`}}, 6, []string{renewA, renewB},
			"b.com may have been renewed: check its expiry with 'namecom domain get b.com' before renewing it again; to renew the rest and none twice, run 'namecom domain renew c.com --years 2'", "re-run with"},
		{"unknown, the last", map[string]reply{renewC: {status: 500, body: `{"message":"Internal Error"}`}}, 6, []string{renewA, renewB, renewC},
			"c.com may have been renewed", "to renew the rest"},
		{"refused, the first", map[string]reply{renewA: {status: 402, body: `{"message":"Insufficient funds"}`}}, 1, []string{renewA},
			"renewed 0 of 3 domains", "to renew the rest"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			stdout, stderr, code, reqs := run383(t, renewRoutes(tc.routes), "domain", "renew", "a.com", "b.com", "c.com", "--years", "2", "--yes")
			if code != tc.code || !slices.Equal(writesOf(reqs), tc.writes) {
				t.Errorf("exit %d after %v, want %d after %v", code, writesOf(reqs), tc.code, tc.writes)
			}
			if !strings.Contains(stderr, tc.want) || strings.Contains(stderr, tc.not) {
				t.Errorf("want %q and not %q; stderr: %s", tc.want, tc.not, stderr)
			}
			if done := len(tc.writes) - 1; done > 0 != strings.Contains(stdout, `"domain": "a.com"`) {
				t.Errorf("stdout does not report what was renewed: %s", stdout)
			}
		})
	}
}

func TestRenewSeveralDryRun(t *testing.T) {
	args := []string{"domain", "renew", "a.com", "b.com", "--dry-run"}
	stdout, stderr, code, reqs := run383(t, renewRoutes(nil), args...)
	var doc struct {
		DryRun bool
		Quote  struct{ Total, Balance float64 }
		Data   []struct{ Quote struct{ Total float64 } }
	}
	if err := json.Unmarshal([]byte(stdout), &doc); err != nil {
		t.Fatal(err)
	}
	if code != 0 || len(writesOf(reqs)) != 0 || !doc.DryRun || doc.Quote.Total != 30.3 || doc.Quote.Balance != 100 ||
		len(doc.Data) != 2 || doc.Data[1].Quote.Total != 20.2 {
		t.Errorf("exit %d, writes %v, stdout %s, stderr %s", code, writesOf(reqs), stdout, stderr)
	}
	_, stderr, _, _ = run383(t, renewRoutes(nil), append(args, "-o", "table", "--max-price", "30")...)
	for _, want := range []string{"Would charge in total: $30.30", "balance $100.00", "above --max-price $30.00; without --dry-run this would be refused"} {
		if !strings.Contains(stderr, want) {
			t.Errorf("stderr lacks %q: %s", want, stderr)
		}
	}
}

// max_price is per purchase, so it is checked for each renewal, all of them
// before the first is sent.
func TestRenewSeveralUnderMaxPrice(t *testing.T) {
	for limit, ok := range map[string]bool{"max_price: 31": true, "max_price: 25": false} {
		_, stderr, code, lines := runLimited(t, limit, renewRoutes(nil), "domain", "renew", "a.com", "b.com", "c.com", "--yes")
		var reqs []sent
		for _, l := range lines {
			reqs = append(reqs, sent{line: l})
		}
		if ok != (code == 0) || ok != (len(writesOf(reqs)) == 3) || !ok && (len(writesOf(reqs)) != 0 || !strings.Contains(stderr, "profile_limit")) {
			t.Errorf("%s: exit %d, writes %v: %s", limit, code, writesOf(reqs), stderr)
		}
	}
}

func TestRenewSeveralPrompt(t *testing.T) {
	var asked string
	defer cmdutil.StubConfirm(func(p string) bool { asked = p; return false })()
	_, _, code, reqs := run383(t, renewRoutes(nil), "domain", "renew", "a.com", "b.com")
	want := "Renew these 2 domains for 1 year each, $30.30 in total?\n  a.com  $10.10, until 2028-05-01\n  b.com  $20.20, until 2028-05-01"
	if code != 1 || len(writesOf(reqs)) != 0 || asked != want {
		t.Errorf("exit %d, writes %v, asked:\n%s", code, writesOf(reqs), asked)
	}
}

func nsRoutes(extra map[string]reply) map[string]reply {
	routes := map[string]reply{
		"GET /core/v1/domains/a.com": {body: `{"domainName":"a.com","nameservers":["ns1.old.com","ns2.old.com"]}`},
		"GET /core/v1/domains/b.com": {body: `{"domainName":"b.com","nameservers":["NS2.new.com.","ns1.new.com"]}`},
		"GET /core/v1/domains/c.com": {body: `{"domainName":"c.com","nameservers":["ns1.old.com"]}`},
	}
	for k, v := range extra {
		routes[k] = v
	}
	return routes
}

func TestSetNSSeveral(t *testing.T) {
	const setA, setC = "POST /core/v1/domains/a.com:setNameservers", "POST /core/v1/domains/c.com:setNameservers"
	missing := map[string]reply{"GET /core/v1/domains/ns3.new.com": {status: 404, body: `{"message":"Not Found"}`}}
	for _, tc := range []struct {
		name, args string
		routes     map[string]reply
		code       int
		writes     []string
		want       string // in stdout or stderr
	}{
		{"skips one already there", "a.com b.com c.com --ns ns1.new.com,ns2.new.com --yes", nil, 0, []string{setA, setC}, "b.com already uses"},
		{"all there", "b.com b.com --ns ns1.new.com,ns2.new.com --yes", nil, 0, nil, `"changed": false`},
		{"dry run", "a.com c.com --ns ns1.new.com,ns2.new.com --dry-run", nil, 0, nil, `"dryRun": true`},
		{"unconfirmed", "a.com c.com --ns ns1.new.com,ns2.new.com", nil, 2, nil, "confirmation_required"},
		{"stops", "a.com c.com --ns ns1.new.com,ns2.new.com --yes", map[string]reply{setC: {status: 400, body: `{"message":"bad"}`}}, 1, []string{setA, setC}, "stopped after changing 1 of 2"},
		{"a nameserver outside --ns", "a.com ns3.new.com --ns ns1.new.com --yes", missing, 4, nil, "ns3.new.com"},
		{"shared key", "a.com c.com --ns ns1.new.com --yes --idempotency-key k", nil, 2, nil, "names one request"},
		{"no --ns, domains", "a.com c.com", nil, 2, nil, `required flag(s) \"ns\" not set`},
		{"no --ns, nameservers", "a.com ns1.new.com ns2.new.com", nil, 2, nil, "set-ns a.com --ns ns1.new.com,ns2.new.com"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			stdout, stderr, code, reqs := run383(t, nsRoutes(tc.routes), append([]string{"domain", "set-ns"}, strings.Fields(tc.args)...)...)
			if code != tc.code || !slices.Equal(writesOf(reqs), tc.writes) || !strings.Contains(stdout+stderr, tc.want) {
				t.Errorf("exit %d, writes %v, want %d, %v and %q\n%s%s", code, writesOf(reqs), tc.code, tc.writes, tc.want, stdout, stderr)
			}
		})
	}
}

func TestURLByHost(t *testing.T) {
	const list = "GET /core/v1/urlforwarding/example.com"
	forwards := map[string]reply{
		list: {body: `{"urlForwarding":[
			{"id":7,"domainName":"example.com","host":"www","forwardsTo":"https://old.example","type":"redirect"},
			{"id":8,"domainName":"example.com","host":"@","forwardsTo":"https://apex.example","type":"redirect"}]}`},
		"PATCH /core/v1/urlforwarding/example.com/7":  {body: `{"id":7,"domainName":"example.com","host":"www","forwardsTo":"https://new.example","type":"redirect"}`},
		"DELETE /core/v1/urlforwarding/example.com/7": {body: `{}`},
		"DELETE /core/v1/urlforwarding/example.com/8": {body: `{}`},
	}
	twoApex := map[string]reply{list: {body: `{"urlForwarding":[
		{"id":8,"host":"@","forwardsTo":"https://a.example","type":"redirect"},{"id":9,"host":"","forwardsTo":"https://b.example","type":"redirect"}]}`}}
	for _, tc := range []struct {
		args   string
		routes map[string]reply
		code   int
		writes []string
		want   string
	}{
		{"update example.com --host www --to https://new.example", forwards, 0, []string{"PATCH /core/v1/urlforwarding/example.com/7"}, "https://new.example"},
		{"update example.com --host WWW.example.com --to https://old.example", forwards, 0, nil, `"changed": false`},
		{"update example.com --host api --to https://new.example", forwards, 4, nil, "no URL forwarding on api.example.com"},
		{"update example.com 7 --host www --to https://new.example", forwards, 2, nil, "cannot be moved to another host"},
		{"update example.com --to https://new.example", forwards, 2, nil, "or --host to pick the forwarding"},
		{"update example.com --host www", forwards, 2, nil, "nothing to update"},
		{"delete example.com --host www --yes", forwards, 0, []string{"DELETE /core/v1/urlforwarding/example.com/7"}, "Deleted URL forwarding 7"},
		{"delete example.com --host @ --yes", forwards, 0, []string{"DELETE /core/v1/urlforwarding/example.com/8"}, "Deleted URL forwarding 8"},
		{"delete example.com --host www", forwards, 2, nil, "confirmation_required"},
		{"delete example.com --host www --dry-run", forwards, 0, nil, "/core/v1/urlforwarding/example.com/7"},
		{"delete example.com --host api --yes", forwards, 4, nil, "no URL forwarding on api.example.com"},
		{"delete example.com --host api --yes --if-exists", forwards, 0, nil, "There is no URL forwarding on api.example.com: nothing to delete"},
		{"delete example.com --host= --yes", forwards, 2, nil, "usage"},
		{"delete example.com 7 --host www --yes", forwards, 2, nil, "cannot be combined"},
		{"delete example.com --host @ --yes", twoApex, 2, nil, "2 URL forwardings on example.com; nothing was changed"},
		{"delete example.com --yes", forwards, 2, nil, "or --host to pick the forwarding"},
	} {
		t.Run(tc.args, func(t *testing.T) {
			stdout, stderr, code, reqs := run383(t, tc.routes, append([]string{"url"}, strings.Fields(tc.args)...)...)
			if code != tc.code || !slices.Equal(writesOf(reqs), tc.writes) || !strings.Contains(stdout+stderr, tc.want) {
				t.Errorf("exit %d, writes %v, want %d, %v and %q\n%s%s", code, writesOf(reqs), tc.code, tc.writes, tc.want, stdout, stderr)
			}
			if reads := len(reqs) - len(writesOf(reqs)); reads > 1 {
				t.Errorf("%d reads, want at most one", reads)
			}
		})
	}
}
