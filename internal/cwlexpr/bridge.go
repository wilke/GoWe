package cwlexpr

import (
	"fmt"
	"reflect"
	"sort"

	"github.com/dop251/goja"
	"github.com/me/gowe/internal/loadcontents"
)

// jsBridge hands the caller's Go data (inputs, self, runtime) to the VM.
//
// Handing Go maps and slices to the VM as they are (vm.Set wraps them) lets a
// script write into them: the write exports the assigned JavaScript value
// with goja's unbounded Export (a getter chain overflows the Go stack inside
// the script run) and leaves it, cyclic or not, in the caller's data. The
// bridge instead gives the VM lazy views: a value is converted when the
// script reads it, and a write stays in the view as a JavaScript value. A
// map or slice met twice (shared Go data, or self being one of the inputs) is
// the same view, so a write through one path is seen through the other.
//
// A view nothing was written to, directly or below it, is exported as the
// caller's own Go value (as goja exported a wrapped Go value), so reading
// never changes the result's Go types.
//
// Each view keeps the longest path it was read through from inputs, self
// or runtime, and a read that would make it longer than MaxInputDepth
// throws: goja's built-ins that walk nested data recurse once per level
// (see MaxNestingDepth), also where no guard bounds them (plain scripts,
// see script).
type jsBridge struct {
	vm   *goja.Runtime
	seen map[goKey]*goja.Object
	// written holds the keys of written views; reach memoises, for Go
	// containers, whether a written one is reachable from them (reset on
	// every new write).
	written map[goKey]struct{}
	reach   map[goKey]bool
	// guard is set when Context.Unavailable is: views of Files marked
	// loadcontents.UnavailableKey then guard their contents (unavailable.go).
	guard *unavailableGuard
}

// goKey identifies a Go map or non-empty slice. A map's pointer is unique
// to it; slices of different element types cannot share a backing array.
type goKey struct {
	p uintptr
	n int // slice length; -1 for a map
}

// isContainer reports whether rv is a Go map with string keys or a slice
// (not []byte): the values the bridge shows as views.
func isContainer(rv reflect.Value) bool {
	switch rv.Kind() {
	case reflect.Map:
		return rv.Type().Key().Kind() == reflect.String
	case reflect.Slice:
		return rv.Type().Elem().Kind() != reflect.Uint8
	}
	return false
}

// containerKey returns the identity of a non-nil container. Nil maps and
// empty slices have none (and nothing can be shared through them).
func containerKey(rv reflect.Value) (goKey, bool) {
	if !isContainer(rv) {
		return goKey{}, false
	}
	if rv.Kind() == reflect.Map {
		if rv.IsNil() {
			return goKey{}, false
		}
		return goKey{rv.Pointer(), -1}, true
	}
	if rv.Len() == 0 {
		return goKey{}, false
	}
	return goKey{rv.Pointer(), rv.Len()}, true
}

// forEachChild calls fn for each element of a Go container until fn
// returns false.
func forEachChild(v any, fn func(any) bool) {
	switch t := v.(type) {
	case map[string]any:
		for _, c := range t {
			if !fn(c) {
				return
			}
		}
	case []any:
		for _, c := range t {
			if !fn(c) {
				return
			}
		}
	default:
		rv := reflect.ValueOf(v)
		if rv.Kind() == reflect.Map {
			for it := rv.MapRange(); it.Next(); {
				if !fn(it.Value().Interface()) {
					return
				}
			}
			return
		}
		for i := 0; i < rv.Len(); i++ {
			if !fn(rv.Index(i).Interface()) {
				return
			}
		}
	}
}

func newJSBridge(vm *goja.Runtime) *jsBridge {
	return &jsBridge{
		vm:      vm,
		seen:    make(map[goKey]*goja.Object),
		written: make(map[goKey]struct{}),
	}
}

