package geo

import (
	"net/netip"
	"testing"
)

type sampleLookup struct {
	location Location
	asn      ASN
	seen     netip.Addr
}

func (s *sampleLookup) LookupLocation(a netip.Addr) Location { s.seen = a; return s.location }
func (s *sampleLookup) LookupASN(a netip.Addr) ASN           { s.seen = a; return s.asn }
func TestPublicRemote(t *testing.T) {
	city := &sampleLookup{location: Location{CountryCode: "US"}, asn: ASN{Number: 1}}
	independent := &sampleLookup{asn: ASN{Number: 2}}
	var typedNil *sampleLookup
	for _, tc := range []struct {
		ip   string
		c, a LookupSource
		cc   string
		asn  uint32
		ok   bool
	}{
		{"8.8.8.8:443", city, typedNil, "US", 1, true}, {"[2606:4700::1]:443", city, independent, "US", 2, true},
		{"8.8.8.8", city, &sampleLookup{}, "US", 0, true}, {"8.8.8.8", nil, independent, "", 2, true}, {"8.8.8.8", typedNil, (*Provider)(nil), "", 0, false},
	} {
		l, a, ok := LookupPublicRemote(tc.ip, tc.c, tc.a)
		if l.CountryCode != tc.cc || a.Number != tc.asn || ok != tc.ok {
			t.Errorf("%s: %+v %+v %v", tc.ip, l, a, ok)
		}
	}
	for _, bad := range []string{"", "8.8.8.8/32", "8.8.8.8,1.1.1.1", "8.8.8.8:443,1.1.1.1", "[2606:4700::1%en0]:443", "127.0.0.1", "203.0.113.1", "::ffff:10.1.2.3", "8.8.8.8:xyz"} {
		if _, _, ok := LookupPublicRemote(bad, city, independent); ok {
			t.Errorf("accepted %s", bad)
		}
	}
	if _, _, ok := LookupPublicRemote("::ffff:8.8.8.8", city, nil); !ok || !city.seen.Is4() {
		t.Fatal("mapped IPv4 not canonical")
	}
}
