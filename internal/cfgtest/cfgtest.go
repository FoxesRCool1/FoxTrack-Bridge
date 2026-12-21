// Package cfgtest holds reflection helpers for tests that must cover every
// field of a struct without a hand-kept field list: fill each exported field
// with a non-zero value, compare two values field by field, find memory two
// values share, and report which top-level fields differ. A field added to
// config.Config tomorrow is covered with no change here.
package cfgtest

import (
	"fmt"
	"reflect"
	"sort"
	"strings"
)

// Filler sets every exported field of a value, at every depth, to a distinct
// non-zero value. A Filler with the same seed always produces the same data.
type Filler struct{ n int }

// NewFiller returns a Filler whose values start at seed.
func NewFiller(seed int) *Filler { return &Filler{n: seed} }

func (f *Filler) next() int { f.n++; return f.n }

// Fill writes non-zero data into v, which must be addressable. Existing
// pointers, slices and maps are written through (so a copy that shares memory
// with the original shows up as a change to it); nil ones are allocated.
func (f *Filler) Fill(v reflect.Value, path string) {
	switch v.Kind() {
	case reflect.Pointer:
		if v.IsNil() {
			v.Set(reflect.New(v.Type().Elem()))
		}
		f.Fill(v.Elem(), path)
	case reflect.Struct:
		for i := 0; i < v.NumField(); i++ {
			sf := v.Type().Field(i)
			if !sf.IsExported() {
				continue
			}
			f.Fill(v.Field(i), path+"."+sf.Name)
		}
	case reflect.Slice:
		if v.IsNil() || v.Len() == 0 {
			v.Set(reflect.MakeSlice(v.Type(), 2, 2))
		}
		for i := 0; i < v.Len(); i++ {
			f.Fill(v.Index(i), fmt.Sprintf("%s[%d]", path, i))
		}
	case reflect.Map:
		if v.IsNil() {
			v.Set(reflect.MakeMap(v.Type()))
		}
		for i := 0; i < 2; i++ {
			k := reflect.New(v.Type().Key()).Elem()
			f.Fill(k, path+"{key}")
			e := reflect.New(v.Type().Elem()).Elem()
			f.Fill(e, path+"{val}")
			v.SetMapIndex(k, e)
		}
	case reflect.String:
		v.SetString(fmt.Sprintf("v%d-%s", f.next(), lastName(path)))
	case reflect.Bool:
		v.SetBool(true)
	case reflect.Int, reflect.Int8, reflect.Int16, reflect.Int32, reflect.Int64:
		v.SetInt(int64(f.next()))
	case reflect.Uint, reflect.Uint8, reflect.Uint16, reflect.Uint32, reflect.Uint64:
		v.SetUint(uint64(f.next()))
	case reflect.Float32, reflect.Float64:
		v.SetFloat(float64(f.next()) + 0.5)
	default:
		panic("cfgtest: cannot fill " + path + " of kind " + v.Kind().String())
	}
}

func lastName(path string) string {
	if i := strings.LastIndexAny(path, ".]}"); i >= 0 {
		return path[i+1:]
	}
	return path
}

// Diff lists the paths where a and b differ, looking only at exported fields
// (unexported bookkeeping such as a save generation is not data). A nil and an
// empty slice or map are the same, as they are on disk.
func Diff(a, b any) []string {
	var out []string
	diff(reflect.ValueOf(a), reflect.ValueOf(b), "", &out)
	return out
}

func diff(a, b reflect.Value, path string, out *[]string) {
	if a.Kind() != b.Kind() {
		*out = append(*out, path+" (kind)")
		return
	}
	switch a.Kind() {
	case reflect.Pointer:
		if a.IsNil() || b.IsNil() {
			if a.IsNil() != b.IsNil() {
				*out = append(*out, path)
			}
			return
		}
		diff(a.Elem(), b.Elem(), path, out)
	case reflect.Struct:
		for i := 0; i < a.NumField(); i++ {
			sf := a.Type().Field(i)
			if !sf.IsExported() {
				continue
			}
			diff(a.Field(i), b.Field(i), path+"."+sf.Name, out)
		}
	case reflect.Slice:
		if a.Len() != b.Len() {
			*out = append(*out, path+" (length)")
			return
		}
		for i := 0; i < a.Len(); i++ {
			diff(a.Index(i), b.Index(i), fmt.Sprintf("%s[%d]", path, i), out)
		}
	case reflect.Map:
		if a.Len() != b.Len() {
			*out = append(*out, path+" (length)")
			return
		}
		for _, k := range a.MapKeys() {
			bv := b.MapIndex(k)
			if !bv.IsValid() {
				*out = append(*out, fmt.Sprintf("%s[%v] (missing)", path, k))
				continue
			}
			diff(a.MapIndex(k), bv, fmt.Sprintf("%s[%v]", path, k), out)
		}
	default:
		if !reflect.DeepEqual(a.Interface(), b.Interface()) {
			*out = append(*out, path)
		}
	}
}

// TopLevelChanged returns the names of the exported top-level fields of the
// two structs (pointers to them) that differ, sorted.
func TopLevelChanged(a, b any) []string {
	av, bv := reflect.ValueOf(a).Elem(), reflect.ValueOf(b).Elem()
	var names []string
	for i := 0; i < av.NumField(); i++ {
		sf := av.Type().Field(i)
		if !sf.IsExported() {
			continue
		}
		var d []string
		diff(av.Field(i), bv.Field(i), sf.Name, &d)
		if len(d) > 0 {
			names = append(names, sf.Name)
		}
	}
	sort.Strings(names)
	return names
}

// Shared lists the places where a and b point at the same memory: the same
// pointer, the same slice backing array, or the same map. It looks at
// unexported fields too, since a shared private map is as bad.
func Shared(a, b any) []string {
	var out []string
	shared(reflect.ValueOf(a), reflect.ValueOf(b), "", &out)
	return out
}

func shared(a, b reflect.Value, path string, out *[]string) {
	switch a.Kind() {
	case reflect.Pointer:
		if a.IsNil() || b.IsNil() {
			return
		}
		if a.Pointer() == b.Pointer() {
			*out = append(*out, path+" (pointer)")
			return
		}
		shared(a.Elem(), b.Elem(), path, out)
	case reflect.Struct:
		for i := 0; i < a.NumField(); i++ {
			shared(a.Field(i), b.Field(i), path+"."+a.Type().Field(i).Name, out)
		}
	case reflect.Slice:
		if a.Len() == 0 || b.Len() == 0 {
			return
		}
		if a.Pointer() == b.Pointer() {
			*out = append(*out, path+" (slice)")
			return
		}
		n := min(a.Len(), b.Len())
		for i := 0; i < n; i++ {
			shared(a.Index(i), b.Index(i), fmt.Sprintf("%s[%d]", path, i), out)
		}
	case reflect.Map:
		if a.IsNil() || b.IsNil() {
			return
		}
		if a.Pointer() == b.Pointer() {
			*out = append(*out, path+" (map)")
			return
		}
		for _, k := range a.MapKeys() {
			if bv := b.MapIndex(k); bv.IsValid() {
				shared(a.MapIndex(k), bv, fmt.Sprintf("%s[%v]", path, k), out)
			}
		}
	}
}
