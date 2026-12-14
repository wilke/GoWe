package cwlexpr

import (
	"reflect"
	"sort"

	"github.com/dop251/goja"
)

// jsBridge hands the caller's Go data (inputs, self, runtime) to the VM.
//
// Handing Go maps and slices to the VM as they are (vm.Set wraps them) lets a
// script write into them: the write exports the assigned JavaScript value
// with goja's unbounded Export (a getter chain overflows the Go stack inside
// the script run) and leaves it, cyclic or not, in the caller's data. The
// bridge instead gives the VM lazy views: a value is converted when the
// script reads it, and a write stays in the view as a JavaScript value. A
// map or slice met twice (shared or cyclic Go data) is the same JavaScript
// object.
type jsBridge struct {
	vm   *goja.Runtime
	seen map[goKey]goja.Value
}

// goKey identifies a Go map or non-empty slice.
type goKey struct {
	p uintptr
	n int // slice length; -1 for a map
	t reflect.Type
}

// containerKey returns the key of a Go map with string keys or a non-empty
// slice (not []byte), the containers the bridge and the export walk.
func containerKey(rv reflect.Value) (goKey, bool) {
	switch rv.Kind() {
	case reflect.Map:
		if rv.IsNil() || rv.Type().Key().Kind() != reflect.String {
			return goKey{}, false
		}
		return goKey{rv.Pointer(), -1, rv.Type()}, true
	case reflect.Slice:
		if rv.Len() == 0 || rv.Type().Elem().Kind() == reflect.Uint8 {
			return goKey{}, false
		}
		return goKey{rv.Pointer(), rv.Len(), rv.Type()}, true
	}
	return goKey{}, false
}

func newJSBridge(vm *goja.Runtime) *jsBridge {
	return &jsBridge{vm: vm, seen: make(map[goKey]goja.Value)}
}

// value returns the JavaScript value for Go data v.
func (b *jsBridge) value(v any) goja.Value {
	rv := reflect.ValueOf(v)
	isMap := rv.Kind() == reflect.Map && rv.Type().Key().Kind() == reflect.String
	isSlice := rv.Kind() == reflect.Slice && rv.Type().Elem().Kind() != reflect.Uint8
	if !isMap && !isSlice {
		return b.vm.ToValue(v)
	}
	// Nil maps and empty slices get a fresh view each time.
	key, memo := containerKey(rv)
	if memo {
		if o, ok := b.seen[key]; ok {
			return o
		}
	}
	var o *goja.Object
	if isMap {
		o = b.vm.NewDynamicObject(&lazyObject{b: b, orig: rv, src: v})
	} else {
		o = b.vm.NewDynamicArray(&lazyArray{b: b, orig: rv, src: v, n: rv.Len(), origLen: rv.Len()})
	}
	if memo {
		b.seen[key] = o
	}
	return o
}

// lazyView is implemented by the bridge's views.
type lazyView interface {
	// untouched reports whether the script has neither written to the view
	// nor read an object out of it, so the Go data stands for it as is.
	untouched() bool
	source() any
}

var (
	lazyObjectType = reflect.TypeOf((*lazyObject)(nil))
	lazyArrayType  = reflect.TypeOf((*lazyArray)(nil))
)

// lazyOf returns obj's bridge view, or nil.
func lazyOf(obj *goja.Object) lazyView {
	switch obj.ExportType() {
	case lazyObjectType, lazyArrayType:
		// Export of a dynamic object returns its implementation, no walk.
		return obj.Export().(lazyView)
	}
	return nil
}

// lazyObject is a view of a Go map with string keys.
type lazyObject struct {
	b       *jsBridge
	orig    reflect.Value
	src     any
	vals    map[string]goja.Value // read or written values
	deleted map[string]bool
	written bool
	hasObj  bool // an object was read out of orig
}

func (o *lazyObject) untouched() bool { return !o.written && !o.hasObj }
func (o *lazyObject) source() any     { return o.src }

func (o *lazyObject) origGet(key string) (reflect.Value, bool) {
	if o.deleted[key] {
		return reflect.Value{}, false
	}
	e := o.orig.MapIndex(reflect.ValueOf(key).Convert(o.orig.Type().Key()))
	return e, e.IsValid()
}

func (o *lazyObject) Get(key string) goja.Value {
	if v, ok := o.vals[key]; ok {
		return v
	}
	e, ok := o.origGet(key)
	if !ok {
		return nil
	}
	v := o.b.value(e.Interface())
	if _, isObj := v.(*goja.Object); isObj {
		// Kept so that the script sees one object; primitives are
		// immutable and converted again on the next read.
		o.hasObj = true
		if o.vals == nil {
			o.vals = make(map[string]goja.Value)
		}
		o.vals[key] = v
	}
	return v
}

func (o *lazyObject) Set(key string, val goja.Value) bool {
	if o.vals == nil {
		o.vals = make(map[string]goja.Value)
	}
	o.vals[key] = val
	delete(o.deleted, key)
	o.written = true
	return true
}

func (o *lazyObject) Has(key string) bool {
	if _, ok := o.vals[key]; ok {
		return true
	}
	_, ok := o.origGet(key)
	return ok
}

func (o *lazyObject) Delete(key string) bool {
	delete(o.vals, key)
	if o.deleted == nil {
		o.deleted = make(map[string]bool)
	}
	o.deleted[key] = true
	o.written = true
	return true
}

func (o *lazyObject) Keys() []string {
	keys := make([]string, 0, o.orig.Len()+len(o.vals))
	for _, k := range o.orig.MapKeys() {
		if !o.deleted[k.String()] {
			keys = append(keys, k.String())
		}
	}
	for k := range o.vals {
		if _, inOrig := o.origGet(k); !inOrig {
			keys = append(keys, k)
		}
	}
	sort.Strings(keys)
	return keys
}

// lazyArray is a view of a Go slice.
type lazyArray struct {
	b       *jsBridge
	orig    reflect.Value
	src     any
	items   []goja.Value // read or written values; nil = not read yet
	n       int          // current length
	origLen int          // leading elements still taken from orig
	written bool
	hasObj  bool
}

func (a *lazyArray) untouched() bool { return !a.written && !a.hasObj }
func (a *lazyArray) source() any     { return a.src }

func (a *lazyArray) Len() int { return a.n }

func (a *lazyArray) Get(idx int) goja.Value {
	if idx < 0 || idx >= a.n {
		return nil
	}
	if idx < len(a.items) && a.items[idx] != nil {
		return a.items[idx]
	}
	if idx >= a.origLen {
		return nil
	}
	v := a.b.value(a.orig.Index(idx).Interface())
	if _, isObj := v.(*goja.Object); isObj {
		a.hasObj = true
	}
	a.grow(a.n)
	a.items[idx] = v
	return v
}

func (a *lazyArray) grow(n int) {
	if len(a.items) < n {
		items := make([]goja.Value, n)
		copy(items, a.items)
		a.items = items
	}
}

func (a *lazyArray) Set(idx int, val goja.Value) bool {
	// The view stores elements densely: refuse an index no result could
	// hold rather than allocate for it.
	if idx < 0 || idx >= MaxResultNodes {
		return false
	}
	if idx >= a.n {
		a.n = idx + 1
	}
	a.grow(a.n)
	a.items[idx] = val
	a.written = true
	return true
}

func (a *lazyArray) SetLen(n int) bool {
	if n < 0 || n > MaxResultNodes {
		return false
	}
	if n < len(a.items) {
		clear(a.items[n:])
		a.items = a.items[:n]
	}
	if n < a.origLen {
		a.origLen = n
	}
	a.n = n
	a.written = true
	return true
}