// value returns the JavaScript value for Go data v.
func (b *jsBridge) value(v any) goja.Value {
	switch v.(type) {
	case nil, string, bool, int, int64, float64:
		return b.vm.ToValue(v)
	}
	rv := reflect.ValueOf(v)
	if !isContainer(rv) {
		return b.vm.ToValue(v)
	}
	if rv.Kind() == reflect.Map && rv.IsNil() {
		return goja.Null() // as goja shows a nil map
	}
	key, keyed := containerKey(rv)
	if keyed {
		if o, ok := b.seen[key]; ok {
			return o
		}
	}
	base := viewBase{b: b, src: v, orig: rv, key: key, keyed: keyed}
	var o *goja.Object
	if rv.Kind() == reflect.Map {
		lo := &lazyObject{viewBase: base}
		lo.m, lo.fast = v.(map[string]any)
		if b.guard != nil && lo.fast {
			lo.marked = loadcontents.IsUnavailable(lo.m)
		}
		o = b.vm.NewDynamicObject(lo)
	} else {
		la := &lazyArray{viewBase: base, n: rv.Len(), origLen: rv.Len()}
		la.s, la.fast = v.([]any)
		o = b.vm.NewDynamicArray(la)
	}
	if keyed {
		b.seen[key] = o
	}
	return o
}

// child converts an element of parent's Go data; a container becomes a
// view with parent recorded, reported by isView.
func (b *jsBridge) child(parent *viewBase, c any) (v goja.Value, isView bool) {
	v = b.value(c)
	obj, ok := v.(*goja.Object)
	if !ok {
		return v, false
	}
	vw := viewOf(obj)
	if vw == nil {
		return v, false
	}
	cb := vw.base()
	b.deepen(parent, cb)
	cb.addParent(parent)
	if cb.written || cb.dirtyBelow {
		parent.markDirtyBelow()
	}
	return v, true
}

// deepen records that view c was read from view p.
func (b *jsBridge) deepen(p, c *viewBase) {
	if p.depth < c.depth {
		return
	}
	if p.depth >= MaxInputDepth {
		panic(b.vm.NewTypeError(fmt.Sprintf("input data is nested deeper than %d levels", MaxInputDepth)))
	}
	c.depth = p.depth + 1
}

// deepenStored is deepen for a value a view holds (read before or
// written): a view in it is read from p again.
func (b *jsBridge) deepenStored(p *viewBase, v goja.Value) {
	if obj, ok := v.(*goja.Object); ok {
		if vw := viewOf(obj); vw != nil {
			b.deepen(p, vw.base())
		}
	}
}

// clean reports whether nothing was written to v or below it, so v's Go
// data stands for it.
func (b *jsBridge) clean(v *viewBase) bool {
	if v.written || v.dirtyBelow {
		return false
	}
	if len(b.written) == 0 || v.writtenAreAncestors() {
		return true
	}
	// A written view may sit below v's Go data without having been reached
	// through v (self is inputs.f, the same map under two keys).
	return !b.reachesWritten(v.src, make(map[goKey]bool))
}

// writtenAreAncestors reports whether every written view is one v was read
// from (directly or further up). Such a view cannot also lie below v, as
// caller data has no cycles (shared parts are fine), so no walk is needed:
// the common case of a script writing to inputs and returning an input.
func (v *viewBase) writtenAreAncestors() bool {
	const maxChecked = 8
	if len(v.b.written) > maxChecked {
		return false
	}
	ancestors := make(map[goKey]bool)
	var up func(*viewBase)
	up = func(a *viewBase) {
		for _, p := range append([]*viewBase{a.parent}, a.parents...) {
			if p == nil || ancestors[p.key] {
				continue
			}
			if p.keyed {
				ancestors[p.key] = true
			}
			up(p)
		}
	}
	up(v)
	for k := range v.b.written {
		if !ancestors[k] {
			return false
		}
	}
	return true
}

func (b *jsBridge) reachesWritten(v any, path map[goKey]bool) bool {
	key, ok := containerKey(reflect.ValueOf(v))
	if !ok {
		return false
	}
	if _, w := b.written[key]; w {
		return true
	}
	if r, ok := b.reach[key]; ok {
		return r
	}
	if path[key] {
		return false
	}
	path[key] = true
	r := false
	forEachChild(v, func(c any) bool {
		switch c.(type) {
		case nil, string, bool, int, int64, float64:
			return true
		}
		r = b.reachesWritten(c, path)
		return !r
	})
	delete(path, key)
	if b.reach == nil {
		b.reach = make(map[goKey]bool)
	}
	b.reach[key] = r
	return r
}

