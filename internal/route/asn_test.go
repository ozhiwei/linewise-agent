package route

import (
	"context"
	"net"
	"slices"
	"testing"

	"linewise/internal/wire"
)

func TestFillLooksUpOriginASAndLine(t *testing.T) {
	asked := map[string]int{}
	a := &ASN{LookupTXT: func(_ context.Context, name string) ([]string, error) {
		asked[name]++
		switch name {
		case "1.1.168.192.origin.asn.cymru.com", "1.0.0.10.origin.asn.cymru.com":
			t.Errorf("私有地址不该查: %s", name)
		case "2.113.0.203.origin.asn.cymru.com":
			return []string{"4837 9929 | 203.0.113.0/24 | CN | apnic | 2000-01-01"}, nil
		case "9.100.51.198.origin.asn.cymru.com":
			return []string{"20473 | 198.51.100.0/24 | US | arin | 2010-01-01"}, nil
		}
		return nil, &net.DNSError{Err: "no such host", Name: name, IsNotFound: true}
	}}
	r := wire.Route{IP: "198.51.100.9", Hops: []wire.Hop{
		{IP: "192.168.1.1"}, {IP: "10.0.0.1"}, {IP: "", RTT: -1}, {IP: "203.0.113.2"}, {IP: "198.51.100.9"}}}
	a.Fill(context.Background(), &r)
	if got := []string{r.Hops[0].AS, r.Hops[3].AS, r.Hops[4].AS}; !slices.Equal(got, []string{"", "AS4837", "AS20473"}) {
		t.Fatalf("AS = %v", got)
	}
	if !slices.Equal(r.Line, []string{"4837", "20473"}) {
		t.Fatalf("Line = %v", r.Line)
	}
	a.Fill(context.Background(), &r)
	if asked["2.113.0.203.origin.asn.cymru.com"] != 1 {
		t.Fatalf("同一个 IP 应只查一次: %v", asked)
	}
}
