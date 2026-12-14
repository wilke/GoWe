package cwlexpr

import (
	"fmt"
	"reflect"
	"strconv"

	"github.com/dop251/goja"
)

// MaxResultDepth is the deepest nesting of objects and arrays a script may
// build into an expression result. Caller data (inputs, self) returned
// unchanged does not count: it is a finite tree the caller already holds.
// A CWL Directory listing costs two levels per directory level, so this
// allows 255 directory levels; a result reaching it is almost surely cyclic
// or built to exhaust the Go stack of later walkers.
const MaxResultDepth = 512

// MaxResultNodes bounds the size of one expression result: the number of
// values (every map, array slot and scalar) it holds, counted once per place
// they appear, i.e. as a later recursive walker or the JSON encoder sees
// it. It keeps a result whose shared parts expand exponentially
// (o1 = {a: o0, b: o0}, o2 = {a: o1, b: o1}, ...) from hanging later
// walkers. Caller data returned unchanged counts as one value the first time
// it appears and with its full size every further time.
const MaxResultNodes = 4_000_000

// MaxCallStackSize bounds the JavaScript call depth (goja counts native
// calls such as Array.prototype.map too), so that runaway recursion ends in
// an error instead of growing memory and, through native calls, the Go
// stack. Recursion through native calls costs time quadratic in depth in
// goja (about 0.7 s to reach this limit, 4.4 s for 10,000), hence not more.
const MaxCallStackSize = 4096

var (
	reflectTypeMap        = reflect.TypeOf(map[string]any(nil))
	reflectTypeArray      = reflect.TypeOf([]any(nil))
	reflectTypeMapEntries = reflect.TypeOf([][2]any(nil))
)

// resultExporter converts a JavaScript value into plain Go values the way
// goja's Value.Export does for CWL-shaped data (same Go types, caller data
// returned as is, an object reached twice exported once and shared), but
// with bounded depth and size. goja's own Export recurses without a bound
// and calls getters as it goes, so a getter returning a fresh object
// forever, or a nested array a few million levels deep, ends in a fatal
// (unrecoverable) Go stack overflow. This walker never recurses past
// MaxResultDepth into script-built values.
type resultExporter struct {
	nodes int
	// path holds the objects being exported on the current path. A cycle is
	// an object reached again from inside itself; the same object reached
	// twice along different paths (a shared, non-cyclic reference) is fine.
	path map[*goja.Object]struct{}
	// done holds the objects already exported, for sharing.
	done map[*goja.Object]exported
	// refSeen holds the caller containers already returned once; sizes
	// memoises their full sizes.
	refSeen map[goKey]bool
	sizes   map[goKey]int
}

type exported struct {
	val    any
	size   int // values the script built, this one included; 1 per caller ref
	height int // script-built container levels, this one included
	refs   *refNode
}

// refNode lists the caller containers referenced below an exported value,
// to charge their full size when that value is reused.
type refNode struct {
	src  any
	kids []*refNode
}

