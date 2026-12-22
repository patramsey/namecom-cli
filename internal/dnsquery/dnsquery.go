// Package dnsquery asks a domain's authoritative nameservers what they serve.
//
// The system resolver cannot answer that: it caches, so after a change it
// returns the old record until its TTL runs out, and it hides which
// nameserver answered. A Client sends each nameserver its own
// non-recursive query, over UDP with EDNS0 and over TCP when the answer does
// not fit.
//
// Everything in a reply is untrusted. A reply is used only when its ID and
// question match the query, its size is bounded, and the strings returned
// here are raw: a caller printing one sanitizes it through internal/output.
package dnsquery

import (
	"context"
	"crypto/rand"
	"encoding/binary"
	"errors"
	"fmt"
	"io"
	"net"
	"net/netip"
	"strconv"
	"strings"
	"time"

	"golang.org/x/net/dns/dnsmessage"
)

const (
	// udpSize is the EDNS0 payload size offered: the DNS flag day value,
	// which avoids IP fragmentation. A larger answer comes over TCP.
	udpSize = 1232
	// maxAnswers bounds how many records of one reply are read.
	maxAnswers = 1024
	// maxStray bounds how many datagrams that are not the reply are skipped.
	maxStray = 64

	defaultTimeout = 2 * time.Second
	attempts       = 2
)

// typeCAA is CAA, which dnsmessage has no name for. Its rdata is decoded here.
const typeCAA dnsmessage.Type = 257

var types = map[string]dnsmessage.Type{
	"A": dnsmessage.TypeA, "AAAA": dnsmessage.TypeAAAA, "CNAME": dnsmessage.TypeCNAME,
	"MX": dnsmessage.TypeMX, "NS": dnsmessage.TypeNS, "SRV": dnsmessage.TypeSRV,
	"TXT": dnsmessage.TypeTXT, "CAA": typeCAA,
}

// Supported reports whether Query can ask for records of rtype ("A", "MX").
func Supported(rtype string) bool { _, ok := types[rtype]; return ok }

// Resolver is the part of net.Resolver used to find nameservers and their
// addresses.
type Resolver interface {
	LookupNS(ctx context.Context, name string) ([]*net.NS, error)
	LookupNetIP(ctx context.Context, network, host string) ([]netip.Addr, error)
}

// Client sends the queries. The zero value uses the system resolver, port 53
// and the default timeout; tests replace Resolver and Dial.
type Client struct {
	Resolver Resolver
	// Dial opens a "udp" or "tcp" connection to a nameserver's port 53.
	Dial func(ctx context.Context, network, addr string) (net.Conn, error)
	// Timeout bounds one attempt at one address.
	Timeout time.Duration
}

func (c *Client) resolver() Resolver {
	if c.Resolver != nil {
		return c.Resolver
	}
	return net.DefaultResolver
}

func (c *Client) dial(ctx context.Context, network, addr string) (net.Conn, error) {
	if c.Dial != nil {
		return c.Dial(ctx, network, addr)
	}
	var d net.Dialer
	return d.DialContext(ctx, network, addr)
}

func (c *Client) timeout() time.Duration {
	if c.Timeout > 0 {
		return c.Timeout
	}
	return defaultTimeout
}

// Record is one record a nameserver served.
type Record struct {
	// Name is the owner, lowercase and without the trailing dot.
	Name string
	TTL  uint32
	// Priority is an MX or SRV record's; it is not part of Value.
	Priority int64
	// Value is the record's data in the form the name.com API uses: an
	// address, a hostname without its trailing dot, "weight port target"
	// for SRV, "flags tag value" for CAA, and for TXT the character-strings
	// joined.
	Value string
}

// Answer is a nameserver's reply to one question.
type Answer struct {
	// NXDomain says the name does not exist.
	NXDomain bool
	// Authoritative says the server claimed authority for the answer.
	Authoritative bool
	// Records are the records of the type asked for, at the name asked for.
	Records []Record
	// CNAME is where the name is an alias to, when it is one and another
	// type was asked for.
	CNAME string
	// Referral is the delegation the server answered with instead: NS
	// records from the authority section, all with the same owner.
	Referral []Record
	// soa is the zone's SOA record when the reply carried one.
	soa *dnsmessage.SOAResource
	// glue holds the addresses in the additional section, by name.
	glue map[string][]netip.Addr
}

