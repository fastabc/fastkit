package jsonx

import (
	"encoding/json"
	"reflect"
	"slices"
	"strings"
	"unicode"
)

var unmarshalerType = reflect.TypeFor[json.Unmarshaler]()

// destination describes the Go schema at a JSON value. A value is retained
// only while walking a caller-owned destination, for interfaces containing a
// concrete non-nil pointer and reusable slice elements. No reflection calls
// invoke user code or allocate/modify destination fields.
type destination struct {
	typ reflect.Type
	val reflect.Value
}

// needsDestinationInspection avoids schema walks in exact/allow mode for
// fresh ordinary destinations. Initialized values may reuse concrete
// pointers, and a named pointer type can contain a recursive pointer alias
// even when its value is nil. Neither case may enter an unresolved cycle.
func needsDestinationInspection(v reflect.Value) bool {
	if !v.IsZero() {
		return true
	}
	seen := make(map[reflect.Type]bool)
	var mayAlias func(reflect.Type) bool
	mayAlias = func(t reflect.Type) bool {
		kind := t.Kind()
		// Ordinary pointer chains cannot loop without encountering a
		// named pointer or passing through another aggregate type.
		for kind == reflect.Pointer {
			if t.Name() != "" {
				return true
			}
			t = t.Elem()
			kind = t.Kind()
		}
		switch kind {
		case reflect.Struct, reflect.Array, reflect.Slice, reflect.Map:
			if seen[t] {
				return false
			}
			seen[t] = true
		default:
			return false
		}
		if kind != reflect.Struct {
			return mayAlias(t.Elem())
		}
		for i := 0; i < t.NumField(); i++ {
			if mayAlias(t.Field(i).Type) {
				return true
			}
		}
		return false
	}
	return mayAlias(v.Type())
}

func (d destination) normalized() (destination, error) {
	// Avoid loops in self-referential pointer/interface destination values.
	// A legal long pointer chain must never lose the struct-fold policy at
	// an arbitrary cutoff. Track actual pointer identity (or the type of an
	// absent pointer); any unresolved cycle fails closed.
	type visit struct {
		typ reflect.Type
		ptr uintptr
	}
	seen := make(map[visit]struct{})
	for d.typ != nil {
		if d.typ.Implements(unmarshalerType) || (d.typ.Kind() != reflect.Pointer && reflect.PointerTo(d.typ).Implements(unmarshalerType)) {
			return destination{}, nil // manually decoded/RawMessage: opaque schema
		}
		switch d.typ.Kind() {
		case reflect.Pointer:
			var ptr uintptr
			if d.val.IsValid() && !d.val.IsNil() {
				ptr = d.val.Pointer()
			}
			key := visit{d.typ, ptr}
			if _, ok := seen[key]; ok {
				return destination{}, ErrInvalidDestination
			}
			seen[key] = struct{}{}
			d.typ = d.typ.Elem()
			if d.val.IsValid() {
				d.val = d.val.Elem()
			}
		case reflect.Interface:
			if !d.val.IsValid() || d.val.IsNil() {
				return destination{}, nil
			}
			v := d.val.Elem()
			if v.Kind() != reflect.Pointer || v.IsNil() {
				return destination{}, nil // encoding/json uses a generic JSON value
			}
			d = destination{typ: v.Type(), val: v}
		default:
			return d, nil
		}
	}
	return destination{}, nil
}

func (d destination) index(i int) destination {
	if d.typ == nil || (d.typ.Kind() != reflect.Array && d.typ.Kind() != reflect.Slice) {
		return destination{}
	}
	child := destination{typ: d.typ.Elem()}
	if d.val.IsValid() {
		if i < d.val.Len() {
			child.val = d.val.Index(i)
		} else if d.val.Kind() == reflect.Slice && i < d.val.Cap() {
			// encoding/json may extend a slice within its existing capacity.
			child.val = d.val.Slice(0, d.val.Cap()).Index(i)
		}
	}
	return child
}

