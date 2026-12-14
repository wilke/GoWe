package cwlexpr

import (
	"errors"

	"github.com/dop251/goja"
	"github.com/me/gowe/internal/loadcontents"
)

// ErrContentsUnavailable is matched (errors.Is) by the error of an
// evaluation that read the contents of a File marked
// loadcontents.UnavailableKey: a file whose loadContents the server did not
// apply. Such a File is seen by expressions without contents, and reading
// .contents (even inside try/catch) fails the evaluation; every other use of
// the File works as before.
var ErrContentsUnavailable = errors.New("contents not available to the server")

// ContentsUnavailableError names the input whose contents were read.
type ContentsUnavailableError struct {
	Input string // "" when not an input (self)
}

func (e *ContentsUnavailableError) Error() string {
	if e.Input == "" {
		return "contents of the file are not available to the server"
	}
	return "contents of input " + e.Input + " are not available to the server"
}

// Is makes errors.Is(err, ErrContentsUnavailable) true.
func (e *ContentsUnavailableError) Is(target error) bool { return target == ErrContentsUnavailable }

// unavailableGuard records the first read of an unavailable File's contents
// in one VM. active is Context.Unavailable: only then are inputs and self
// presented through guardedObject/guardedArray, and results unwrapped.
type unavailableGuard struct {
	active bool
	read   bool
	input  string
}

func (g *unavailableGuard) err() error {
	if !g.read {
		return nil
	}
	return &ContentsUnavailableError{Input: g.input}
}

// value returns v for the VM: as it is when the guard is not active,
// otherwise wrapped (guardedValue).
func (g *unavailableGuard) value(vm *goja.Runtime, v any, input string, top bool) any {
	if !g.active {
		return v
	}
	if top {
		if m, ok := v.(map[string]any); ok {
			return vm.NewDynamicObject(&guardedObject{vm: vm, g: g, m: m, top: true})
		}
	}
	return g.wrap(vm, v, input)
}

// export returns the Go value of a VM result: the wrapped maps and slices
// it holds are replaced by the values they wrap.
func (g *unavailableGuard) export(v goja.Value) any {
	if !g.active {
		return v.Export()
	}
	return unwrap(v.Export())
}

// wrap presents a map or slice to the VM lazily: nothing is walked or
// copied up front, each property is wrapped when it is first read. A File
// marked loadcontents.UnavailableKey shows an enumerable contents property
// whose read throws and is recorded in g, so code whose result would
// depend on the contents fails loudly: a read, a copy (spread,
// Object.assign), JSON.stringify or a for...in that reads every property;
// 'contents' in f is true, as for a loaded File. The property cannot be
// set or deleted, and the mark itself is not visible to the expression.
// Values that are not map[string]any or []any are given to the VM as they
// are (as without the guard): a marked File inside another container type
// is not guarded and shows no contents.
func (g *unavailableGuard) wrap(vm *goja.Runtime, v any, input string) goja.Value {
	switch x := v.(type) {
	case map[string]any:
		return vm.NewDynamicObject(&guardedObject{vm: vm, g: g, m: x, input: input, marked: loadcontents.IsUnavailable(x)})
	case []any:
		return vm.NewDynamicArray(&guardedArray{vm: vm, g: g, s: x, input: input})
	}
	return vm.ToValue(v)
}

// unwrap replaces wrapped values in an exported result by the Go values
// they wrap. It walks only maps and slices the VM created; a wrapped value
// is returned without being walked.
func unwrap(v any) any {
	switch x := v.(type) {
	case *guardedObject:
		return x.m
	case *guardedArray:
		return x.s
	case map[string]any:
		for k, item := range x {
			x[k] = unwrap(item)
		}
	case []any:
		for i, item := range x {
			x[i] = unwrap(item)
		}
	}
	return v
}

// guardedObject is a map[string]any seen through the guard (wrap). Writes go
// to the map, as with an unwrapped map.
type guardedObject struct {
	vm     *goja.Runtime
	g      *unavailableGuard
	m      map[string]any
	input  string // input named in the error; "" for self
	top    bool   // m is the inputs object: each key names its input
	marked bool   // m is a File marked loadcontents.UnavailableKey
	cache  map[string]goja.Value
}

func (o *guardedObject) isContents(key string) bool { return o.marked && key == "contents" }

func (o *guardedObject) Get(key string) goja.Value {
	if o.isContents(key) {
		if !o.g.read {
			o.g.read, o.g.input = true, o.input
		}
		panic(o.vm.NewTypeError((&ContentsUnavailableError{Input: o.input}).Error()))
	}
	if key == loadcontents.UnavailableKey {
		return nil
	}
	if v, ok := o.cache[key]; ok {
		return v
	}
	item, ok := o.m[key]
	if !ok {
		return nil
	}
	input := o.input
	if o.top {
		input = key
	}
	v := o.g.wrap(o.vm, item, input)
	if o.cache == nil {
		o.cache = make(map[string]goja.Value)
	}
	o.cache[key] = v
	return v
}

func (o *guardedObject) Set(key string, val goja.Value) bool {
	if o.isContents(key) || key == loadcontents.UnavailableKey {
		return false
	}
	o.m[key] = unwrap(val.Export())
	delete(o.cache, key)
	return true
}

func (o *guardedObject) Has(key string) bool {
	if o.isContents(key) {
		return true
	}
	if key == loadcontents.UnavailableKey {
		return false
	}
	_, ok := o.m[key]
	return ok
}

func (o *guardedObject) Delete(key string) bool {
	if o.isContents(key) {
		return false
	}
	if key == loadcontents.UnavailableKey {
		return true
	}
	delete(o.m, key)
	delete(o.cache, key)
	return true
}

func (o *guardedObject) Keys() []string {
	keys := make([]string, 0, len(o.m)+1)
	for k := range o.m {
		if k != loadcontents.UnavailableKey {
			keys = append(keys, k)
		}
	}
	if o.marked {
		if _, ok := o.m["contents"]; !ok {
			keys = append(keys, "contents")
		}
	}
	return keys
}

// guardedArray is a []any seen through the guard (wrap).
type guardedArray struct {
	vm    *goja.Runtime
	g     *unavailableGuard
	s     []any
	input string
	cache []goja.Value
}

func (a *guardedArray) Len() int { return len(a.s) }

func (a *guardedArray) Get(idx int) goja.Value {
	if idx < 0 || idx >= len(a.s) {
		return nil
	}
	if a.cache == nil {
		a.cache = make([]goja.Value, len(a.s))
	}
	if a.cache[idx] == nil {
		a.cache[idx] = a.g.wrap(a.vm, a.s[idx], a.input)
	}
	return a.cache[idx]
}

func (a *guardedArray) Set(idx int, val goja.Value) bool {
	if idx < 0 {
		return false
	}
	if idx >= len(a.s) {
		a.SetLen(idx + 1)
	}
	a.s[idx] = unwrap(val.Export())
	if a.cache != nil {
		a.cache[idx] = nil
	}
	return true
}

func (a *guardedArray) SetLen(n int) bool {
	if n < 0 {
		return false
	}
	if n <= len(a.s) {
		a.s = a.s[:n]
		if a.cache != nil {
			a.cache = a.cache[:n]
		}
		return true
	}
	a.s = append(a.s, make([]any, n-len(a.s))...)
	if a.cache != nil {
		a.cache = append(a.cache, make([]goja.Value, n-len(a.cache))...)
	}
	return true
}
