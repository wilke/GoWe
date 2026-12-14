package cwlexpr

import (
	"fmt"
	"reflect"
	"strconv"

	"github.com/dop251/goja"
)

// MaxResultDepth is the deepest nesting of objects and arrays an expression
// result may have. A CWL Directory listing costs two levels per directory
// level, so this allows 255 directory levels; a result reaching it is
// almost surely cyclic or built to exhaust the Go stack of later walkers.
const MaxResultDepth = 512

// MaxResultNodes bounds the size of one expression result: the number of
// values (every map, array and scalar) it holds counted once per place they
// appear, i.e. as a later recursive walker or the JSON encoder sees it. It
// keeps a result whose shared sub-objects expand exponentially
// (o1 = {a: o0, b: o0}, o2 = {a: o1, b: o1}, ...) from hanging later walkers.
const MaxResultNodes = 4_000_000

var (
	reflectTypeMap        = reflect.TypeOf(map[string]any(nil))
	reflectTypeArray      = reflect.TypeOf([]any(nil))
	reflectTypeMapEntries = reflect.TypeOf([][2]any(nil))
)

// resultExporter converts a JavaScript value into plain Go values the way
// goja's Value.Export does for CWL-shaped data (same Go types, and an object
// reached twice is exported once and shared), but with bounded depth and
// size. goja's own Export recurses without a bound and calls getters as it
// goes, so a getter returning a fresh object forever, or a nested array a few
// million levels deep, ends in a fatal (unrecoverable) Go stack overflow.
// This walker never recurses past MaxResultDepth.
type resultExporter struct {
	nodes int
	// path holds the objects being exported on the current path. A cycle is
	// an object reached again from inside itself; the same object reached
	// twice along different paths (a shared, non-cyclic reference) is fine.
	path map[*goja.Object]struct{}
	// done holds the objects already exported, for sharing.
	done map[*goja.Object]exported
	// goPath and goDone do the same for Go maps and slices of the caller's
	// data (inputs, self) returned untouched.
	goPath map[goKey]struct{}
	goDone map[goKey]exported
}

type exported struct {
	val    any
	size   int // values in the expanded tree, this one included
	height int // container levels, this one included (0 for a scalar)
}

// exportResult exports v, refusing cyclic, over-deep and over-large values.
func exportResult(v goja.Value) (any, error) {
	x := &resultExporter{
		path:   make(map[*goja.Object]struct{}),
		done:   make(map[*goja.Object]exported),
		goPath: make(map[goKey]struct{}),
		goDone: make(map[goKey]exported),
	}
	e, err := x.export(v, 0)
	return e.val, err
}

func errTooLarge() error {
	return fmt.Errorf("expression result has more than %d values", MaxResultNodes)
}

func errTooDeep() error {
	return fmt.Errorf("expression result is nested deeper than %d levels", MaxResultDepth)
}

func errCyclic() error {
	return fmt.Errorf("expression result is cyclic (an object or array contains itself)")
}

// countNodes adds n values to the result's size.
func (x *resultExporter) countNodes(n int) error {
	x.nodes += n
	if x.nodes > MaxResultNodes {
		return errTooLarge()
	}
	return nil
}

// reuse accounts for an already exported container met again at depth.
func (x *resultExporter) reuse(e exported, depth int) (exported, error) {
	if depth+e.height > MaxResultDepth {
		return exported{}, errTooDeep()
	}
	if err := x.countNodes(e.size); err != nil {
		return exported{}, err
	}
	return e, nil
}

