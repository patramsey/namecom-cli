// Package dnstest is a DNS for tests: nameservers on 127.0.0.1, and a
// dnsquery.Client that can reach nothing else.
package dnstest

import (
	"context"
	"encoding/binary"
	"fmt"
	"io"
	"math/rand/v2"
	"net"
	"net/netip"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"golang.org/x/net/dns/dnsmessage"

	"github.com/patramsey/namecom-cli/internal/dnsquery"
)

// Net is a set of nameservers and the names a resolver knows. Each server has
// a made-up address, which the client's Dial maps to a port on 127.0.0.1.
type Net struct {
	t       testing.TB
	mu      sync.Mutex
	servers map[string]*Server      // by made-up address
	hosts   map[string][]netip.Addr // what the resolver answers
	ns      map[string][]string     // what the resolver answers
}

// ReplyFunc edits a reply before it is sent; returning false drops it.
type ReplyFunc func(q dnsmessage.Question, tcp bool, m *dnsmessage.Message) bool

// Server is one nameserver.
type Server struct {
	mu      sync.Mutex
	records map[string][]Record // by lowercase owner
	queries []string
	reply   ReplyFunc
	port    string
}

// Record is a record a server serves.
type Record struct {
	Name string // fully qualified, without the trailing dot
	Type dnsmessage.Type
	TTL  uint32
	Body dnsmessage.ResourceBody
}

// New returns an empty Net.
func New(t testing.TB) *Net {
	return &Net{t: t, servers: map[string]*Server{}, hosts: map[string][]netip.Addr{}, ns: map[string][]string{}}
}

// Delegate sets up domain: a nameserver for its parent zone, at
// 198.51.100.1, that refers it to one new nameserver for each of names, at
// 192.0.2.1 and up. With no names the parent says the domain does not exist.
func (n *Net) Delegate(domain string, names ...string) []*Server {
	n.t.Helper()
	_, tld, _ := strings.Cut(domain, ".")
	parent := n.AddServer("a.nic."+tld, "198.51.100.1")
	n.SetNS(tld, "a.nic."+tld)
	var out []*Server
	var referral []dnsmessage.Resource
	for i, name := range names {
		out = append(out, n.AddServer(name, fmt.Sprintf("192.0.2.%d", i+1)))
		referral = append(referral, resource(NS(domain, 172800, name)))
	}
	parent.OnReply(func(_ dnsmessage.Question, _ bool, m *dnsmessage.Message) bool {
		if len(referral) > 0 {
			m.Authoritative, m.RCode, m.Authorities = false, dnsmessage.RCodeSuccess, referral
		}
		return true
	})
	return out
}

// AddServer starts a nameserver called name at addr.
func (n *Net) AddServer(name, addr string) *Server {
	n.t.Helper()
	s := &Server{records: map[string][]Record{}}
	s.start(n.t)
	n.mu.Lock()
	defer n.mu.Unlock()
	n.servers[addr] = s
	n.hosts[name] = append(n.hosts[name], netip.MustParseAddr(addr))
	return s
}

// SetHost sets the addresses the resolver has for name.
func (n *Net) SetHost(name string, addrs ...string) {
	n.mu.Lock()
	defer n.mu.Unlock()
	n.hosts[name] = nil
	for _, a := range addrs {
		n.hosts[name] = append(n.hosts[name], netip.MustParseAddr(a))
	}
}

// SetNS sets the resolver's NS records for name.
func (n *Net) SetNS(name string, hosts ...string) {
	n.mu.Lock()
	defer n.mu.Unlock()
	n.ns[name] = hosts
}