// exportResult exports v, refusing cyclic, over-deep and over-large values.
func exportResult(v goja.Value) (any, error) {
	x := &resultExporter{
		path:    make(map[*goja.Object]struct{}),
		done:    make(map[*goja.Object]exported),
		refSeen: make(map[goKey]bool),
		sizes:   make(map[goKey]int),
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

// reuse accounts for an already exported value met again at depth: its
// script-built part and the full size of every caller container in it.
func (x *resultExporter) reuse(e exported, depth int) (exported, error) {
	if depth+e.height > MaxResultDepth {
		return exported{}, errTooDeep()
	}
	if err := x.countNodes(e.size); err != nil {
		return exported{}, err
	}
	if err := x.chargeRefs(e.refs); err != nil {
		return exported{}, err
	}
	return e, nil
}

func (x *resultExporter) chargeRefs(r *refNode) error {
	if r == nil {
		return nil
	}
	if r.src != nil {
		s, err := x.goSize(r.src)
		if err != nil {
			return err
		}
		if err := x.countNodes(s - 1); err != nil {
			return err
		}
	}
	for _, k := range r.kids {
		if err := x.chargeRefs(k); err != nil {
			return err
		}
	}
	return nil
}

// callerRef exports caller data the script left unchanged: returned as is
// without a walk the first time, charged with its full size after that.
func (x *resultExporter) callerRef(src any) (exported, error) {
	if err := x.countNodes(1); err != nil {
		return exported{}, err
	}
	key, ok := containerKey(reflect.ValueOf(src))
	if !ok {
		return exported{val: src, size: 1}, nil
	}
	e := exported{val: src, size: 1, refs: &refNode{src: src}}
	if !x.refSeen[key] {
		x.refSeen[key] = true
		return e, nil
	}
	s, err := x.goSize(src)
	if err != nil {
		return exported{}, err
	}
	if err := x.countNodes(s - 1); err != nil {
		return exported{}, err
	}
	return e, nil
}

// goSize returns the number of values in caller data v, stopping as soon as
// it would exceed what is left of MaxResultNodes.
func (x *resultExporter) goSize(v any) (int, error) {
	key, ok := containerKey(reflect.ValueOf(v))
	if !ok {
		return 1, nil
	}
	if s, ok := x.sizes[key]; ok {
		return s, nil
	}
	budget := MaxResultNodes - x.nodes + 1
	path := make(map[goKey]bool)
	var walk func(any) (int, error)
	walk = func(v any) (int, error) {
		key, ok := containerKey(reflect.ValueOf(v))
		if !ok {
			return 1, nil
		}
		if s, ok := x.sizes[key]; ok {
			return s, nil
		}
		if path[key] {
			return 0, errCyclic()
		}
		path[key] = true
		defer delete(path, key)
		size := 1
		var err error
		forEachChild(v, func(c any) bool {
			var s int
			s, err = walk(c)
			size += s
			if err == nil && size > budget {
				err = errTooLarge()
			}
			return err == nil
		})
		if err != nil {
			return 0, err
		}
		x.sizes[key] = size
		return size, nil
	}
	return walk(v)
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

	var br *jsBridge
	var lo *lazyObject
	var la *lazyArray
	isArray := false
	if vw := viewOf(obj); vw != nil {
		vb := vw.base()
		if vb.b.clean(vb) {
			return x.callerRef(vb.src)
		}
		// Written to: rebuilt below, unchanged parts kept as Go values.
		br = vb.b
		lo, _ = vw.(*lazyObject)
		la, _ = vw.(*lazyArray)
		isArray = la != nil
	} else {
		switch obj.ClassName() {
		case "Array", "Arguments":
			isArray = true
		default:
			switch obj.ExportType() {
			case reflectTypeMap:
			case reflectTypeArray, reflectTypeMapEntries:
				// Set, Map: goja exports these recursively, and they are
				// not CWL values.
				return exported{}, fmt.Errorf("expression result contains a JavaScript Map or Set, which is not a CWL value")
			default:
				// Date, function, RegExp, Proxy, typed arrays, wrapped Go
				// values: goja exports these without walking into them.
				if err := x.countNodes(1); err != nil {
					return exported{}, err
				}
				return exported{val: obj.Export(), size: 1}, nil
			}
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
	var refs []*refNode
	take := func(c exported) any {
		res.size += c.size
		res.height = max(res.height, c.height)
		if c.refs != nil {
			refs = append(refs, c.refs)
		}
		return c.val
	}
	// elem exports one element; a JavaScript value, or else Go data of a
	// written view (unchanged caller data, kept with its Go types).
	elem := func(jv goja.Value, g any, fromGo bool) (any, error) {
		var c exported
		var err error
		switch {
		case fromGo && isContainer(reflect.ValueOf(g)):
			// Through its view: a write below it must show.
			c, err = x.export(br.value(g), depth+1)
		case fromGo:
			if err = x.countNodes(1); err == nil {
				c = exported{val: g, size: 1}
			}
		case jv == nil:
			if err = x.countNodes(1); err == nil {
				c = exported{size: 1}
			}
		default:
			c, err = x.export(jv, depth+1)
		}
		if err != nil {
			return nil, err
		}
		return take(c), nil
	}

	if isArray {
		var n int64
		if la != nil {
			n = int64(la.n)
		} else if l := obj.Get("length"); l != nil {
			n = l.ToInteger()
		}
		n = max(n, 0)
		// Every slot is a value (a hole encodes as null): count them all
		// before allocating or reading any.
		if n > int64(MaxResultNodes-x.nodes) {
			return exported{}, errTooLarge()
		}
		if err := x.countNodes(int(n)); err != nil {
			return exported{}, err
		}
		res.size += int(n)
		arr := make([]any, n)
		for i := int64(0); i < n; i++ {
			var jv goja.Value
			var g any
			var fromGo bool
			if la != nil {
				jv, g, fromGo = la.element(int(i))
			} else {
				jv = obj.Get(strconv.FormatInt(i, 10))
			}
			if jv == nil && !fromGo {
				continue // hole, already counted
			}
			// The slot was counted above.
			x.nodes--
			res.size--
			ev, err := elem(jv, g, fromGo)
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
			var jv goja.Value
			var g any
			fromGo := false
			if lo != nil {
				if val, ok := lo.vals[k]; ok {
					jv = val
				} else {
					g, fromGo = lo.origGet(k)
				}
			} else {
				jv = obj.Get(k)
			}
			ev, err := elem(jv, g, fromGo)
			if err != nil {
				return exported{}, err
			}
			m[k] = ev
		}
		res.val = m
	}
	res.height++
	if len(refs) > 0 {
		res.refs = &refNode{kids: refs}
	}
	x.done[obj] = res
	return res, nil
}