// export exports v found at the given depth (0 = the result itself).
func (x *resultExporter) export(v goja.Value, depth int) (exported, error) {
	obj, ok := v.(*goja.Object)
	if !ok {
		if err := x.countNodes(1); err != nil {
			return exported{}, err
		}
		if v == nil {
			return exported{size: 1}, nil
		}
		return exported{val: v.Export(), size: 1}, nil
	}

	isArray := obj.ClassName() == "Array"
	if l := lazyOf(obj); l != nil {
		if l.untouched() {
			// Caller data the script did not change: returned as is, the
			// way goja returns a wrapped Go value, after the same checks.
			return x.checkGo(l.source(), depth)
		}
	} else if !isArray {
		switch obj.ExportType() {
		case reflectTypeMap:
		case reflectTypeArray, reflectTypeMapEntries:
			// Set, Map, arguments: goja exports these recursively, and
			// they are not CWL values.
			return exported{}, fmt.Errorf("expression result contains a JavaScript Map, Set or arguments object, which is not a CWL value")
		default:
			// Date, function, RegExp, Proxy, typed arrays, wrapped Go
			// values: goja exports these without walking into them.
			if err := x.countNodes(1); err != nil {
				return exported{}, err
			}
			return exported{val: obj.Export(), size: 1}, nil
		}
	}

	if _, onPath := x.path[obj]; onPath {
		return exported{}, errCyclic()
	}
	if e, ok := x.done[obj]; ok {
		return x.reuse(e, depth)
	}
	if depth >= MaxResultDepth {
		return exported{}, errTooDeep()
	}
	if err := x.countNodes(1); err != nil {
		return exported{}, err
	}
	x.path[obj] = struct{}{}
	defer delete(x.path, obj)

	res := exported{size: 1}
	add := func(child goja.Value) (any, error) {
		if child == nil {
			return nil, nil
		}
		c, err := x.export(child, depth+1)
		if err != nil {
			return nil, err
		}
		res.size += c.size
		res.height = max(res.height, c.height)
		return c.val, nil
	}

	if isArray {
		n := int64(0)
		if l := obj.Get("length"); l != nil {
			n = l.ToInteger()
		}
		if n < 0 {
			n = 0
		}
		if n > int64(MaxResultNodes-x.nodes) {
			return exported{}, errTooLarge()
		}
		arr := make([]any, n)
		for i := int64(0); i < n; i++ {
			ev, err := add(obj.Get(strconv.FormatInt(i, 10)))
			if err != nil {
				return exported{}, err
			}
			arr[i] = ev
		}
		res.val = arr
	} else {
		keys := obj.Keys()
		m := make(map[string]any, len(keys))
		for _, k := range keys {
			ev, err := add(obj.Get(k))
			if err != nil {
				return exported{}, err
			}
			m[k] = ev
		}
		res.val = m
	}
	res.height++
	x.done[obj] = res
	return res, nil
}

// checkGo applies the export's checks to Go data (the caller's inputs or
// self, returned untouched) and returns it unchanged.
func (x *resultExporter) checkGo(v any, depth int) (exported, error) {
	rv := reflect.ValueOf(v)
	key, isContainer := containerKey(rv)
	if !isContainer {
		if err := x.countNodes(1); err != nil {
			return exported{}, err
		}
		return exported{val: v, size: 1}, nil
	}
	if _, onPath := x.goPath[key]; onPath {
		return exported{}, errCyclic()
	}
	if e, ok := x.goDone[key]; ok {
		return x.reuse(e, depth)
	}
	if depth >= MaxResultDepth {
		return exported{}, errTooDeep()
	}
	if err := x.countNodes(1); err != nil {
		return exported{}, err
	}
	x.goPath[key] = struct{}{}
	defer delete(x.goPath, key)

	res := exported{val: v, size: 1}
	add := func(child any) error {
		c, err := x.checkGo(child, depth+1)
		if err != nil {
			return err
		}
		res.size += c.size
		res.height = max(res.height, c.height)
		return nil
	}
	switch t := v.(type) {
	case map[string]any:
		for _, c := range t {
			if err := add(c); err != nil {
				return exported{}, err
			}
		}
	case []any:
		for _, c := range t {
			if err := add(c); err != nil {
				return exported{}, err
			}
		}
	default:
		if rv.Kind() == reflect.Map {
			for it := rv.MapRange(); it.Next(); {
				if err := add(it.Value().Interface()); err != nil {
					return exported{}, err
				}
			}
		} else {
			for i := 0; i < rv.Len(); i++ {
				if err := add(rv.Index(i).Interface()); err != nil {
					return exported{}, err
				}
			}
		}
	}
	res.height++
	x.goDone[key] = res
	return res, nil
}
