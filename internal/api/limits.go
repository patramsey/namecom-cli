package api

import (
	"context"
	"fmt"
	"math"
	"net/http"
	"net/url"
	"path"
	"regexp"
	"strings"

	"github.com/patramsey/namecom-cli/internal/config"
	"github.com/patramsey/namecom-cli/internal/output"
)

// LimitError is a request refused by config.Limits before it was sent. It is
// a usage-class error, exit 2, typed "profile_limit" in the error envelope:
// no other flag gets round it, so a caller should stop rather than retry.
type LimitError struct {
	// ReadOnly is true for read_only and false for max_price.
	ReadOnly bool
	// Reason is what was refused and why, without what became of it.
	Reason string
	hint   string
}

func (e *LimitError) Error() string { return e.Reason + "; nothing was sent" }

// UserHint names the setting that refused the request.
func (e *LimitError) UserHint() string { return e.hint }

// limitTransport enforces config.Limits. It is the outermost transport, so
// every request passes it, whichever command or client built it, and a refused
// one is neither logged nor counted as sent. Commands ask CheckLimits first,
// to refuse before a prompt; this is what holds when one forgets.
type limitTransport struct {
	base     http.RoundTripper
	limits   config.Limits
	basePath string // the base URL's own path, which precedes the API's
}

func (t *limitTransport) RoundTrip(req *http.Request) (*http.Response, error) {
	p := req.URL.EscapedPath()
	if t.basePath != "" {
		if rest, ok := strings.CutPrefix(p, t.basePath); ok {
			p = rest
		}
	}
	method := req.Method
	// A proxy or framework that honours these would turn a GET into a write.
	for _, h := range []string{"X-HTTP-Method-Override", "X-HTTP-Method", "X-Method-Override"} {
		if v := req.Header.Get(h); v != "" && !changesState(method) {
			method = strings.ToUpper(v)
		}
	}
	price, _ := req.Context().Value(priceCtxKey{}).(*float64)
	if err := checkLimits(t.limits, method, p, price); err != nil {
		if req.Body != nil {
			_ = req.Body.Close()
		}
		return nil, err
	}
	return t.base.RoundTrip(req)
}

type priceCtxKey struct{}

// ContextWithPrice says what the purchase sent with ctx costs, in USD, for
// max_price. Without it a purchase has no known price and is refused.
func ContextWithPrice(ctx context.Context, price *float64) context.Context {
	return context.WithValue(ctx, priceCtxKey{}, price)
}

// Limits are the limits this client enforces.
func (c *Client) Limits() config.Limits {
	if c == nil {
		return config.Limits{}
	}
	return c.limits
}

// CheckLimits returns the *LimitError the client would refuse a request with,
// or nil. path is the API's, "/core/v1/…", with or without a query. price is
// what the request would charge, or nil when that is not known or it charges
// nothing.
func (c *Client) CheckLimits(method, path string, price *float64) error {
	path, _, _ = strings.Cut(path, "?")
	// `namecom api` names the whole path, a base URL's own included.
	if c != nil && c.basePath != "" {
		if rest, ok := strings.CutPrefix(path, c.basePath); ok {
			path = rest
		}
	}
	return checkLimits(c.Limits(), method, path, price)
}

func checkLimits(l config.Limits, method, path string, price *float64) error {
	if !changesState(method) {
		return nil
	}
	if l.ReadOnly && !isQuery(method, path) {
		return ReadOnlyError(l)
	}
	if l.MaxPrice <= 0 || !IsPurchase(method, path) {
		return nil
	}
	limit := output.Money(l.MaxPrice)
	switch {
	case price == nil || math.IsNaN(*price) || *price < 0:
		return &LimitError{
			Reason: fmt.Sprintf("this request may charge the account and has no quoted price to check against the %s max_price", limit),
			hint:   "max_price is set in " + l.MaxPriceSource + ", and only a command that quotes its price, such as 'namecom domain register', can be checked against it",
		}
	// In cents, as cmdutil.CheckMaxPrice compares.
	case math.Round(*price*100) > math.Round(l.MaxPrice*100):
		return &LimitError{
			Reason: fmt.Sprintf("this purchase costs %s, above the %s max_price", output.Money(*price), limit),
			hint:   "max_price is set in " + l.MaxPriceSource + "; --max-price can lower it for one command, and nothing raises it",
		}
	}
	return nil
}

// ReadOnlyError is the refusal of a write under l.ReadOnly.
func ReadOnlyError(l config.Limits) error {
	hint := "read_only is set in " + l.ReadOnlySource + ", and no flag or variable turns it off; --dry-run still previews the change"
	if v, ok := strings.CutPrefix(l.ReadOnlySource, "env "); ok {
		hint = v + " is set; --dry-run still previews the change"
	}
	return &LimitError{ReadOnly: true, Reason: "read-only: this would change something", hint: hint}
}

// queryPOSTs are the lookups that are POSTs only so they can take a body:
// ZoneCheck, CheckAvailability, Search and CheckDomainClaims. This is every
// one the SDK has. A POST not listed is taken for a write, so a new endpoint
// is refused under read_only until it is added here.
var queryPOSTs = map[string]bool{
	"/core/v1/zonecheck":                 true,
	"/core/v1/domains:checkAvailability": true,
	"/core/v1/domains:search":            true,
}

const claimsPrefix = "/core/v1/domaininfo/claims/"

// isQuery reports whether a request that is not a GET or HEAD only reads. The
// match is exact, on the escaped path: anything unusual about it is not one.
func isQuery(method, escapedPath string) bool {
	if method != http.MethodPost {
		return false
	}
	if domain, ok := strings.CutPrefix(escapedPath, claimsPrefix); ok {
		return domain != "" && domain != "." && domain != ".." && !strings.ContainsAny(domain, "/%:;")
	}
	return queryPOSTs[escapedPath]
}

// purchasePath matches the endpoints that buy something, or may: CreateDomain,
// RenewDomain, PurchasePrivacy, CreateTransfer and CreateInternalTransferIn.
// The last is documented neither as charged nor as free, and the first four
// are the ones that answer with an order. It is matched on the end of the
// path, so the older /v4 API, reachable through `namecom api`, is covered too.
var purchasePath = regexp.MustCompile(`(/domains|:renew|:purchase[a-z]*|/transfers|/transfers/internal/in)$`)

// IsPurchase reports whether a request can charge the account. Where isQuery
// is strict, this is lenient about case, escapes and stray slashes: a path the
// server might still route to a purchase is treated as one.
func IsPurchase(method, p string) bool {
	if !changesState(method) {
		return false
	}
	if u, err := url.PathUnescape(p); err == nil {
		p = u
	}
	return purchasePath.MatchString(strings.ToLower(path.Clean("/" + strings.TrimSpace(p))))
}
