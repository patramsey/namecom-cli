package dnsquery

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"net"
	"net/netip"
	"slices"
	"strings"
	"sync"

	"golang.org/x/net/dns/dnsmessage"
)

const (
	// maxServers bounds how many nameservers a delegation is believed to
	// have, and maxAddrs how many addresses each.
	maxServers = 13
	maxAddrs   = 4
	// maxParents is how many of the parent zone's nameservers are tried.
	maxParents = 3
	// perServer is how many queries one nameserver has in flight at once.
	perServer = 4
	// giveUpAfter is how many queries in a row a nameserver may leave
	// unanswered before the rest are not sent to it.
	giveUpAfter = 2
)

// ErrNotDelegated says the parent zone has no NS records for the domain, so
// nobody can find a nameserver that has records for it.
var ErrNotDelegated = errors.New("the domain is not delegated in the public DNS")

// Server is one of a domain's nameservers.
type Server struct {
	Name string

	client *Client
	slots  chan struct{}
	mu     sync.Mutex
	addrs  []netip.Addr
	failed int   // unanswered queries in a row
	err    error // the last of them
}

// Query asks the server for the rtype records at name. The addresses are
// tried in order, IPv4 first, until one answers, and one that did is tried
// first from then on: a machine with no IPv6 can still check a nameserver
// that has both. Once several queries in a row went unanswered the server is
// taken to be down and the rest fail at once, until Retry.
func (s *Server) Query(ctx context.Context, name, rtype string) (*Answer, error) {
	if !Supported(rtype) {
		return nil, fmt.Errorf("%s records cannot be asked for", rtype)
	}
	return s.ask(ctx, name, types[rtype])
}

func (s *Server) ask(ctx context.Context, name string, t dnsmessage.Type) (*Answer, error) {
	select {
	case s.slots <- struct{}{}:
		defer func() { <-s.slots }()
	case <-ctx.Done():
		return nil, errTimeout
	}
	s.mu.Lock()
	addrs, failed, err := slices.Clone(s.addrs), s.failed, s.err
	s.mu.Unlock()
	if failed >= giveUpAfter {
		return nil, err
	}
	err = errors.New("has no address")
	for _, a := range addrs {
		var ans *Answer
		ans, err = s.client.ask(ctx, a, name, t)
		if _, refused := errors.AsType[*RCodeError](err); err == nil || refused {
			s.answered(a)
			return ans, err
		}
		if ctx.Err() != nil {
			break
		}
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	s.failed++
	s.err = err
	return nil, err
}

// answered notes that address a works, and puts it first.
func (s *Server) answered(a netip.Addr) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.failed = 0
	if i := slices.Index(s.addrs, a); i > 0 {
		s.addrs = slices.Insert(slices.Delete(s.addrs, i, i+1), 0, a)
	}
}

// Retry makes the next Query ask again a server that was taken to be down.
func (s *Server) Retry() {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.failed = 0
}

// Nameservers finds the nameservers domain is delegated to.
//
// The parent zone is asked, since its delegation is what every resolver
// follows. The other two sources can each be wrong: the system resolver may
// have the previous delegation cached for days, and the nameservers the
// registrar's API lists can be ahead of the registry. Only when no parent
// nameserver gives an answer is the system resolver's NS lookup used.
//
// The error is ErrNotDelegated when the parent answered that there is no
// delegation.
func (c *Client) Nameservers(ctx context.Context, domain string) ([]*Server, error) {
	domain = strings.ToLower(strings.TrimSuffix(domain, "."))
	names, glue, err := c.delegation(ctx, domain)
	if errors.Is(err, ErrNotDelegated) {
		return nil, err
	}
	if err != nil {
		ns, nsErr := c.resolver().LookupNS(ctx, domain+".")
		if len(ns) == 0 {
			if nsErr != nil {
				err = nsErr
			}
			return nil, fmt.Errorf("looking up its nameservers: %w", err)
		}
		names = names[:0]
		for _, n := range ns {
			names = append(names, strings.ToLower(strings.TrimSuffix(n.Host, ".")))
		}
	}
	slices.Sort(names)
	names = slices.Compact(names)
	names = names[:min(len(names), maxServers)]

	servers := make([]*Server, len(names))
	var wg sync.WaitGroup
	for i, name := range names {
		wg.Go(func() {
			servers[i] = &Server{
				Name: name, client: c, slots: make(chan struct{}, perServer),
				addrs: c.addresses(ctx, name, glue[name]),
			}
		})
	}
	wg.Wait()
	return servers, nil
}

