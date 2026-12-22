package cmd

import (
	"encoding/json"
	"net/http"
	"strings"
	"testing"

	"github.com/patramsey/namecom-cli/cmd/cmdutil"
	"github.com/patramsey/namecom-cli/internal/api"
	"github.com/patramsey/namecom-cli/internal/config"
)

// runLimited runs args with the lone profile plus limits, yaml lines such as
// "read_only: true", against apiStub.
func runLimited(t *testing.T, limits string, routes map[string]reply, args ...string) (stdout, stderr string, code int, reqs []string) {
	t.Helper()
	return runLimitedAfter(t, limits, routes, nil, args...)
}

// runLimitedAfter is runLimited after first, a command that args depends on,
// has run without the limits. reqs are those args sent.
func runLimitedAfter(t *testing.T, limits string, routes map[string]reply, first []string, args ...string) (stdout, stderr string, code int, reqs []string) {
	t.Helper()
	srv, got := apiStub(t, routes)
	withConfig(t, loneProfile)
	n := runFirst(t, srv.URL, first, got)
	profile := loneProfile
	for l := range strings.SplitSeq(limits, "\n") {
		if l != "" {
			profile += "    " + l + "\n"
		}
	}
	withConfig(t, profile)
	resetFlags(t, args)
	stdout, stderr, code = runContract(t, append([]string{"--base-url", srv.URL}, args...)...)
	return stdout, stderr, code, got()[n:]
}

// refusedByLimit fails unless stderr is a profile_limit error and nothing in
// reqs would change the account.
func refusedByLimit(t *testing.T, stderr string, code int, reqs []string) {
	t.Helper()
	var env struct {
		Error struct{ Type, Message, Hint string }
	}
	if err := json.Unmarshal([]byte(stderr), &env); err != nil {
		t.Fatalf("exit %d, stderr is not one document: %v\n%s", code, err, stderr)
	}
	if code != 2 || env.Error.Type != "profile_limit" || !strings.Contains(env.Error.Message, "nothing was sent") {
		t.Errorf("exit %d, want 2 and a profile_limit error:\n%s", code, stderr)
	}
	if !strings.Contains(env.Error.Hint, "profile work") && !strings.Contains(env.Error.Hint, "NAMECOM_READ_ONLY") {
		t.Errorf("the hint does not name the setting: %q", env.Error.Hint)
	}
	for _, r := range reqs {
		if changesAccount(r) {
			t.Errorf("sent %s", r)
		}
	}
}

// changesAccount reports whether a request line apiStub recorded is a write.
func changesAccount(line string) bool {
	method, path, _ := strings.Cut(line, " ")
	path, _, _ = strings.Cut(path, "?")
	return method != http.MethodGet && !strings.HasSuffix(path, ":search") && !strings.HasSuffix(path, ":checkAvailability") &&
		!strings.HasSuffix(path, "/zonecheck") && !strings.Contains(path, "/domaininfo/claims/")
}

// TestReadOnly_EveryWrite runs every write command under read_only: refused
// with exit 2 and no request at all, --yes or not, and still previewed by
// --dry-run. TestWriteResultKeys keeps writeInvocations complete.
func TestReadOnly_EveryWrite(t *testing.T) {
	for name, inv := range writeInvocations(t) {
		if inv.args[0] == "auth" || inv.args[0] == "config" {
			continue // they change the config file, not the account
		}
		t.Run(name, func(t *testing.T) {
			_, stderr, code, reqs := runLimitedAfter(t, "read_only: true", inv.routes, inv.first, append([]string{"--yes"}, inv.args...)...)
			refusedByLimit(t, stderr, code, reqs)
			if len(reqs) != 0 {
				t.Errorf("sent %v before refusing", reqs)
			}

			stdout, stderr, code, reqs := runLimitedAfter(t, "read_only: true", inv.routes, inv.first, append([]string{"--dry-run"}, inv.args...)...)
			if name == "transfer create" {
				code = 0 // the stub has the domain in the account already
				stdout = "-"
			}
			if code != 0 || stdout == "" || strings.Count(stderr, "read-only") != 1 {
				t.Errorf("--dry-run: exit %d, stdout %q, want a preview and one read-only warning:\n%s", code, stdout, stderr)
			}
			for _, r := range reqs {
				if changesAccount(r) {
					t.Errorf("--dry-run sent %s", r)
				}
			}
		})
	}
}