// RCodeError is a reply that refused to answer: SERVFAIL, REFUSED and so on.
type RCodeError struct{ RCode dnsmessage.RCode }

func (e *RCodeError) Error() string {
	switch e.RCode {
	case dnsmessage.RCodeRefused:
		return "refused the query (REFUSED)"
	case dnsmessage.RCodeServerFailure:
		return "failed to answer (SERVFAIL)"
	case dnsmessage.RCodeNotImplemented:
		return "does not support the query (NOTIMP)"
	case dnsmessage.RCodeFormatError:
		return "could not read the query (FORMERR)"
	}
	return "answered with error code " + strconv.Itoa(int(e.RCode))
}

// errTimeout is a server that did not answer in time.
var errTimeout = errors.New("did not answer in time")

// errMismatch is a message that does not answer the query sent.
var errMismatch = errors.New("the reply does not match the query")

// ask asks the server at addr one question.
func (c *Client) ask(ctx context.Context, addr netip.Addr, name string, t dnsmessage.Type) (*Answer, error) {
	n, err := dnsmessage.NewName(strings.TrimSuffix(name, ".") + ".")
	if err != nil {
		return nil, fmt.Errorf("%q is not a valid DNS name", name)
	}
	q := dnsmessage.Question{Name: n, Type: t, Class: dnsmessage.ClassINET}
	target := net.JoinHostPort(addr.String(), "53")

	edns := true
	var last error
	for range attempts {
		ans, truncated, err := c.exchange(ctx, "udp", target, q, edns)
		if err == nil && truncated {
			ans, truncated, err = c.exchange(ctx, "tcp", target, q, edns)
			if err == nil && truncated {
				err = errors.New("sent a truncated reply over TCP")
			}
		}
		if err == nil {
			return ans, nil
		}
		last = err
		if ctx.Err() != nil {
			break
		}
		if rc, ok := errors.AsType[*RCodeError](err); ok {
			// A server older than EDNS0 answers FORMERR; ask it plainly.
			if rc.RCode != dnsmessage.RCodeFormatError || !edns {
				break
			}
			edns = false
		}
	}
	return nil, last
}

// exchange sends q once and reads the reply.
func (c *Client) exchange(ctx context.Context, network, target string, q dnsmessage.Question, edns bool) (ans *Answer, truncated bool, err error) {
	ctx, cancel := context.WithTimeout(ctx, c.timeout())
	defer cancel()

	var idBytes [2]byte
	if _, err := rand.Read(idBytes[:]); err != nil {
		return nil, false, err
	}
	id := binary.BigEndian.Uint16(idBytes[:])
	msg, err := buildQuery(id, q, edns)
	if err != nil {
		return nil, false, fmt.Errorf("%q is not a valid DNS name", q.Name.String())
	}

	conn, err := c.dial(ctx, network, target)
	if err != nil {
		return nil, false, netError(ctx, err)
	}
	defer func() { _ = conn.Close() }()
	// Both the timeout and a cancelled ctx end a blocked read.
	stop := context.AfterFunc(ctx, func() { _ = conn.SetDeadline(time.Unix(1, 0)) })
	defer stop()

	if network == "tcp" {
		reply, err := exchangeTCP(conn, msg)
		if err != nil {
			return nil, false, netError(ctx, err)
		}
		return parseReply(reply, id, q)
	}

	if _, err := conn.Write(msg); err != nil {
		return nil, false, netError(ctx, err)
	}
	buf := make([]byte, 4096)
	// A datagram that is not the reply — forged, or late from an earlier
	// query — is skipped, not believed, and the wait goes on.
	for range maxStray {
		n, err := conn.Read(buf)
		if err != nil {
			return nil, false, netError(ctx, err)
		}
		ans, truncated, err := parseReply(buf[:n], id, q)
		if errors.Is(err, errMismatch) {
			continue
		}
		return ans, truncated, err
	}
	return nil, false, errMismatch
}

