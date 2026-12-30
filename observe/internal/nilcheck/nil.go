// Package nilcheck recognizes missing values at observe adapter boundaries.
package nilcheck

import "reflect"

// Missing recognizes a nil interface and all typed nil values.
func Missing(v any) bool {
	if v == nil {
		return true
	}
	switch x := reflect.ValueOf(v); x.Kind() {
	case reflect.Chan, reflect.Func, reflect.Map, reflect.Pointer, reflect.Interface, reflect.Slice:
		return x.IsNil()
	}
	return false
}
