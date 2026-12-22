package dnsquery

import (
	"testing"

	"golang.org/x/net/dns/dnsmessage"
)

// FuzzParseReply feeds a reply's bytes to the parser: whatever a nameserver
// sends, it must not panic, nor return more records than the bound.
func FuzzParseReply(f *testing.F) {
	q := dnsmessage.Question{Name: dnsmessage.MustNewName("example.com."), Type: typeCAA, Class: dnsmessage.ClassINET}
	m := dnsmessage.Message{
		Header:    dnsmessage.Header{ID: 7, Response: true, Authoritative: true},
		Questions: []dnsmessage.Question{q},
		Answers: []dnsmessage.Resource{{
			Header: dnsmessage.ResourceHeader{Name: q.Name, Class: q.Class, TTL: 60},
			Body:   &dnsmessage.UnknownResource{Type: typeCAA, Data: []byte("\x00\x05issueca.example")},
		}},
	}
	seed, err := m.Pack()
	if err != nil {
		f.Fatal(err)
	}
	f.Add(seed)
	f.Add(seed[:len(seed)-3])
	f.Fuzz(func(t *testing.T, b []byte) {
		ans, _, err := parseReply(b, 7, q)
		if err == nil && ans != nil && len(ans.Records)+len(ans.Referral) > maxAnswers {
			t.Errorf("%d records kept", len(ans.Records))
		}
	})
}

func TestCAAValue_Malformed(t *testing.T) {
	for _, d := range []string{"", "\x00", "\x00\x09issue"} {
		if got := caaValue([]byte(d)); got != "" {
			t.Errorf("caaValue(%q) = %q, want nothing", d, got)
		}
	}
}