// viewBase is the state common to object and array views.
type viewBase struct {
	b          *jsBridge
	src        any
	orig       reflect.Value
	key        goKey
	keyed      bool
	written    bool
	dirtyBelow bool // a view reached from this one was written
	depth      int  // the longest path it was read through (see jsBridge)
	// The views this one was read from: the first, then any others.
	parent  *viewBase
	parents []*viewBase
}

type viewer interface{ base() *viewBase }

func (v *viewBase) base() *viewBase { return v }

func (v *viewBase) markWritten() {
	if v.written {
		return
	}
	v.written = true
	if v.keyed {
		v.b.written[v.key] = struct{}{}
		v.b.reach = nil
	}
	v.markParents()
}

func (v *viewBase) markDirtyBelow() {
	if v.dirtyBelow {
		return
	}
	v.dirtyBelow = true
	v.markParents()
}

func (v *viewBase) markParents() {
	if v.parent != nil {
		v.parent.markDirtyBelow()
	}
	for _, p := range v.parents {
		p.markDirtyBelow()
	}
}

func (v *viewBase) addParent(p *viewBase) {
	if v.parent == nil {
		v.parent = p
	} else {
		v.parents = append(v.parents, p)
	}
}

var (
	lazyObjectType = reflect.TypeOf((*lazyObject)(nil))
	lazyArrayType  = reflect.TypeOf((*lazyArray)(nil))
)

// viewOf returns obj's bridge view, or nil.
func viewOf(obj *goja.Object) viewer {
	switch obj.ExportType() {
	case lazyObjectType, lazyArrayType:
		// Export of a dynamic object returns its implementation, no walk.
		return obj.Export().(viewer)
	}
	return nil
}

// lazyObject is a view of a Go map with string keys.
type lazyObject struct {
	viewBase
	m       map[string]any // the source, when it is a map[string]any
	fast    bool
	marked  bool                  // under a guard: a File marked loadcontents.UnavailableKey
	vals    map[string]goja.Value // views read and values written
	deleted map[string]bool
}

func (o *lazyObject) origGet(key string) (any, bool) {
	if o.deleted[key] {
		return nil, false
	}
	if o.fast {
		v, ok := o.m[key]
		return v, ok
	}
	e := o.orig.MapIndex(reflect.ValueOf(key).Convert(o.orig.Type().Key()))
	if !e.IsValid() {
		return nil, false
	}
	return e.Interface(), true
}

func (o *lazyObject) Get(key string) goja.Value {
	if o.marked {
		if v, handled := o.guardGet(key); handled {
			return v
		}
	}
	if v, ok := o.vals[key]; ok {
		o.b.deepenStored(&o.viewBase, v)
		return v
	}
	c, ok := o.origGet(key)
	if !ok {
		return nil
	}
	v, isView := o.b.child(&o.viewBase, c)
	if isView {
		// Kept so that the script sees one object; primitives are
		// immutable and converted again on the next read.
		if o.vals == nil {
			o.vals = make(map[string]goja.Value)
		}
		o.vals[key] = v
	}
	return v
}

func (o *lazyObject) Set(key string, val goja.Value) bool {
	if o.marked && guardedKey(key) {
		return false
	}
	if o.vals == nil {
		o.vals = make(map[string]goja.Value)
	}
	o.vals[key] = val
	delete(o.deleted, key)
	o.markWritten()
	return true
}

func (o *lazyObject) Has(key string) bool {
	if o.marked && guardedKey(key) {
		return key == "contents"
	}
	if _, ok := o.vals[key]; ok {
		return true
	}
	_, ok := o.origGet(key)
	return ok
}

func (o *lazyObject) Delete(key string) bool {
	if o.marked && guardedKey(key) {
		return key != "contents"
	}
	delete(o.vals, key)
	if o.deleted == nil {
		o.deleted = make(map[string]bool)
	}
	o.deleted[key] = true
	o.markWritten()
	return true
}

func (o *lazyObject) Keys() []string {
	keys := make([]string, 0, o.orig.Len()+len(o.vals))
	if o.fast {
		for k := range o.m {
			if !o.deleted[k] {
				keys = append(keys, k)
			}
		}
	} else {
		for _, k := range o.orig.MapKeys() {
			if !o.deleted[k.String()] {
				keys = append(keys, k.String())
			}
		}
	}
	for k := range o.vals {
		if _, inOrig := o.origGet(k); !inOrig {
			keys = append(keys, k)
		}
	}
	if o.marked {
		keys = guardKeys(keys)
	}
	sort.Strings(keys)
	return keys
}