// exchangeTCP sends msg and reads one reply, each with its two-byte length.
func exchangeTCP(conn net.Conn, msg []byte) ([]byte, error) {
	frame := binary.BigEndian.AppendUint16(nil, uint16(len(msg))) //nolint:gosec // a query is under 512 bytes
	if _, err := conn.Write(append(frame, msg...)); err != nil {
		return nil, err
	}
	var size [2]byte
	if _, err := io.ReadFull(conn, size[:]); err != nil {
		return nil, err
	}
	reply := make([]byte, binary.BigEndian.Uint16(size[:]))
	_, err := io.ReadFull(conn, reply)
	return reply, err
}

// netError is a network failure in words fit for a table cell, without the
// addresses and ports Go's own carry.
func netError(ctx context.Context, err error) error {
	var ne net.Error
	if ctx.Err() != nil || (errors.As(err, &ne) && ne.Timeout()) {
		return errTimeout
	}
	if op, ok := errors.AsType[*net.OpError](err); ok && op.Err != nil {
		err = op.Err
	}
	return fmt.Errorf("could not be reached: %w", err)
}

func buildQuery(id uint16, q dnsmessage.Question, edns bool) ([]byte, error) {
	b := dnsmessage.NewBuilder(nil, dnsmessage.Header{ID: id})
	if err := b.StartQuestions(); err != nil {
		return nil, err
	}
	if err := b.Question(q); err != nil {
		return nil, err
	}
	if edns {
		if err := b.StartAdditionals(); err != nil {
			return nil, err
		}
		var h dnsmessage.ResourceHeader
		if err := h.SetEDNS0(udpSize, dnsmessage.RCodeSuccess, false); err != nil {
			return nil, err
		}
		if err := b.OPTResource(h, dnsmessage.OPTResource{}); err != nil {
			return nil, err
		}
	}
	return b.Finish()
}

// parseReply reads msg as the reply to question q sent with id. It returns
// errMismatch for a message that is not that reply. A truncated reply is
// reported as such without its records, which are incomplete.
func parseReply(msg []byte, id uint16, q dnsmessage.Question) (*Answer, bool, error) {
	var p dnsmessage.Parser
	h, err := p.Start(msg)
	if err != nil || h.ID != id || !h.Response {
		return nil, false, errMismatch
	}
	got, err := p.Question()
	if err != nil || got.Type != q.Type || got.Class != q.Class || !strings.EqualFold(got.Name.String(), q.Name.String()) {
		return nil, false, errMismatch
	}
	if err := p.SkipAllQuestions(); err != nil {
		return nil, false, errMismatch
	}
	if h.RCode != dnsmessage.RCodeSuccess && h.RCode != dnsmessage.RCodeNameError {
		return nil, false, &RCodeError{RCode: h.RCode}
	}
	if h.Truncated {
		return nil, true, nil
	}

	ans := &Answer{NXDomain: h.RCode == dnsmessage.RCodeNameError, Authoritative: h.Authoritative}
	owner := lowerName(q.Name)
	total := 0
	err = each(&total, p.Answer, func(r dnsmessage.Resource) {
		if r.Header.Class != dnsmessage.ClassINET || lowerName(r.Header.Name) != owner {
			return
		}
		switch r.Header.Type {
		case q.Type:
			ans.Records = append(ans.Records, newRecord(r))
			if soa, ok := r.Body.(*dnsmessage.SOAResource); ok {
				ans.soa = soa
			}
		case dnsmessage.TypeCNAME:
			ans.CNAME = newRecord(r).Value
		}
	})
	if err == nil {
		err = each(&total, p.Authority, func(r dnsmessage.Resource) { ans.addAuthority(owner, r) })
	}
	if err != nil {
		return nil, false, fmt.Errorf("sent a malformed reply: %w", err)
	}
	// The additional section only helps: one that cannot be read is ignored.
	_ = each(&total, p.Additional, ans.addGlue)
	return ans, false, nil
}

