package util

import (
	"reflect"
)

// NilInterface reports whether v is nil or a typed nil (ptr/map/chan/slice/func/unsafe.Pointer).
// Fast-paths avoid reflection for common scalar and slice assignment types.
func NilInterface(v interface{}) bool {
	if v == nil {
		return true
	}
	switch t := v.(type) {
	case string, int, int8, int16, int32, int64,
		uint, uint8, uint16, uint32, uint64,
		float32, float64, bool:
		return false
	case []string:
		return t == nil
	case []int:
		return t == nil
	case []int32:
		return t == nil
	case []int64:
		return t == nil
	case []float64:
		return t == nil
	case []interface{}:
		return t == nil
	}
	rv := reflect.ValueOf(v)
	switch rv.Kind() {
	case reflect.Ptr, reflect.Map, reflect.Chan, reflect.Slice, reflect.Func, reflect.Interface, reflect.UnsafePointer:
		return rv.IsNil()
	}
	return false
}
