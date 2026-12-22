package api

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"strings"
	"sync/atomic"
	"testing"

	coreapigo "github.com/namedotcom/core-api-go"
	"github.com/patramsey/namecom-cli/internal/config"
)

func limitedClient(t *testing.T, l config.Limits, basePath string) (*Client, *atomic.Int32) {
	t.Helper()
	var hits atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		hits.Add(1)
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{}`))
	}))
	t.Cleanup(srv.Close)
	c, err := New(Options{Creds: config.Credentials{Username: "u", Token: "t", Limits: l}, BaseURL: srv.URL + basePath, MaxRetries: -1})
	if err != nil {
		t.Fatal(err)
	}
	return c, &hits
}

// sdkEndpoints reads every method and path the SDK sends from its source.
func sdkEndpoints(t *testing.T) [][2]string {
	t.Helper()
	dir, err := exec.Command("go", "list", "-m", "-f", "{{.Dir}}", "github.com/namedotcom/core-api-go").Output()
	if err != nil {
		t.Fatalf("locating the SDK: %v", err)
	}
	files, _ := filepath.Glob(filepath.Join(strings.TrimSpace(string(dir)), "*", "raw_client.go"))
	re := regexp.MustCompile(`"(/core/v1/[^"]*)"|Method:\s+http\.Method(\w+),`)
	var out [][2]string
	for _, f := range files {
		src, err := os.ReadFile(f) //nolint:gosec // the SDK's source in the module cache
		if err != nil {
			t.Fatal(err)
		}
		path := ""
		for _, m := range re.FindAllStringSubmatch(string(src), -1) {
			if m[1] != "" {
				path = strings.ReplaceAll(m[1], "%v", "example.com")
				continue
			}
			out = append(out, [2]string{strings.ToUpper(m[2]), path})
		}
	}
	if len(out) < 40 {
		t.Fatalf("found %d SDK endpoints; its source changed shape", len(out))
	}
	return out
}

// TestLimits_EverySDKEndpoint classifies every request the SDK can send. A
// new POST that only reads must be added to queryPOSTs, and a new purchase to
// purchasePath, or this test, which lists both, fails.
func TestLimits_EverySDKEndpoint(t *testing.T) {
	queries := map[string]bool{
		"POST /core/v1/zonecheck":                     true,
		"POST /core/v1/domains:checkAvailability":     true,
		"POST /core/v1/domains:search":                true,
		"POST /core/v1/domaininfo/claims/example.com": true,
	}
	purchases := map[string]bool{
		"POST /core/v1/domains":                             true,
		"POST /core/v1/domains/example.com:renew":           true,
		"POST /core/v1/domains/example.com:purchasePrivacy": true,
		"POST /core/v1/transfers":                           true,
		"POST /core/v1/transfers/internal/in":               true,
	}
	readOnly := config.Limits{ReadOnly: true, ReadOnlySource: "profile w"}
	capped := config.Limits{MaxPrice: 50, MaxPriceSource: "profile w"}
	var sawQueries, sawPurchases int
	for _, e := range sdkEndpoints(t) {
		line := e[0] + " " + e[1]
		reads := e[0] == "GET" || queries[line]
		if err := checkLimits(readOnly, e[0], e[1], nil); (err == nil) != reads {
			t.Errorf("%s under read_only: %v", line, err)
		}
		if err := checkLimits(capped, e[0], e[1], nil); (err != nil) != purchases[line] {
			t.Errorf("%s under max_price with no price: %v", line, err)
		}
		if queries[line] {
			sawQueries++
		}
		if purchases[line] {
			sawPurchases++
		}
	}
	if sawQueries != len(queries) || sawPurchases != len(purchases) {
		t.Errorf("the SDK has %d of the queries and %d of the purchases listed here", sawQueries, sawPurchases)
	}
}