// lazyArray is a view of a Go slice.
type lazyArray struct {
	viewBase
	s    []any // the source, when it is a []any
	fast bool
	// items holds views read and values written, densely for the original
	// elements and what was appended after them; nil = not set (from orig
	// below origLen, else a hole). sparse holds values written further out,
	// so a write far past the end allocates nothing for the gap.
	items     []goja.Value
	sparse    map[int]goja.Value
	sparseMax int // no sparse key is above this
	n         int // current length
	origLen   int // leading elements still taken from orig
}

// refuseLength throws a TypeError for an index or length past what any
// result could hold: a view stays bounded for goja builtins that do work
// in proportion to its length (Object.keys, sort, JSON.stringify).
func (a *lazyArray) refuseLength(n int) {
	panic(a.b.vm.NewTypeError(fmt.Sprintf("array length %d exceeds the expression result limit of %d values", n, MaxResultNodes)))
}

func (a *lazyArray) origAt(idx int) any {
	if a.fast {
		return a.s[idx]
	}
	return a.orig.Index(idx).Interface()
}

func (a *lazyArray) Len() int { return a.n }

// stored returns the value set or cached at idx, or nil.
func (a *lazyArray) stored(idx int) goja.Value {
	if idx < len(a.items) {
		return a.items[idx]
	}
	return a.sparse[idx]
}

func (a *lazyArray) Get(idx int) goja.Value {
	if idx < 0 || idx >= a.n {
		return nil
	}
	if v := a.stored(idx); v != nil {
		a.b.deepenStored(&a.viewBase, v)
		return v
	}
	if idx >= a.origLen {
		return nil
	}
	v, isView := a.b.child(&a.viewBase, a.origAt(idx))
	if isView {
		a.growToOrig()
		a.items[idx] = v
	}
	return v
}

// growToOrig makes items cover the original elements still in use.
func (a *lazyArray) growToOrig() {
	if len(a.items) < a.origLen {
		items := make([]goja.Value, a.origLen)
		copy(items, a.items)
		a.items = items
	}
}

func (a *lazyArray) Set(idx int, val goja.Value) bool {
	if idx < 0 {
		return false
	}
	if idx >= MaxResultNodes {
		a.refuseLength(idx + 1)
	}
	if idx >= a.n {
		a.n = idx + 1
	}
	if idx < a.origLen {
		a.growToOrig()
	}
	switch {
	case idx < len(a.items):
		a.items[idx] = val
	case idx == max(len(a.items), a.origLen):
		a.growToOrig()
		a.items = append(a.items, val)
		delete(a.sparse, idx)
	default:
		if a.sparse == nil {
			a.sparse = make(map[int]goja.Value)
		}
		a.sparse[idx] = val
		a.sparseMax = max(a.sparseMax, idx)
	}
	a.markWritten()
	return true
}

func (a *lazyArray) SetLen(n int) bool {
	if n < 0 {
		return false
	}
	if n > MaxResultNodes {
		a.refuseLength(n)
	}
	if n < len(a.items) {
		clear(a.items[n:])
		a.items = a.items[:n]
	}
	// Drop sparse keys >= n: by range when it is the smaller, so that
	// shrinking (pop) costs what it drops.
	if len(a.sparse) > 0 && n <= a.sparseMax {
		if a.sparseMax-n < len(a.sparse) {
			for k := n; k <= a.sparseMax; k++ {
				delete(a.sparse, k)
			}
		} else {
			for k := range a.sparse {
				if k >= n {
					delete(a.sparse, k)
				}
			}
		}
		a.sparseMax = n - 1
	}
	if n < a.origLen {
		a.origLen = n
	}
	a.n = n
	a.markWritten()
	return true
}

// element returns the view's element idx as either a JavaScript value or,
// when it is still the caller's Go value, that value (fromGo true).
func (a *lazyArray) element(idx int) (v goja.Value, g any, fromGo bool) {
	if v := a.stored(idx); v != nil {
		return v, nil, false
	}
	if idx < a.origLen {
		return nil, a.origAt(idx), true
	}
	return nil, nil, false
}
