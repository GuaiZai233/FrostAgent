package events

import (
	"errors"
	"fmt"
	"reflect"
	"time"
)

// ErrPayload reports that event arguments cannot be isolated safely for each
// listener. Payload content is never included in the error or logs.
var ErrPayload = errors.New("event payload cannot be cloned safely")

const (
	maxPayloadDepth = 128
	maxPayloadNodes = 1 << 20
)

type cloneVisit struct {
	typ    reflect.Type
	ptr    uintptr
	length int
}

type cloneState struct {
	nodes int
	seen  map[cloneVisit]reflect.Value
}

// cloneArgs produces a private deep copy of event arguments. Maps, slices,
// arrays, pointers, interfaces and structs keep their exact Go types. Cyclic
// references resolve to the same cloned value within this copy, while the
// publisher's graph is never retained.
func cloneArgs(args []any) ([]any, error) {
	if args == nil {
		return nil, nil
	}
	state := &cloneState{seen: make(map[cloneVisit]reflect.Value)}
	out := make([]any, len(args))
	for i, arg := range args {
		if arg == nil {
			continue
		}
		value, err := state.value(reflect.ValueOf(arg), 0)
		if err != nil {
			return nil, err
		}
		out[i] = value.Interface()
	}
	return out, nil
}

func (s *cloneState) value(v reflect.Value, depth int) (reflect.Value, error) {
	if !v.IsValid() {
		return v, nil
	}
	if depth > maxPayloadDepth {
		return reflect.Value{}, fmt.Errorf("%w: depth limit", ErrPayload)
	}
	s.nodes++
	if s.nodes > maxPayloadNodes {
		return reflect.Value{}, fmt.Errorf("%w: size limit", ErrPayload)
	}
	// time.Time is an immutable instant value. Copy it without descending into
	// its unexported representation (which includes a shared Location pointer
	// that is never mutated), at every nesting depth.
	if v.Type() == timeType {
		return v, nil
	}
	switch v.Kind() {
	case reflect.Bool,
		reflect.Int, reflect.Int8, reflect.Int16, reflect.Int32, reflect.Int64,
		reflect.Uint, reflect.Uint8, reflect.Uint16, reflect.Uint32, reflect.Uint64, reflect.Uintptr,
		reflect.Float32, reflect.Float64,
		reflect.Complex64, reflect.Complex128,
		reflect.String:
		return v, nil
	case reflect.Interface:
		if v.IsNil() {
			return reflect.Zero(v.Type()), nil
		}
		elem, err := s.value(v.Elem(), depth+1)
		if err != nil {
			return reflect.Value{}, err
		}
		out := reflect.New(v.Type()).Elem()
		if elem.IsValid() {
			out.Set(elem)
		}
		return out, nil
	case reflect.Pointer:
		if v.IsNil() {
			return reflect.Zero(v.Type()), nil
		}
		key := cloneVisit{typ: v.Type(), ptr: v.Pointer()}
		if seen, ok := s.seen[key]; ok {
			return seen, nil
		}
		out := reflect.New(v.Type().Elem())
		if out.Type() != v.Type() {
			// Preserve a defined pointer type (for example type Number *int)
			// while still allocating a fresh, isolated element.
			out = out.Convert(v.Type())
		}
		s.seen[key] = out
		elem, err := s.value(v.Elem(), depth+1)
		if err != nil {
			return reflect.Value{}, err
		}
		if elem.IsValid() {
			out.Elem().Set(elem)
		}
		return out, nil
	case reflect.Map:
		if v.IsNil() {
			return reflect.Zero(v.Type()), nil
		}
		key := cloneVisit{typ: v.Type(), ptr: v.Pointer()}
		if seen, ok := s.seen[key]; ok {
			return seen, nil
		}
		out := reflect.MakeMapWithSize(v.Type(), v.Len())
		s.seen[key] = out
		iter := v.MapRange()
		for iter.Next() {
			cloneKey, err := s.value(iter.Key(), depth+1)
			if err != nil {
				return reflect.Value{}, err
			}
			cloneValue, err := s.value(iter.Value(), depth+1)
			if err != nil {
				return reflect.Value{}, err
			}
			out.SetMapIndex(cloneKey, cloneValue)
		}
		return out, nil
	case reflect.Slice:
		if v.IsNil() {
			return reflect.Zero(v.Type()), nil
		}
		if v.Type().Elem().Kind() == reflect.Uint8 {
			out := reflect.MakeSlice(v.Type(), v.Len(), v.Len())
			reflect.Copy(out, v)
			return out, nil
		}
		key := cloneVisit{typ: v.Type(), ptr: v.Pointer(), length: v.Len()}
		if seen, ok := s.seen[key]; ok {
			return seen, nil
		}
		out := reflect.MakeSlice(v.Type(), v.Len(), v.Len())
		s.seen[key] = out
		for i := 0; i < v.Len(); i++ {
			elem, err := s.value(v.Index(i), depth+1)
			if err != nil {
				return reflect.Value{}, err
			}
			if elem.IsValid() {
				out.Index(i).Set(elem)
			}
		}
		return out, nil
	case reflect.Array:
		out := reflect.New(v.Type()).Elem()
		for i := 0; i < v.Len(); i++ {
			elem, err := s.value(v.Index(i), depth+1)
			if err != nil {
				return reflect.Value{}, err
			}
			if elem.IsValid() {
				out.Index(i).Set(elem)
			}
		}
		return out, nil
	case reflect.Struct:
		out := reflect.New(v.Type()).Elem()
		out.Set(v)
		for i := 0; i < v.NumField(); i++ {
			field := v.Type().Field(i)
			value := v.Field(i)
			if !field.IsExported() {
				if !shallowSafe(field.Type) {
					return reflect.Value{}, fmt.Errorf("%w: unexported mutable field", ErrPayload)
				}
				continue
			}
			if !value.CanInterface() {
				if !shallowSafe(field.Type) {
					return reflect.Value{}, fmt.Errorf("%w: inaccessible mutable field", ErrPayload)
				}
				continue
			}
			cloned, err := s.value(value, depth+1)
			if err != nil {
				return reflect.Value{}, err
			}
			if cloned.IsValid() {
				out.Field(i).Set(cloned)
			}
		}
		return out, nil
	default:
		// Channels, functions and unsafe pointers cannot be isolated.
		return reflect.Value{}, fmt.Errorf("%w: unsupported %s", ErrPayload, v.Kind())
	}
}

var timeType = reflect.TypeOf(time.Time{})

func shallowSafe(t reflect.Type) bool {
	if t == timeType {
		return true // immutable instant; its location pointer is never mutated
	}
	switch t.Kind() {
	case reflect.Bool,
		reflect.Int, reflect.Int8, reflect.Int16, reflect.Int32, reflect.Int64,
		reflect.Uint, reflect.Uint8, reflect.Uint16, reflect.Uint32, reflect.Uint64, reflect.Uintptr,
		reflect.Float32, reflect.Float64,
		reflect.Complex64, reflect.Complex128,
		reflect.String:
		return true
	case reflect.Array:
		return shallowSafe(t.Elem())
	case reflect.Struct:
		for i := 0; i < t.NumField(); i++ {
			if !shallowSafe(t.Field(i).Type) {
				return false
			}
		}
		return true
	default:
		return false
	}
}
