package geo

import (
	"bytes"
	"math"
	"net/netip"
	"strings"
)

func (r *mmdbReader) readLocalizedName(off, depth int) (string, int) {
	var en, zhCN, zh, firstKey, firstVal []byte
	next, err := r.readMapIter(off, depth, func(lang []byte, valOff int) (int, error) {
		val, n, verr := r.stringBytes(valOff, depth+1)
		if verr != nil {
			return 0, verr
		}
		val = bytes.TrimSpace(val)
		if len(val) == 0 {
			return n, nil
		}
		switch string(lang) {
		case "en":
			en = val
		case "zh-CN":
			zhCN = val
		case "zh":
			zh = val
		}
		if len(firstKey) == 0 || bytes.Compare(lang, firstKey) < 0 {
			firstKey = lang
			firstVal = val
		}
		return n, nil
	})
	if err != nil {
		return "", next
	}
	for _, pick := range [][]byte{en, zhCN, zh, firstVal} {
		if len(pick) != 0 {
			return string(pick), next
		}
	}
	return "", next
}

func (r *mmdbReader) readEntity(off, depth int, withName bool) (iso []byte, name string, next int) {
	next, err := r.readMapIter(off, depth, func(key []byte, valOff int) (int, error) {
		switch string(key) {
		case "iso_code":
			if v, n, err := r.stringBytes(valOff, depth+1); err == nil {
				iso = bytes.TrimSpace(v)
				return n, nil
			}
		case "names":
			if withName {
				var n int
				name, n = r.readLocalizedName(valOff, depth+1)
				return n, nil
			}
		}
		return 0, nil
	})
	if err != nil {
		return nil, "", 0
	}
	return iso, name, next
}

func (r *mmdbReader) lookupLocation(addr netip.Addr) Location {
	off, ok := r.lookupDataOffset(addr)
	if !ok {
		return Location{}
	}
	var loc Location
	var regISO, regName, flatCC, flatCountry, flatRegion, flatCity string
	_, err := r.readMapIter(off, 0, func(key []byte, valOff int) (int, error) {
		switch string(key) {
		case "country":
			iso, name, n := r.readEntity(valOff, 1, true)
			loc.CountryCode = strings.ToUpper(string(iso))
			loc.Country = name
			return n, nil
		case "registered_country":
			iso, name, n := r.readEntity(valOff, 1, true)
			regISO = strings.ToUpper(string(iso))
			regName = name
			return n, nil
		case "subdivisions":
			typ, size, payload, _, _, err := r.deref(valOff, 1)
			if err == nil && typ == mmdbTypeArray && size > 0 {
				iso, name, _ := r.readEntity(payload, 2, true)
				if name != "" {
					loc.Region = name
				} else if len(iso) != 0 {
					loc.Region = string(iso)
				}
			}
		case "city":
			typ, _, _, _, _, err := r.deref(valOff, 1)
			if err != nil {
				return 0, err
			}
			switch typ {
			case mmdbTypeString:
				if v, n, serr := r.readStringAt(valOff, 1); serr == nil {
					flatCity = strings.TrimSpace(v)
					return n, nil
				}
			case mmdbTypeMap:
				var n int
				_, loc.City, n = r.readEntity(valOff, 1, true)
				return n, nil
			}
		case "country_code":
			if v, n, serr := r.readStringAt(valOff, 1); serr == nil {
				flatCC = strings.ToUpper(strings.TrimSpace(v))
				return n, nil
			}
		case "country_name":
			if v, n, serr := r.readStringAt(valOff, 1); serr == nil {
				flatCountry = strings.TrimSpace(v)
				return n, nil
			}
		case "state1":
			if v, n, serr := r.readStringAt(valOff, 1); serr == nil {
				flatRegion = strings.TrimSpace(v)
				return n, nil
			}
		}
		return 0, nil
	})
	if err != nil {
		return Location{}
	}
	if loc.CountryCode == "" {
		loc.CountryCode = firstNonEmpty(regISO, flatCC)
	}
	if loc.Country == "" {
		loc.Country = firstNonEmpty(regName, flatCountry)
	}
	if loc.Region == "" {
		loc.Region = flatRegion
	}
	if loc.City == "" {
		loc.City = flatCity
	}
	return loc
}

func (r *mmdbReader) lookupCountry(addr netip.Addr) string {
	off, ok := r.lookupDataOffset(addr)
	if !ok {
		return ""
	}
	var primary, reg, flat []byte
	_, err := r.readMapIter(off, 0, func(key []byte, valOff int) (int, error) {
		var n int
		switch string(key) {
		case "country":
			primary, _, n = r.readEntity(valOff, 1, false)
		case "registered_country":
			reg, _, n = r.readEntity(valOff, 1, false)
		case "country_code":
			if v, next, serr := r.stringBytes(valOff, 1); serr == nil {
				flat, n = bytes.TrimSpace(v), next
			}
		}
		return n, nil
	})
	if err == nil {
		for _, code := range [][]byte{primary, reg, flat} {
			if len(code) != 0 {
				return strings.ToUpper(string(code))
			}
		}
	}
	return ""
}

func (r *mmdbReader) lookupASN(addr netip.Addr) ASN {
	off, ok := r.lookupDataOffset(addr)
	if !ok {
		return ASN{}
	}
	var asn ASN
	var flatName string
	_, err := r.readMapIter(off, 0, func(key []byte, valOff int) (int, error) {
		switch string(key) {
		case "autonomous_system_number", "asn":
			v, n, uerr := r.readUintAt(valOff, 1, math.MaxUint32)
			if uerr != nil {
				return 0, uerr
			}
			if asn.Number == 0 {
				asn.Number = uint32(v)
			}
			return n, nil
		case "autonomous_system_organization", "org":
			if v, n, serr := r.readStringAt(valOff, 1); serr == nil && asn.Org == "" {
				asn.Org = strings.TrimSpace(v)
				return n, nil
			}
		case "name":
			if v, n, serr := r.readStringAt(valOff, 1); serr == nil {
				flatName = strings.TrimSpace(v)
				return n, nil
			}
		}
		return 0, nil
	})
	if err != nil {
		return ASN{}
	}
	if asn.Org == "" {
		asn.Org = flatName
	}
	return asn
}

func firstNonEmpty(vals ...string) string {
	for _, v := range vals {
		if v != "" {
			return v
		}
	}
	return ""
}