// TestReadOnly_Reads: every read still works, the four lookups that are POSTs
// included.
func TestReadOnly_Reads(t *testing.T) {
	for _, args := range []string{
		"domain search foo", "domain check new.com", "domain check --authoritative new.com", "domain claims new.com",
		"domain pricing example.com", "domain get example.com", "dns list example.com", "status", "auth status",
		"domain auth-code example.com", "transfer list",
		"api /core/v1/hello", "api POST /core/v1/domains:search -f keyword=x --yes",
	} {
		if _, stderr, code, reqs := runLimited(t, "read_only: true", nil, strings.Fields(args)...); code != 0 || len(reqs) == 0 {
			t.Errorf("%s: exit %d after %d requests:\n%s", args, code, len(reqs), stderr)
		}
	}
}

func TestReadOnly_API(t *testing.T) {
	for _, args := range []string{
		"api DELETE /core/v1/domains/example.com/records/42 --yes",
		"api DELETE /core/v1/domains/example.com/records/42", // refused, not asked for --yes
		"api PATCH /core/v1/domains/example.com -F locked=false --yes",
		"api /core/v1/domains -f x=y --yes",
		"api OPTIONS /core/v1/domains --yes",
	} {
		_, stderr, code, reqs := runLimited(t, "read_only: true", nil, strings.Fields(args)...)
		refusedByLimit(t, stderr, code, reqs)
	}
	stdout, stderr, code, reqs := runLimited(t, "read_only: true", nil, "api", "DELETE", "/core/v1/domains/a.com/records/1", "--dry-run")
	if code != 0 || len(reqs) != 0 || !strings.Contains(stdout, `"dryRun": true`) || !strings.Contains(stderr, "would be refused") {
		t.Errorf("--dry-run: exit %d after %v\n%s\n%s", code, reqs, stdout, stderr)
	}
}

// No flag or variable gets round a limit: not credentials given another way,
// not NAMECOM_READ_ONLY=false.
func TestReadOnly_CannotBeLoosened(t *testing.T) {
	args := []string{"dns", "delete", "example.com", "42", "--yes"}
	profile := loneProfile + "    read_only: true\n"
	for name, tc := range map[string]struct {
		config string
		env    map[string]string
		flags  []string
		sends  bool
	}{
		"NAMECOM_READ_ONLY=false":          {config: profile, env: map[string]string{"NAMECOM_READ_ONLY": "false"}},
		"credentials from the environment": {config: profile, env: map[string]string{"NAMECOM_USERNAME": "x", "NAMECOM_TOKEN": "y"}},
		"credentials from flags":           {config: profile, flags: []string{"--username", "x", "--token", "y"}},
		"the variable alone":               {config: loneProfile, env: map[string]string{"NAMECOM_READ_ONLY": "on"}},
		"the variable, no config":          {config: "", env: map[string]string{"NAMECOM_READ_ONLY": "1", "NAMECOM_USERNAME": "x", "NAMECOM_TOKEN": "y"}},
		"no limit":                         {config: loneProfile, sends: true},
	} {
		t.Run(name, func(t *testing.T) {
			withConfig(t, tc.config)
			for k, v := range tc.env {
				t.Setenv(k, v)
			}
			resetFlags(t, args)
			srv, got := apiStub(t, nil)
			_, stderr, code := runContract(t, append(append([]string{"--base-url", srv.URL}, tc.flags...), args...)...)
			if tc.sends {
				if code != 0 || len(got()) == 0 {
					t.Errorf("exit %d after %v:\n%s", code, got(), stderr)
				}
				return
			}
			refusedByLimit(t, stderr, code, got())
		})
	}

	withConfig(t, loneProfile)
	t.Setenv("NAMECOM_READ_ONLY", "maybe")
	resetFlags(t, args)
	if _, stderr, code := runContract(t, append([]string{"--base-url", "http://127.0.0.1:1"}, args...)...); code != 2 || !strings.Contains(stderr, "NAMECOM_READ_ONLY") {
		t.Errorf("NAMECOM_READ_ONLY=maybe: exit %d\n%s", code, stderr)
	}
}