// Client is a client that resolves names and dials servers through n alone.
func (n *Net) Client() *dnsquery.Client {
	return &dnsquery.Client{Resolver: resolver{n}, Timeout: 2 * time.Second, Dial: func(ctx context.Context, network, addr string) (net.Conn, error) {
		host, _, _ := net.SplitHostPort(addr)
		n.mu.Lock()
		s := n.servers[host]
		n.mu.Unlock()
		if s == nil {
			return nil, &net.OpError{Op: "dial", Net: network, Err: fmt.Errorf("no route to %s", host)}
		}
		var d net.Dialer
		return d.DialContext(ctx, network, net.JoinHostPort("127.0.0.1", s.port))
	}}
}

type resolver struct{ n *Net }

func (r resolver) LookupNS(_ context.Context, name string) ([]*net.NS, error) {
	r.n.mu.Lock()
	defer r.n.mu.Unlock()
	var out []*net.NS
	for _, h := range r.n.ns[strings.TrimSuffix(name, ".")] {
		out = append(out, &net.NS{Host: h + "."})
	}
	if out == nil {
		return nil, &net.DNSError{Err: "no such host", Name: name, IsNotFound: true}
	}
	return out, nil
}

func (r resolver) LookupNetIP(_ context.Context, _, host string) ([]netip.Addr, error) {
	r.n.mu.Lock()
	defer r.n.mu.Unlock()
	if a := r.n.hosts[strings.TrimSuffix(host, ".")]; len(a) > 0 {
		return a, nil
	}
	return nil, &net.DNSError{Err: "no such host", Name: host, IsNotFound: true}
}

// Set replaces everything the server serves.
func (s *Server) Set(records ...Record) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.records = map[string][]Record{}
	for _, r := range records {
		k := strings.ToLower(r.Name)
		s.records[k] = append(s.records[k], r)
	}
}

// OnReply sets the function that edits each reply. It runs with the server
// locked, so it must not call the server's methods.
func (s *Server) OnReply(f ReplyFunc) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.reply = f
}

// Queries is every question asked, as "udp www.example.com. TypeA".
func (s *Server) Queries() []string {
	s.mu.Lock()
	defer s.mu.Unlock()
	return append([]string(nil), s.queries...)
}

func (s *Server) start(t testing.TB) {
	t.Helper()
	var lc net.ListenConfig
	var err error
	port := "0"
	for range 100 {
		var l net.Listener
		if l, err = lc.Listen(context.Background(), "tcp", net.JoinHostPort("127.0.0.1", port)); err == nil {
			_, s.port, _ = net.SplitHostPort(l.Addr().String())
			var pc net.PacketConn
			if pc, err = lc.ListenPacket(context.Background(), "udp", l.Addr().String()); err == nil {
				t.Cleanup(func() { _ = l.Close(); _ = pc.Close() })
				go s.serveUDP(pc)
				go s.serveTCP(l)
				return
			}
			_ = l.Close()
		}
		// Not the system's next choice again: Windows hands ports out in
		// order and reserves blocks of them, so a run of them can all fail.
		port = strconv.Itoa(10000 + rand.IntN(50000)) //nolint:gosec // picks a test port
	}
	t.Fatalf("dnstest: no port free for both UDP and TCP: %v", err)
}

func (s *Server) serveUDP(pc net.PacketConn) {
	buf := make([]byte, 4096)
	for {
		n, from, err := pc.ReadFrom(buf)
		if err != nil {
			return
		}
		if out := s.answer(buf[:n], false); out != nil {
			_, _ = pc.WriteTo(out, from)
		}
	}
}

func (s *Server) serveTCP(l net.Listener) {
	for {
		c, err := l.Accept()
		if err != nil {
			return
		}
		go func() {
			defer func() { _ = c.Close() }()
			var size [2]byte
			if _, err := io.ReadFull(c, size[:]); err != nil {
				return
			}
			msg := make([]byte, binary.BigEndian.Uint16(size[:]))
			if _, err := io.ReadFull(c, msg); err != nil {
				return
			}
			if out := s.answer(msg, true); out != nil {
				_, _ = c.Write(append(binary.BigEndian.AppendUint16(nil, uint16(len(out))), out...)) //nolint:gosec // test replies are short
			}
		}()
	}
}

