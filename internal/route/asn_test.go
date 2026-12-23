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

// IPv6 跳按 nibble 倒序查 origin6.asn.cymru.com；唯一本地、链路本地、回环等不查；查过的同样记住。
func TestFillLooksUpIPv6OriginAS(t *testing.T) {
	const google = "8.8.8.8.0.0.0.0.0.0.0.0.0.0.0.0.0.0.0.0.0.6.8.4.0.6.8.4.1.0.0.2.origin6.asn.cymru.com"
	const unicom = "1.0.0.0.0.0.0.0.0.0.0.0.0.0.0.0.0.0.0.0.0.0.0.0.7.0.2.8.8.0.4.2.origin6.asn.cymru.com"
	asked := map[string]int{}
	a := &ASN{LookupTXT: func(_ context.Context, name string) ([]string, error) {
		asked[name]++
		switch name {
		case google:
			return []string{"15169 | 2001:4860::/32 | US | arin | 2005-03-14"}, nil
		case unicom:
			return []string{"4837 | 2408:8000::/20 | CN | apnic | 2012-01-01"}, nil
		}
		t.Errorf("不该查: %s", name)
		return nil, &net.DNSError{Err: "no such host", Name: name, IsNotFound: true}
	}}
	r := wire.Route{IP: "2001:4860:4860::8888", Hops: []wire.Hop{
		{IP: "fd12:3456::1"}, {IP: "fe80::1"}, {IP: "::1"}, {IP: "ff02::1"}, {IP: "", RTT: -1},
		{IP: "2408:8207::1"}, {IP: "2001:4860:4860::8888"}}}
	a.Fill(context.Background(), &r)
	var got []string
	for _, h := range r.Hops {
		got = append(got, h.AS)
	}
	if !slices.Equal(got, []string{"", "", "", "", "", "AS4837", "AS15169"}) {
		t.Fatalf("AS = %v", got)
	}
	if !slices.Equal(r.Line, []string{"4837", "15169"}) {
		t.Fatalf("Line = %v", r.Line)
	}
	a.Fill(context.Background(), &r)
	if asked[google] != 1 || asked[unicom] != 1 {
		t.Fatalf("同一个 IP 应只查一次: %v", asked)
	}
}