func TestLimits_UnusualPaths(t *testing.T) {
	readOnly := config.Limits{ReadOnly: true}
	for _, p := range []string{
		"/core/v1/domains:SEARCH", "/core/v1/domains:search/", "/core/v1/domains%3Asearch", "/v4/domains:search",
		"/core/v1/domaininfo/claims/", "/core/v1/domaininfo/claims/a.com/b", "/core/v1/domaininfo/claims/..",
		"/core/v1/domaininfo/claims/..%2F..%2Fdomains", "/core/v1/something:new",
	} {
		if checkLimits(readOnly, http.MethodPost, p, nil) == nil {
			t.Errorf("read_only let POST %s through", p)
		}
	}
	for _, m := range []string{"PUT", "PATCH", "DELETE", "OPTIONS", "post"} {
		if checkLimits(readOnly, m, "/core/v1/domains:search", nil) == nil {
			t.Errorf("read_only let %s through", m)
		}
	}
	for _, p := range []string{
		"/core/v1/domains/", "/core/v1//domains", "/core/v1/%64omains", "/core/v1/Domains", "/v4/domains",
		"/core/v1/domains/a.com%3Arenew", "/core/v1/domains/a.com:RENEW", "/v4/transfers", "/core/v1/x/../domains",
	} {
		if !IsPurchase(http.MethodPost, p) {
			t.Errorf("IsPurchase(POST %s) = false", p)
		}
	}
	for _, p := range []string{"/core/v1/domains/a.com", "/core/v1/domains/a.com/records", "/core/v1/transfers/a.com:cancel", "/core/v1/refund"} {
		if IsPurchase(http.MethodPost, p) {
			t.Errorf("IsPurchase(POST %s) = true", p)
		}
	}
}

func TestLimits_MaxPrice(t *testing.T) {
	l := config.Limits{MaxPrice: 17.99, MaxPriceSource: "profile w"}
	price := func(v float64) *float64 { return &v }
	for _, tc := range []struct {
		price *float64
		ok    bool
	}{
		{price(17.99), true}, {price(0), true}, {price(18), false}, {price(-1), false}, {nil, false},
	} {
		err := checkLimits(l, http.MethodPost, "/core/v1/domains", tc.price)
		if (err == nil) != tc.ok {
			t.Errorf("price %v: %v", tc.price, err)
		}
	}
}

// The transport refuses on its own, for a command that asked nothing first,
// and what it refuses never counts as sent.
func TestLimitTransport(t *testing.T) {
	c, hits := limitedClient(t, config.Limits{ReadOnly: true, ReadOnlySource: "profile w"}, "")
	err := c.SDK().DNS.DeleteRecord(context.Background(), &coreapigo.DeleteRecordRequest{DomainName: "a.com", ID: 1})
	limit, ok := errors.AsType[*LimitError](NormalizeError(err))
	if !ok || hits.Load() != 0 || c.SentWrite() {
		t.Fatalf("err %v after %d requests, SentWrite %v; want a *LimitError before any", err, hits.Load(), c.SentWrite())
	}
	if NormalizeError(err) != error(limit) || !strings.Contains(limit.UserHint(), "profile w") {
		t.Errorf("NormalizeError = %v, hint %q", NormalizeError(err), limit.UserHint())
	}
	if _, ok := errors.AsType[*OutcomeUnknownError](c.OutcomeUnknown(err)); ok {
		t.Error("a refused write was reported as one that may have gone through")
	}

	// A read that is a POST goes through, behind a base URL's own path too.
	c, hits = limitedClient(t, config.Limits{ReadOnly: true}, "/proxy")
	if _, err := c.SDK().Domains.Search(context.Background(), &coreapigo.SearchRequest{Keyword: "x"}); err != nil || hits.Load() != 1 {
		t.Errorf("search: %v after %d requests", err, hits.Load())
	}

	// A GET asking to be taken for a write is one.
	req, _ := http.NewRequest(http.MethodGet, c.BaseURL()+"/core/v1/domains", nil)
	req.Header.Set("X-HTTP-Method-Override", "delete")
	if resp, err := c.HTTPClient().Do(req); err == nil {
		_ = resp.Body.Close()
		t.Error("a method override went through")
	}

	// A purchase whose command gave no price, then one that did.
	c, hits = limitedClient(t, config.Limits{MaxPrice: 50}, "")
	if _, err := c.SDK().Domains.CreateDomain(context.Background(), &coreapigo.CreateDomainRequest{}); err == nil || hits.Load() != 0 {
		t.Errorf("an unpriced purchase: %v after %d requests", err, hits.Load())
	}
	price := 50.0
	if _, err := c.SDK().Domains.CreateDomain(ContextWithPrice(context.Background(), &price), &coreapigo.CreateDomainRequest{}); err != nil || hits.Load() != 1 {
		t.Errorf("a purchase at the limit: %v after %d requests", err, hits.Load())
	}
}