func (s *Server) answer(msg []byte, tcp bool) []byte {
	var req dnsmessage.Message
	if err := req.Unpack(msg); err != nil || len(req.Questions) != 1 {
		return nil
	}
	q := req.Questions[0]
	s.mu.Lock()
	defer s.mu.Unlock()
	network := "udp"
	if tcp {
		network = "tcp"
	}
	s.queries = append(s.queries, network+" "+q.Name.String()+" "+q.Type.String())

	resp := dnsmessage.Message{
		Header:    dnsmessage.Header{ID: req.ID, Response: true, Authoritative: true},
		Questions: req.Questions,
	}
	recs, exists := s.records[strings.ToLower(strings.TrimSuffix(q.Name.String(), "."))]
	for _, r := range recs {
		if r.Type == q.Type || r.Type == dnsmessage.TypeCNAME {
			resp.Answers = append(resp.Answers, resource(r))
		}
	}
	if !exists {
		resp.RCode = dnsmessage.RCodeNameError
	}
	if s.reply != nil && !s.reply(q, tcp, &resp) {
		return nil
	}
	out, err := resp.Pack()
	if err != nil {
		return nil
	}
	return out
}

func resource(r Record) dnsmessage.Resource {
	return dnsmessage.Resource{
		Header: dnsmessage.ResourceHeader{Name: fqdn(r.Name), Class: dnsmessage.ClassINET, TTL: r.TTL},
		Body:   r.Body,
	}
}

func fqdn(s string) dnsmessage.Name {
	return dnsmessage.MustNewName(strings.TrimSuffix(s, ".") + ".")
}

// A is an address record.
func A(name string, ttl uint32, ip string) Record {
	return Record{name, dnsmessage.TypeA, ttl, &dnsmessage.AResource{A: netip.MustParseAddr(ip).As4()}}
}

// AAAA is an IPv6 address record.
func AAAA(name string, ttl uint32, ip string) Record {
	return Record{name, dnsmessage.TypeAAAA, ttl, &dnsmessage.AAAAResource{AAAA: netip.MustParseAddr(ip).As16()}}
}

// CNAME is an alias.
func CNAME(name string, ttl uint32, target string) Record {
	return Record{name, dnsmessage.TypeCNAME, ttl, &dnsmessage.CNAMEResource{CNAME: fqdn(target)}}
}

// MX is a mail exchanger.
func MX(name string, ttl uint32, pref uint16, target string) Record {
	return Record{name, dnsmessage.TypeMX, ttl, &dnsmessage.MXResource{Pref: pref, MX: fqdn(target)}}
}

// NS is a nameserver record.
func NS(name string, ttl uint32, target string) Record {
	return Record{name, dnsmessage.TypeNS, ttl, &dnsmessage.NSResource{NS: fqdn(target)}}
}

// SRV is a service record.
func SRV(name string, ttl uint32, prio, weight, port uint16, target string) Record {
	return Record{name, dnsmessage.TypeSRV, ttl, &dnsmessage.SRVResource{Priority: prio, Weight: weight, Port: port, Target: fqdn(target)}}
}

// TXT is a text record of these character-strings.
func TXT(name string, ttl uint32, parts ...string) Record {
	return Record{name, dnsmessage.TypeTXT, ttl, &dnsmessage.TXTResource{TXT: parts}}
}

// CAA is a CAA record.
func CAA(name string, ttl uint32, flags byte, tag, value string) Record {
	data := append([]byte{flags, byte(len(tag))}, tag+value...) //nolint:gosec // a tag is a few letters
	return Record{name, 257, ttl, &dnsmessage.UnknownResource{Type: 257, Data: data}}
}

// SOA is a zone's start of authority.
func SOA(zone, primary, contact string) Record {
	return Record{zone, dnsmessage.TypeSOA, 3600, &dnsmessage.SOAResource{NS: fqdn(primary), MBox: fqdn(contact)}}
}
