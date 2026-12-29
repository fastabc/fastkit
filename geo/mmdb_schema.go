package geo

import (
	"net/netip"
	"strings"
)

func (r *mmdbReader) readLocalizedName(off, depth int) string {
	var en, zhCN, zh, firstKey, firstVal string
	_, err := r.readMapIter(off, depth, func(lang string, valOff int) error {
		val, _, verr := r.readStringAt(valOff, depth+1)
		if verr != nil {
			return nil
		}
		val = strings.TrimSpace(val)
		if val == "" {
			return nil
		}
		switch lang {
		case "en":
			en = val
		case "zh-CN":
			zhCN = val
		case "zh":
			zh = val
		}
		if firstKey == "" || lang < firstKey {
			firstKey = lang
			firstVal = val
		}
		return nil
	})
	if err != nil {
		return ""
	}
	for _, pick := range []string{en, zhCN, zh, firstVal} {
		if pick != "" {
			return pick
		}
	}
	return ""
}

func (r *mmdbReader) readEntity(off, depth int) (iso, name string) {
	_, _ = r.readMapIter(off, depth, func(key string, valOff int) error {
		switch key {
		case "iso_code":
			if v, _, err := r.readStringAt(valOff, depth+1); err == nil {
				iso = strings.TrimSpace(v)
			}
		case "names":
			name = r.readLocalizedName(valOff, depth+1)
		}
		return nil
	})
	return iso, name
}

func (r *mmdbReader) lookupLocation(addr netip.Addr) Location {
	off, ok := r.lookupDataOffset(addr)
	if !ok {
		return Location{}
	}
	var loc Location
	var regISO, regName, flatCC, flatCountry, flatRegion, flatCity string
	_, err := r.readMapIter(off, 0, func(key string, valOff int) error {
		switch key {
		case "country":
			iso, name := r.readEntity(valOff, 1)
			loc.CountryCode = strings.ToUpper(iso)
			loc.Country = name
		case "registered_country":
			iso, name := r.readEntity(valOff, 1)
			regISO = strings.ToUpper(iso)
			regName = name
		case "subdivisions":
			typ, size, payload, _, _, err := r.deref(valOff, 1)
			if err == nil && typ == mmdbTypeArray && size > 0 {
				iso, name := r.readEntity(payload, 2)
				if name != "" {
					loc.Region = name
				} else if iso != "" {
					loc.Region = iso
				}
			}
		case "city":
			typ, _, _, _, _, err := r.deref(valOff, 1)
			if err != nil {
				return nil
			}
			if typ == mmdbTypeString {
				if v, _, serr := r.readStringAt(valOff, 1); serr == nil {
					flatCity = strings.TrimSpace(v)
				}
			} else if typ == mmdbTypeMap {
				_, loc.City = r.readEntity(valOff, 1)
			}
		case "country_code":
			if v, _, serr := r.readStringAt(valOff, 1); serr == nil {
				flatCC = strings.ToUpper(strings.TrimSpace(v))
			}
		case "country_name":
			if v, _, serr := r.readStringAt(valOff, 1); serr == nil {
				flatCountry = strings.TrimSpace(v)
			}
		case "state1":
			if v, _, serr := r.readStringAt(valOff, 1); serr == nil {
				flatRegion = strings.TrimSpace(v)
			}
		}
		return nil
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
	var primary, reg, flat string
	_, err := r.readMapIter(off, 0, func(key string, valOff int) error {
		switch key {
		case "country":
			iso, _ := r.readEntity(valOff, 1)
			primary = strings.ToUpper(iso)
		case "registered_country":
			iso, _ := r.readEntity(valOff, 1)
			reg = strings.ToUpper(iso)
		case "country_code":
			if v, _, serr := r.readStringAt(valOff, 1); serr == nil {
				flat = strings.ToUpper(strings.TrimSpace(v))
			}
		}
		return nil
	})
	if err != nil {
		return ""
	}
	return firstNonEmpty(primary, reg, flat)
}

func (r *mmdbReader) lookupASN(addr netip.Addr) ASN {
	off, ok := r.lookupDataOffset(addr)
	if !ok {
		return ASN{}
	}
	var asn ASN
	var flatName string
	_, err := r.readMapIter(off, 0, func(key string, valOff int) error {
		switch key {
		case "autonomous_system_number", "asn":
			if v, _, uerr := r.readUintAt(valOff, 1); uerr == nil && asn.Number == 0 {
				asn.Number = uint32(v)
			}
		case "autonomous_system_organization", "org":
			if v, _, serr := r.readStringAt(valOff, 1); serr == nil && asn.Org == "" {
				asn.Org = strings.TrimSpace(v)
			}
		case "name":
			if v, _, serr := r.readStringAt(valOff, 1); serr == nil {
				flatName = strings.TrimSpace(v)
			}
		}
		return nil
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