func (d destination) member(fields structFields, name, folded string) destination {
	if d.typ == nil {
		return destination{}
	}
	switch d.typ.Kind() {
	case reflect.Map:
		return destination{typ: d.typ.Elem()}
	case reflect.Struct:
		field, ok := fields.exact[name]
		if !ok {
			if folded == "" {
				folded = foldKey(name)
			}
			field, ok = fields.folded[folded]
		}
		if !ok {
			return destination{}
		}
		value := d.val
		for _, i := range field.index {
			if !value.IsValid() {
				break
			}
			if value.Kind() == reflect.Pointer {
				value = value.Elem()
			}
			if value.IsValid() {
				value = value.Field(i)
			}
		}
		return destination{typ: field.typ, val: value}
	}
	return destination{}
}

type jsonField struct {
	name   string
	typ    reflect.Type
	index  []int
	tagged bool
}

type structFields struct {
	exact  map[string]jsonField
	folded map[string]jsonField
}

// jsonFields discovers fields using the documented encoding/json visibility
// and anonymous-field dominance rules. Exact names win over folded fallback;
// equally ranked conflicting fields are ignored rather than guessed. This is
// used only to select a child duplicate policy; encoding/json still decides
// all field decoding, type validity and unknown-field acceptance.
func jsonFields(t reflect.Type) structFields {
	type embedded struct {
		typ   reflect.Type
		index []int
	}
	level := []embedded{{typ: t}}
	counts := map[reflect.Type]int{t: 1}
	visited := make(map[reflect.Type]bool)
	var candidates []jsonField
	for len(level) > 0 {
		var next []embedded
		nextCounts := make(map[reflect.Type]int)
		for _, parent := range level {
			if visited[parent.typ] {
				continue
			}
			visited[parent.typ] = true
			for i := 0; i < parent.typ.NumField(); i++ {
				f := parent.typ.Field(i)
				childType := f.Type
				if childType.Kind() == reflect.Pointer && childType.Name() == "" {
					childType = childType.Elem()
				}
				if !f.IsExported() && (!f.Anonymous || childType.Kind() != reflect.Struct) {
					continue
				}
				tag := f.Tag.Get("json")
				if tag == "-" {
					continue
				}
				name, _, _ := strings.Cut(tag, ",")
				if !validTag(name) {
					name = ""
				}
				index := append(slices.Clone(parent.index), i)
				if name == "" && f.Anonymous && childType.Kind() == reflect.Struct {
					nextCounts[childType]++
					if nextCounts[childType] == 1 {
						next = append(next, embedded{childType, index})
					}
					continue
				}
				tagged := name != ""
				if name == "" {
					name = f.Name
				}
				candidate := jsonField{name, f.Type, index, tagged}
				candidates = append(candidates, candidate)
				if counts[parent.typ] > 1 {
					candidates = append(candidates, candidate) // same-rank ambiguity
				}
			}
		}
		level, counts = next, nextCounts
	}
	// For each name choose the shallowest field, preferring explicit tags
	// among fields at equal depth. A tie at that rank is ambiguous.
	slices.SortFunc(candidates, func(a, b jsonField) int {
		if c := strings.Compare(a.name, b.name); c != 0 {
			return c
		}
		if len(a.index) != len(b.index) {
			return len(a.index) - len(b.index)
		}
		if a.tagged != b.tagged {
			if a.tagged {
				return -1
			}
			return 1
		}
		return slices.Compare(a.index, b.index)
	})
	fields := structFields{make(map[string]jsonField), make(map[string]jsonField)}
	var selected []jsonField
	for start := 0; start < len(candidates); {
		end := start + 1
		first := candidates[start]
		for end < len(candidates) && candidates[end].name == first.name {
			end++
		}
		if end == start+1 || len(first.index) != len(candidates[start+1].index) || first.tagged != candidates[start+1].tagged {
			fields.exact[first.name] = first
			selected = append(selected, first)
		}
		start = end
	}
	// The standard decoder chooses the first field in index order for names
	// that have no exact match but do have a folded match.
	slices.SortFunc(selected, func(a, b jsonField) int { return slices.Compare(a.index, b.index) })
	for _, field := range selected {
		folded := foldKey(field.name)
		if _, ok := fields.folded[folded]; !ok {
			fields.folded[folded] = field
		}
	}
	return fields
}

func validTag(s string) bool {
	if s == "" {
		return false
	}
	for _, r := range s {
		if !unicode.IsLetter(r) && !unicode.IsDigit(r) && !strings.ContainsRune("!#$%&()*+-./:;<=>?@[]^_{|}~ ", r) {
			return false
		}
	}
	return true
}