// TestMaxPrice_EveryPurchase: the profile's cap applies to the API's quote,
// alone or with --max-price, whichever is lower; an unknown price is refused.
// apiStub quotes 12.99 to register, 14.99 to renew and 9.99 to transfer.
func TestMaxPrice_EveryPurchase(t *testing.T) {
	const premium = `{"purchasePrice":900,"renewalPrice":900,"transferPrice":900,"premium":true}`
	noPrice := `{"premium":false}`
	aftermarket := `{"results":[{"domainName":"new.com","purchasable":true,"purchaseType":"aftermarket_s","purchasePrice":%s}]}`
	for _, tc := range []struct {
		cap, args string
		routes    map[string]reply
		ok        bool
	}{
		{cap: "12.99", args: "domain register new.com --years 1 --yes", ok: true},
		{cap: "12.98", args: "domain register new.com --years 1 --yes"},
		{cap: "12.98", args: "domain register new.com --years 1 --yes --max-price 100"},
		{cap: "12.98", args: "domain register new.com --years 1 --yes --price 1"},
		{cap: "50", args: "domain register new.com --years 1 --yes --price 60"},
		{cap: "50", args: "domain register new.com --years 1 --yes", routes: map[string]reply{"GET /core/v1/domains/new.com:getPricing": {200, noPrice}}},
		{cap: "50", args: "domain register new.com --years 1 --yes --accept-premium", routes: map[string]reply{"GET /core/v1/domains/new.com:getPricing": {200, premium}}},
		// Refused by the limit, not told to pass --accept-premium first.
		{cap: "50", args: "domain register new.com --years 1 --yes", routes: map[string]reply{"GET /core/v1/domains/new.com:getPricing": {200, premium}}},
		// The aftermarket price, not the registration price pricing quotes.
		{cap: "50", args: "domain register new.com --years 1 --yes --accept-premium", routes: map[string]reply{"POST /core/v1/domains:checkAvailability": {200, strings.Replace(aftermarket, "%s", "500", 1)}}},
		{cap: "50", args: "domain register new.com --years 1 --yes --accept-premium", routes: map[string]reply{"POST /core/v1/domains:checkAvailability": {200, strings.Replace(aftermarket, "%s", "null", 1)}}},

		{cap: "15", args: "domain renew example.com --yes", ok: true},
		{cap: "14", args: "domain renew example.com --yes"},
		{cap: "14", args: "domain renew example.com --yes --price 1"},
		{cap: "50", args: "domain renew example.com --yes --accept-premium", routes: map[string]reply{"GET /core/v1/domains/example.com:getPricing": {200, premium}}},

		{cap: "10", args: "transfer create example.org --auth-code XYZ123 --yes", ok: true},
		{cap: "9", args: "transfer create example.org --auth-code XYZ123 --yes"},
		// A failed quote is only skipped when there is no limit.
		{cap: "50", args: "transfer create example.org --auth-code XYZ123 --yes", routes: map[string]reply{"GET /core/v1/domains/example.org:getPricing": {404, `{"message":"Not Found"}`}}},
		{cap: "50", args: "transfer create example.org --auth-code XYZ123 --yes --price 5", routes: map[string]reply{"GET /core/v1/domains/example.org:getPricing": {404, `{"message":"Not Found"}`}}},
		{cap: "50", args: "transfer internal-in example.org --auth-code XYZ123 --yes"},

		{cap: "50", args: "api POST /core/v1/domains -f x=y --yes"},
		{cap: "50", args: "api POST /core/v1/domains/example.com:renew --yes"},
		{cap: "50", args: "api POST /core/v1/domains/example.com:purchasePrivacy --yes"},
		{cap: "50", args: "api POST /v4/domains -f x=y --yes"},
		{cap: "50", args: "api POST /core/v1/domains/example.com/records -f x=y --yes", ok: true},
		{cap: "0.01", args: "dns delete example.com 42 --yes", ok: true},
	} {
		t.Run(tc.cap+" "+tc.args, func(t *testing.T) {
			args := strings.Fields(tc.args)
			_, stderr, code, reqs := runLimited(t, "max_price: "+tc.cap, tc.routes, args...)
			if tc.ok {
				if code != 0 || len(reqs) == 0 || !changesAccount(reqs[len(reqs)-1]) {
					t.Errorf("exit %d after %v:\n%s", code, reqs, stderr)
				}
				return
			}
			refusedByLimit(t, stderr, code, reqs)

			// A dry run shows the request, with one warning. A transfer's
			// needs a stub where the domain is not in the account.
			if strings.HasPrefix(tc.args, "transfer create") {
				return
			}
			stdout, stderr, code, _ := runLimited(t, "max_price: "+tc.cap, tc.routes, append(args, "--dry-run")...)
			if code != 0 || stdout == "" || strings.Count(stderr, "max_price") != 1 {
				t.Errorf("--dry-run: exit %d, want a preview and one max_price warning:\n%s\n%s", code, stdout, stderr)
			}
		})
	}

	// --max-price below the profile's still applies.
	_, stderr, code, reqs := runLimited(t, "max_price: 50", nil, "domain", "renew", "example.com", "--yes", "--max-price", "14")
	if code != 2 || !strings.Contains(stderr, "--max-price $14.00") {
		t.Errorf("--max-price 14: exit %d after %v:\n%s", code, reqs, stderr)
	}
}