// addresses resolves a nameserver's name, IPv4 addresses first, falling back
// to the glue the parent sent for a name under the domain itself.
func (c *Client) addresses(ctx context.Context, host string, glue []netip.Addr) []netip.Addr {
	found, err := c.resolver().LookupNetIP(ctx, "ip", host+".")
	if err != nil || len(found) == 0 {
		found = glue
	}
	addrs := make([]netip.Addr, 0, len(found))
	for _, a := range found {
		if a = a.Unmap(); !slices.Contains(addrs, a) {
			addrs = append(addrs, a)
		}
	}
	slices.SortStableFunc(addrs, func(a, b netip.Addr) int { return cmp.Compare(a.BitLen(), b.BitLen()) })
	return addrs[:min(len(addrs), maxAddrs)]
}

// delegation asks the parent zone's nameservers for domain's NS records.
func (c *Client) delegation(ctx context.Context, domain string) (names []string, glue map[string][]netip.Addr, err error) {
	parents, parentGlue, err := c.parentServers(ctx, domain)
	if err != nil {
		return nil, nil, err
	}
	err = errors.New("no nameserver of the parent zone gave an answer")
	for _, p := range parents[:min(len(parents), maxParents)] {
		host := strings.ToLower(strings.TrimSuffix(p, "."))
		for _, a := range c.addresses(ctx, host, parentGlue[host]) {
			ans, askErr := c.ask(ctx, a, domain, dnsmessage.TypeNS)
			if askErr != nil {
				continue
			}
			recs := ans.Records
			if len(recs) == 0 && len(ans.Referral) > 0 && ans.Referral[0].Name == domain {
				recs = ans.Referral
			}
			for _, r := range recs {
				names = append(names, r.Value)
			}
			if len(names) > 0 {
				return names, ans.glue, nil
			}
			if ans.Authoritative {
				return nil, nil, ErrNotDelegated
			}
			break // it answered; its other addresses would say the same
		}
	}
	return nil, nil, err
}

// parentServers finds the nameservers of the zone above domain: of "com" for
// example.com, or, when "gen.in" is not a zone of its own, of "in". glue has
// the addresses that came with them, when the root was asked.
func (c *Client) parentServers(ctx context.Context, domain string) (hosts []string, glue map[string][]netip.Addr, err error) {
	for parent := domain; ; {
		_, rest, ok := strings.Cut(parent, ".")
		if !ok || rest == "" {
			// The resolver knows no zone above it, not even the top-level
			// domain. Some home and office resolvers answer that way for
			// every TLD, so the root is asked (#400).
			return c.fromRoot(ctx, parent)
		}
		parent = rest
		ns, err := c.resolver().LookupNS(ctx, parent+".")
		if len(ns) > 0 {
			for _, n := range ns {
				hosts = append(hosts, n.Host)
			}
			return hosts, nil, nil
		}
		if dnsErr, ok := errors.AsType[*net.DNSError](err); err != nil && (!ok || !dnsErr.IsNotFound) {
			return nil, nil, err
		}
	}
}

// rootServers are the addresses of a, k and m.root-servers.net, run by three
// different operators. They are published to be built into resolvers and
// change about once a decade.
var rootServers = []netip.Addr{
	netip.MustParseAddr("198.41.0.4"),
	netip.MustParseAddr("193.0.14.129"),
	netip.MustParseAddr("202.12.27.33"),
}

// fromRoot asks the root for the nameservers of tld.
func (c *Client) fromRoot(ctx context.Context, tld string) ([]string, map[string][]netip.Addr, error) {
	for _, root := range rootServers {
		ans, err := c.ask(ctx, root, tld, dnsmessage.TypeNS)
		if err != nil || len(ans.Referral) == 0 || ans.Referral[0].Name != tld {
			continue
		}
		var hosts []string
		for _, r := range ans.Referral {
			hosts = append(hosts, r.Value)
		}
		return hosts, ans.glue, nil
	}
	return nil, nil, fmt.Errorf("the nameservers of .%s could not be found", tld)
}

// RunBy reports whether servers belong to provider, a domain such as
// "name.com": one of them has a name under it, or the SOA record of the zone
// they serve names a primary nameserver or contact that does. The SOA covers
// vanity nameservers, whose own names say nothing about who runs them.
func RunBy(ctx context.Context, servers []*Server, domain, provider string) bool {
	for _, s := range servers {
		if InZone(s.Name, provider) {
			return true
		}
	}
	for _, s := range servers {
		if ans, err := s.ask(ctx, domain, dnsmessage.TypeSOA); err == nil && ans.soa != nil {
			return InZone(lowerName(ans.soa.NS), provider) || InZone(lowerName(ans.soa.MBox), provider)
		}
	}
	return false
}
