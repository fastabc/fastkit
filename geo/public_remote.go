package geo

import (
	"net/netip"
	"reflect"
	"strings"
)

// LookupSource provides location and ASN data. Both *DB and *Provider implement it.
type LookupSource interface {
	LookupLocation(netip.Addr) Location
	LookupASN(netip.Addr) ASN
}

// LookupPublicRemote resolves a single public IP or numeric IP:port. It does
// not interpret proxy header lists, CIDRs, zones or hostnames. An absent
// (including typed-nil) ASN source falls back to the city source; a configured
// ASN source that misses does not. If both lookups use the same *Provider they
// read one immutable snapshot. Distinct sources have independent lifecycles.
func LookupPublicRemote(raw string, city, asn LookupSource) (Location, ASN, bool) {
	raw = strings.TrimSpace(raw)
	addr, err := netip.ParseAddr(raw)
	if err != nil {
		ap, e := netip.ParseAddrPort(raw)
		if e != nil {
			return Location{}, ASN{}, false
		}
		addr = ap.Addr()
	}
	if IsNonPublicAddr(addr) {
		return Location{}, ASN{}, false
	}
	addr = addr.Unmap()
	var loc Location
	var number ASN
	if !missingSource(city) {
		effective := city
		if p, ok := city.(*Provider); ok {
			effective = p.Snapshot()
			if other, ok := asn.(*Provider); ok && other == p {
				asn = effective
			}
		}
		loc = effective.LookupLocation(addr)
		if missingSource(asn) {
			asn = effective
		}
	}
	if !missingSource(asn) {
		number = asn.LookupASN(addr)
	}
	return loc, number, !loc.IsZero() || !number.IsZero()
}

func missingSource(s LookupSource) bool {
	if s == nil {
		return true
	}
	v := reflect.ValueOf(s)
	switch v.Kind() {
	case reflect.Chan, reflect.Func, reflect.Map, reflect.Pointer, reflect.Slice:
		return v.IsNil()
	}
	return false
}