// addAuthority keeps what is used of the authority section of a reply about
// owner: the SOA, and a delegation of owner or a name above it.
func (a *Answer) addAuthority(owner string, r dnsmessage.Resource) {
	switch b := r.Body.(type) {
	case *dnsmessage.SOAResource:
		if a.soa == nil {
			a.soa = b
		}
	case *dnsmessage.NSResource:
		rec := newRecord(r)
		if (len(a.Referral) == 0 || a.Referral[0].Name == rec.Name) && InZone(owner, rec.Name) {
			a.Referral = append(a.Referral, rec)
		}
	}
}

// addGlue keeps an address from the additional section.
func (a *Answer) addGlue(r dnsmessage.Resource) {
	var addr netip.Addr
	switch b := r.Body.(type) {
	case *dnsmessage.AResource:
		addr = netip.AddrFrom4(b.A)
	case *dnsmessage.AAAAResource:
		addr = netip.AddrFrom16(b.AAAA)
	default:
		return
	}
	if a.glue == nil {
		a.glue = map[string][]netip.Addr{}
	}
	name := lowerName(r.Header.Name)
	a.glue[name] = append(a.glue[name], addr)
}

// each calls f with every resource next returns, up to maxAnswers in all.
func each(total *int, next func() (dnsmessage.Resource, error), f func(dnsmessage.Resource)) error {
	for {
		r, err := next()
		if errors.Is(err, dnsmessage.ErrSectionDone) {
			return nil
		}
		if err != nil {
			return err
		}
		if *total++; *total > maxAnswers {
			return errors.New("too many records")
		}
		f(r)
	}
}

func newRecord(r dnsmessage.Resource) Record {
	rec := Record{Name: lowerName(r.Header.Name), TTL: r.Header.TTL}
	switch b := r.Body.(type) {
	case *dnsmessage.AResource:
		rec.Value = netip.AddrFrom4(b.A).String()
	case *dnsmessage.AAAAResource:
		// net.IP's spelling, which the API's answers are compared in.
		rec.Value = net.IP(b.AAAA[:]).String()
	case *dnsmessage.CNAMEResource:
		rec.Value = hostName(b.CNAME)
	case *dnsmessage.NSResource:
		rec.Value = hostName(b.NS)
	case *dnsmessage.MXResource:
		rec.Priority, rec.Value = int64(b.Pref), hostName(b.MX)
	case *dnsmessage.SRVResource:
		rec.Priority = int64(b.Priority)
		rec.Value = fmt.Sprintf("%d %d %s", b.Weight, b.Port, hostName(b.Target))
	case *dnsmessage.TXTResource:
		rec.Value = strings.Join(b.TXT, "")
	case *dnsmessage.UnknownResource:
		if b.Type == typeCAA {
			rec.Value = caaValue(b.Data)
		}
	}
	return rec
}

// caaValue decodes CAA rdata (RFC 8659): a flags byte, the tag with its
// length, and the value to the end. Malformed rdata is "", which matches no
// record.
func caaValue(d []byte) string {
	if len(d) < 2 || len(d) < 2+int(d[1]) {
		return ""
	}
	tag, value := d[2:2+int(d[1])], d[2+int(d[1]):]
	return fmt.Sprintf("%d %s %s", d[0], tag, value)
}

// lowerName is an owner name for comparison: lowercase, no trailing dot.
func lowerName(n dnsmessage.Name) string {
	return strings.ToLower(strings.TrimSuffix(n.String(), "."))
}

// hostName is a target name as the API writes one: without the trailing dot,
// except the root, which is ".".
func hostName(n dnsmessage.Name) string {
	if s := lowerName(n); s != "" {
		return s
	}
	return "."
}

// InZone reports whether name is zone or a name under it. Both are lowercase
// and without a trailing dot; "" is the root.
func InZone(name, zone string) bool {
	return zone == "" || name == zone || strings.HasSuffix(name, "."+zone)
}