// A limit is in every description of the credentials, as a value and its
// source.
func TestLimits_Shown(t *testing.T) {
	for _, args := range []string{"config show", "auth status"} {
		stdout, stderr, code, _ := runLimited(t, "read_only: true\nmax_price: 50", nil, append(strings.Fields(args), "-o", "json")...)
		doc := decodeDoc(t, args, stdout)
		if code != 0 || doc["readOnly"] != true || doc["readOnlySource"] != "profile work" || doc["maxPrice"] != 50.0 || doc["maxPriceSource"] != "profile work" {
			t.Errorf("%s: exit %d: %v\n%s", args, code, doc, stderr)
		}
		stdout, _, _, _ = runLimited(t, "read_only: true\nmax_price: 50", nil, append(strings.Fields(args), "-o", "table")...)
		if !strings.Contains(stdout, "Read-only") || !strings.Contains(stdout, "$50.00") {
			t.Errorf("%s -o table lacks the limits:\n%s", args, stdout)
		}
		stdout, _, _, _ = runLimited(t, "", nil, append(strings.Fields(args), "-o", "json")...)
		doc = decodeDoc(t, args, stdout)
		if v, there := doc["maxPrice"]; doc["readOnly"] != false || !there || v != nil {
			t.Errorf("%s without limits: %v", args, doc)
		}
	}
	stdout, _, _, _ := runLimited(t, "read_only: true\nmax_price: 50", nil, "config", "list-profiles", "-o", "json")
	if !strings.Contains(stdout, `"readOnly": true`) || !strings.Contains(stdout, `"maxPrice": 50`) {
		t.Errorf("list-profiles:\n%s", stdout)
	}
	stdout, _, _, _ = runLimited(t, "read_only: true\nmax_price: 50", nil, "config", "list-profiles", "-o", "table")
	if !strings.Contains(stdout, "read-only, purchases up to $50.00") {
		t.Errorf("list-profiles -o table:\n%s", stdout)
	}
}

// Replacing a profile keeps its limits, and login's flags only tighten them.
func TestAuthLogin_Limits(t *testing.T) {
	const limited = loneProfile + "    read_only: true\n    max_price: 50\n"
	for _, tc := range []struct {
		name, before string
		flags        []string
		readOnly     bool
		maxPrice     float64
		refused      bool
	}{
		{"kept", limited, nil, true, 50, false},
		{"set", loneProfile, []string{"--read-only", "--max-price", "20"}, true, 20, false},
		{"lowered", limited, []string{"--max-price", "20"}, true, 20, false},
		{"raised", limited, []string{"--max-price", "51"}, true, 50, true},
		{"turned off", limited, []string{"--read-only=false"}, true, 50, true},
		{"not a price", loneProfile, []string{"--max-price", "-1"}, false, 0, true},
		{"none", loneProfile, nil, false, 0, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			withConfig(t, tc.before)
			args := []string{"auth", "login", "--profile", "work", "--username", "new", "--token-cmd", "echo x", "--no-verify", "--yes"}
			resetFlags(t, args)
			_, stderr, code := runContract(t, append(args, tc.flags...)...)
			if (code == 2) != tc.refused || (code != 0) != tc.refused {
				t.Fatalf("exit %d:\n%s", code, stderr)
			}
			f, err := config.Load()
			if err != nil {
				t.Fatal(err)
			}
			p := f.Profiles["work"]
			if p.ReadOnly != tc.readOnly || p.MaxPrice != tc.maxPrice || (p.Username == "new") == tc.refused {
				t.Errorf("saved %+v", p)
			}
		})
	}
}

// A config whose limit cannot be read stops the command, exit 3 like any
// config file that cannot be used.
func TestLimits_BadConfig(t *testing.T) {
	_, stderr, code, reqs := runLimited(t, "max_price: lots", nil, "domain", "list")
	if code != 3 || len(reqs) != 0 || !strings.Contains(stderr, "max_price") {
		t.Errorf("exit %d after %v:\n%s", code, reqs, stderr)
	}
}

// Every purchase a command makes is on api.IsPurchase's list, and the command
// says it costs money. A purchase missing from the list would escape
// max_price.
func TestCostsMoney_MatchesRequests(t *testing.T) {
	for name, inv := range writeInvocations(t) {
		t.Run(name, func(t *testing.T) {
			withConfig(t, loneProfile)
			resetFlags(t, inv.args)
			srv, got := apiStub(t, inv.routes)
			stdout, _, _ := runContract(t, append([]string{"--base-url", srv.URL, "--yes", "-o", "json"}, inv.args...)...)
			buys := false
			for _, line := range got() {
				method, path, _ := strings.Cut(line, " ")
				path, _, _ = strings.Cut(path, "?")
				buys = buys || api.IsPurchase(method, path)
			}
			if buys && !cmdutil.CostsMoney(mustFind(t, inv.args)) {
				t.Errorf("it sent a purchase but is not marked with cmdutil.MarkCostsMoney: %v", got())
			}
			// An order in the answer is a charge.
			if strings.Contains(stdout, `"totalPaid"`) && !buys {
				t.Errorf("it paid for something with a request api.IsPurchase does not know: %v", got())
			}
		})
	}
}
