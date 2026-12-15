package cwlexpr

import (
	"errors"
	"fmt"
	"reflect"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"
	"unicode/utf8"

	"github.com/dop251/goja"
	"github.com/dop251/goja/ast"
)

// DefaultTimeLimit is the wall-clock time one evaluation may take unless
// SetTimeLimit says otherwise.
const DefaultTimeLimit = 30 * time.Second

// MaxNestingDepth bounds how deep goja's own recursive built-ins walk
// nested data: JSON.parse (also its reviver walk), JSON.stringify,
// Array.prototype.flat and the conversion of arrays to text (join,
// toString, toLocaleString, so String(x), x + "" and template literals).
// They recurse in Go once per level, without the JavaScript call depth
// limit, so data a few hundred thousand levels deep (caller data or built
// by the script) ends in a fatal, unrecoverable Go stack overflow, and
// their cycle checks cost time quadratic in depth while the time limit
// cannot stop them. The bound holds for all of them together: a walk
// started from inside another (a toJSON or getter calling JSON.stringify)
// has what the outer one left.
const MaxNestingDepth = 1000

// MaxInputDepth bounds the nesting of caller data (inputs, self) an
// expression can read: twice what a JSON document may hold (Go's decoder
// refuses more than 10,000 levels), and far below the depth at which an
// unguarded built-in walking it would exhaust the Go stack.
const MaxInputDepth = 20_000

// MaxResultStringBytes bounds the text in one expression result: the bytes
// of all strings and object keys the script put into it, and of typed
// arrays and ArrayBuffers in it, and the length of a result turned into
// text (string interpolation).
const MaxResultStringBytes = 64 << 20

// MaxErrorTextBytes bounds the text of an evaluation error; a longer one is
// cut and ends with truncatedSuffix.
const MaxErrorTextBytes = 4 << 10

const truncatedSuffix = " ... (error text truncated)"

var timeLimit atomic.Int64

func init() { timeLimit.Store(int64(DefaultTimeLimit)) }

// SetTimeLimit sets the wall-clock time one evaluation (expressionLib
// included) may take for every Evaluator of the process; 0 or less means
// no limit. An evaluation over the limit is interrupted and fails.
func SetTimeLimit(d time.Duration) { timeLimit.Store(int64(d)) }

// TimeLimit returns the limit SetTimeLimit set.
func TimeLimit() time.Duration { return time.Duration(timeLimit.Load()) }

var proxyType = reflect.TypeOf(goja.Proxy{})

// cutError is an evaluation error whose text was cut to MaxErrorTextBytes.
type cutError struct {
	msg string
	err error
}

func (e *cutError) Error() string { return e.msg }
func (e *cutError) Unwrap() error { return e.err }

// cutErrorText returns err, or an error wrapping it whose text is cut to
// MaxErrorTextBytes (at a character boundary) when its own is longer.
func cutErrorText(err error) error {
	msg := err.Error()
	if len(msg) <= MaxErrorTextBytes {
		return err
	}
	n := MaxErrorTextBytes - len(truncatedSuffix)
	for n > 0 && !utf8.RuneStart(msg[n]) {
		n--
	}
	return &cutError{msg: strings.ToValidUTF8(msg[:n], "") + truncatedSuffix, err: err}
}

// opaqueBytes returns the size of the data in a value the result exporter
// takes as one value without walking it: a typed array or an ArrayBuffer
// (a wrapped string is walked as an object).
func opaqueBytes(v any) int {
	if ab, ok := v.(goja.ArrayBuffer); ok {
		return len(ab.Bytes())
	}
	rv := reflect.ValueOf(v)
	if rv.Kind() != reflect.Slice {
		return 0
	}
	switch rv.Type().Elem().Kind() {
	case reflect.Int8, reflect.Int16, reflect.Int32, reflect.Int64,
		reflect.Uint8, reflect.Uint16, reflect.Uint32, reflect.Uint64,
		reflect.Float32, reflect.Float64:
		return rv.Len() * int(rv.Type().Elem().Size())
	}
	return 0
}

// errTimeLimit is the value the time limit interrupts a VM with.
var errTimeLimit = errors.New("time limit")

// watch interrupts a VM when the time limit has passed. Watches are
// reused, so that an evaluation allocates no timer.
type watch struct {
	t  *time.Timer
	vm atomic.Pointer[goja.Runtime]
	// fired stays set once the limit has passed: goja clears the interrupt
	// when the run it stopped returns, and the timer fires only once.
	fired atomic.Bool
}

var watches sync.Pool

// startWatch starts watching vm for d.
func startWatch(vm *goja.Runtime, d time.Duration) *watch {
	w, _ := watches.Get().(*watch)
	if w == nil {
		w = &watch{}
		w.vm.Store(vm)
		w.t = time.AfterFunc(d, w.fire)
		return w
	}
	w.vm.Store(vm)
	w.t.Reset(d)
	return w
}

func (w *watch) fire() {
	w.fired.Store(true)
	if vm := w.vm.Load(); vm != nil {
		vm.Interrupt(errTimeLimit)
	}
}

// stop ends the watch; it is reused only when its timer had not fired.
func (w *watch) stop() {
	w.vm.Store(nil)
	if w.t.Stop() {
		watches.Put(w)
	}
}

// script runs the scripts of one evaluation in its VM. The native guards
// cost more than a small evaluation itself, so they are installed only
// before the first script that is not plain (see plainProgram): plain
// scripts cannot build deep data or call a guarded built-in, and caller
// data deeper than MaxNestingDepth cannot be read (jsBridge).
type script struct {
	vm      *goja.Runtime
	w       *watch // nil: no time limit
	guarded bool
}

// run runs src. Once the time limit has passed, every run fails with it,
// also when the run it interrupted had its error dropped.
func (s *script) run(src string) (goja.Value, error) {
	if s.expired() {
		return nil, errTimeLimit
	}
	v, err := s.runScript(src)
	if s.expired() {
		return nil, errTimeLimit
	}
	return v, err
}

func (s *script) expired() bool { return s.w != nil && s.w.fired.Load() }

func (s *script) runScript(src string) (goja.Value, error) {
	prg, err := goja.Parse("", src)
	if err == nil {
		if !s.guarded && !plainProgram(prg) {
			installNativeGuards(s.vm)
			s.guarded = true
		}
		var p *goja.Program
		if p, err = goja.CompileAST(prg, false); err == nil {
			return s.vm.RunProgram(p)
		}
	}
	// Reported as RunString reports it.
	return s.vm.RunString(src)
}

// plainProgram reports whether prg is a list of expression statements
// made only of names, literals, property reads and operators: no calls,
// functions, loops, declarations, assignments, spreads, getters or tagged
// templates. Run without user code, such a script reaches built-ins only
// through the implicit conversions of its operators.
func plainProgram(prg *ast.Program) bool {
	if len(prg.DeclarationList) > 0 {
		return false
	}
	for _, st := range prg.Body {
		es, ok := st.(*ast.ExpressionStatement)
		if !ok || !plainExpr(es.Expression) {
			return false
		}
	}
	return true
}

func plainExpr(e ast.Expression) bool {
	switch e := e.(type) {
	case *ast.Identifier, *ast.ThisExpression, *ast.NullLiteral, *ast.BooleanLiteral,
		*ast.NumberLiteral, *ast.StringLiteral:
		return true
	case *ast.TemplateLiteral:
		return e.Tag == nil && plainExprs(e.Expressions)
	case *ast.DotExpression:
		return plainExpr(e.Left)
	case *ast.BracketExpression:
		return plainExpr(e.Left) && plainExpr(e.Member)
	case *ast.OptionalChain:
		return plainExpr(e.Expression)
	case *ast.Optional:
		return plainExpr(e.Expression)
	case *ast.BinaryExpression:
		return plainExpr(e.Left) && plainExpr(e.Right)
	case *ast.UnaryExpression:
		return plainExpr(e.Operand)
	case *ast.ConditionalExpression:
		return plainExpr(e.Test) && plainExpr(e.Consequent) && plainExpr(e.Alternate)
	case *ast.SequenceExpression:
		return plainExprs(e.Sequence)
	case *ast.ArrayLiteral:
		for _, v := range e.Value {
			if v != nil && !plainExpr(v) { // nil: a hole
				return false
			}
		}
		return true
	case *ast.ObjectLiteral:
		for _, p := range e.Value {
			switch p := p.(type) {
			case *ast.PropertyKeyed:
				if p.Kind != ast.PropertyKindValue || !plainExpr(p.Key) || !plainExpr(p.Value) {
					return false
				}
			case *ast.PropertyShort:
				if p.Initializer != nil {
					return false
				}
			default:
				return false
			}
		}
		return true
	}
	return false
}

func plainExprs(es []ast.Expression) bool {
	for _, e := range es {
		if !plainExpr(e) {
			return false
		}
	}
	return true
}

// nativeGuards replaces the recursive built-ins of one VM with versions
// that keep the nesting they walk within MaxNestingDepth (see there).
type nativeGuards struct {
	vm *goja.Runtime
	// depth is the nesting the guarded walks now on the Go stack take.
	depth int
}

// installNativeGuards replaces JSON.parse, JSON.stringify,
// Array.prototype.join, toLocaleString and flat in vm. The originals stay
// reachable only from Go.
func installNativeGuards(vm *goja.Runtime) {
	g := &nativeGuards{vm: vm}
	json := vm.Get("JSON").(*goja.Object)
	g.replace(json, "parse", 2, g.parse)
	g.replace(json, "stringify", 3, g.stringify)
	arrayProto := vm.NewArray().Prototype()
	g.replace(arrayProto, "join", 1, g.nested("Array.prototype.join"))
	g.replace(arrayProto, "toLocaleString", 0, g.nested("Array.prototype.toLocaleString"))
	g.replace(arrayProto, "flat", 0, g.flat)
}

// replace swaps obj[name] for the function wrap builds around the
// original, with the original's name and length.
func (g *nativeGuards) replace(obj *goja.Object, name string, length int, wrap func(orig goja.Callable) func(goja.FunctionCall) goja.Value) {
	orig, _ := goja.AssertFunction(obj.Get(name))
	fn := g.vm.ToValue(wrap(orig)).(*goja.Object)
	_ = fn.DefineDataProperty("name", g.vm.ToValue(name), goja.FLAG_FALSE, goja.FLAG_TRUE, goja.FLAG_FALSE)
	_ = fn.DefineDataProperty("length", g.vm.ToValue(length), goja.FLAG_FALSE, goja.FLAG_TRUE, goja.FLAG_FALSE)
	_ = obj.Set(name, fn)
}

// throwTooDeep throws the error of a guarded walk refused for its depth.
func (g *nativeGuards) throwTooDeep(what string) {
	panic(g.vm.NewTypeError(fmt.Sprintf("%s: value is nested deeper than %d levels", what, MaxNestingDepth)))
}

// call calls a JavaScript function from a guarded walk, rethrowing what it
// throws (an interrupt included) to the script.
func call(fn goja.Callable, this goja.Value, args ...goja.Value) goja.Value {
	v, err := fn(this, args...)
	if err != nil {
		panic(err)
	}
	return v
}

// isArray is the IsArray of the specification (a proxy counts as its
// target).
func (g *nativeGuards) isArray(o *goja.Object) bool {
	for o.ExportType() == proxyType {
		t := o.Export().(goja.Proxy).Target()
		if t == nil {
			panic(g.vm.NewTypeError("Cannot perform 'IsArray' on a proxy that has been revoked"))
		}
		o = t
	}
	return o.ClassName() == "Array"
}

// nested guards a built-in that recurses through the data by calling
// itself again (join through toString, toLocaleString): one level a call.
func (g *nativeGuards) nested(what string) func(goja.Callable) func(goja.FunctionCall) goja.Value {
	return func(orig goja.Callable) func(goja.FunctionCall) goja.Value {
		return func(c goja.FunctionCall) goja.Value {
			if g.depth >= MaxNestingDepth {
				g.throwTooDeep(what)
			}
			g.depth++
			defer func() { g.depth-- }()
			return call(orig, c.This, c.Arguments...)
		}
	}
}

// flat runs the original with its depth argument capped to the nesting
// left; when the cap applied and the result still holds an array, the
// data was nested deeper and the call is refused.
func (g *nativeGuards) flat(orig goja.Callable) func(goja.FunctionCall) goja.Value {
	return func(c goja.FunctionCall) goja.Value {
		avail := int64(MaxNestingDepth - g.depth)
		n := int64(1)
		args := c.Arguments
		if len(args) > 0 {
			n = args[0].ToInteger()
			args = []goja.Value{g.vm.ToValue(min(n, avail))}
		}
		capped := n > avail
		n = max(min(n, avail), 0)
		g.depth += int(n)
		res := call(orig, c.This, args...)
		g.depth -= int(n)
		if capped {
			o := res.(*goja.Object)
			l := o.Get("length").ToInteger()
			for i := int64(0); i < l; i++ {
				if e, ok := o.Get(strconv.FormatInt(i, 10)).(*goja.Object); ok && g.isArray(e) {
					g.throwTooDeep("Array.prototype.flat")
				}
			}
		}
		return res
	}
}

// parse checks the nesting of the JSON text before the original parses it
// (without reviver), then walks a reviver over the result itself, bounded.
func (g *nativeGuards) parse(orig goja.Callable) func(goja.FunctionCall) goja.Value {
	return func(c goja.FunctionCall) goja.Value {
		textArg := c.Argument(0)
		text := textArg.String()
		if _, isObj := textArg.(*goja.Object); isObj {
			textArg = g.vm.ToValue(text) // converted once, as the original does
		}
		if jsonTextDepth(text) > MaxNestingDepth-g.depth {
			g.throwTooDeep("JSON.parse")
		}
		reviver, ok := goja.AssertFunction(c.Argument(1))
		if !ok {
			args := []goja.Value{textArg}
			if len(c.Arguments) > 1 {
				args = append(args, c.Arguments[1])
			}
			return call(orig, c.This, args...)
		}
		value := call(orig, c.This, textArg)
		root := g.vm.NewObject()
		_ = root.Set("", value)
		return g.revive(reviver, root, "")
	}
}

// jsonTextDepth returns the deepest nesting of arrays and objects in JSON
// text. Up to its first error the parser sees the same brackets and
// strings, so it never nests deeper than this.
func jsonTextDepth(s string) int {
	depth, deepest := 0, 0
	inString, escaped := false, false
	for i := 0; i < len(s); i++ {
		c := s[i]
		switch {
		case inString:
			switch {
			case escaped:
				escaped = false
			case c == '\\':
				escaped = true
			case c == '"':
				inString = false
			}
		case c == '"':
			inString = true
		case c == '[' || c == '{':
			depth++
			deepest = max(deepest, depth)
		case c == ']' || c == '}':
			depth--
		}
	}
	return deepest
}

// revive is the reviver walk of JSON.parse (InternalizeJSONProperty, as
// goja does it), one nesting level a call.
func (g *nativeGuards) revive(reviver goja.Callable, holder *goja.Object, name string) goja.Value {
	value := holder.Get(name)
	if value == nil {
		value = goja.Undefined()
	}
	if obj, ok := value.(*goja.Object); ok {
		if g.depth >= MaxNestingDepth {
			g.throwTooDeep("JSON.parse")
		}
		g.depth++
		defer func() { g.depth-- }()
		var keys []string
		if g.isArray(obj) {
			l := max(obj.Get("length").ToInteger(), 0)
			for i := int64(0); i < l; i++ {
				keys = append(keys, strconv.FormatInt(i, 10))
			}
		} else {
			keys = obj.Keys()
		}
		for _, k := range keys {
			v := g.revive(reviver, obj, k)
			if goja.IsUndefined(v) {
				_ = obj.Delete(k)
			} else {
				_ = obj.DefineDataProperty(k, v, goja.FLAG_TRUE, goja.FLAG_TRUE, goja.FLAG_TRUE)
			}
		}
	}
	return call(reviver, holder, g.vm.ToValue(name), value)
}

// stringify runs the original with a replacer function that sees every
// value before it is serialized, with the object holding it: it keeps the
// objects being serialized on a stack, so it knows each one's depth and
// refuses to let the walk go deeper than allowed. A replacer the caller
// gave keeps its effect: a function is called first, a property list is
// applied by handing the original a view of each object with just those
// properties, in that order (with a cycle check of its own, as each view
// is a new object).
func (g *nativeGuards) stringify(orig goja.Callable) func(goja.FunctionCall) goja.Value {
	return func(c goja.FunctionCall) goja.Value {
		var userFn goja.Callable
		var props []string
		hasList := false
		if r, ok := c.Argument(1).(*goja.Object); ok {
			if g.isArray(r) {
				hasList = true
				props = g.propertyList(r)
			} else if fn, ok := goja.AssertFunction(r); ok {
				userFn = fn
			}
		}
		type entry struct{ shown, orig *goja.Object }
		var stack []entry
		started := false
		defer func() { g.depth -= len(stack) }()
		replacer := func(rc goja.FunctionCall) goja.Value {
			holder, _ := rc.This.(*goja.Object)
			key, value := rc.Argument(0), rc.Argument(1)
			if userFn != nil {
				value = call(userFn, holder, key, value)
			}
			if started {
				for len(stack) > 0 && stack[len(stack)-1].shown != holder {
					stack = stack[:len(stack)-1]
					g.depth--
				}
				if len(stack) == 0 {
					panic(g.vm.NewTypeError("JSON.stringify: lost track of the value being serialized"))
				}
			}
			started = true
			o, ok := value.(*goja.Object)
			if !ok || !g.descends(o) {
				return value
			}
			e := entry{o, o}
			if hasList && !g.isArray(o) {
				for _, s := range stack {
					if s.orig == o {
						panic(g.vm.NewTypeError("Converting circular structure to JSON"))
					}
				}
				e.shown = g.withProperties(o, props)
				value = e.shown
			}
			if g.depth >= MaxNestingDepth {
				g.throwTooDeep("JSON.stringify")
			}
			stack = append(stack, e)
			g.depth++
			return value
		}
		return call(orig, c.This, c.Argument(0), g.vm.ToValue(replacer), c.Argument(2))
	}
}

// descends reports whether JSON.stringify serializes o's contents: not for
// a function or a wrapped primitive.
func (g *nativeGuards) descends(o *goja.Object) bool {
	if _, callable := goja.AssertFunction(o); callable {
		return false
	}
	switch o.ClassName() {
	case "Number", "String", "Boolean", "BigInt", "Symbol":
		return false
	}
	return true
}

// propertyList builds the property list of an array replacer as goja does:
// strings and numbers (also wrapped), each once, in order.
func (g *nativeGuards) propertyList(r *goja.Object) []string {
	l := max(r.Get("length").ToInteger(), 0)
	seen := make(map[string]bool)
	var props []string
	for i := int64(0); i < l; i++ {
		v := r.Get(strconv.FormatInt(i, 10))
		if v == nil {
			continue
		}
		if o, ok := v.(*goja.Object); ok {
			if cl := o.ClassName(); cl != "Number" && cl != "String" {
				continue
			}
		} else {
			switch v.ExportType().Kind() {
			case reflect.String, reflect.Int64, reflect.Float64:
			default:
				continue
			}
		}
		name := v.String()
		if !seen[name] {
			seen[name] = true
			props = append(props, name)
		}
	}
	return props
}

// withProperties returns a view of o with just the properties props, in
// that order, each read from o when it is serialized.
func (g *nativeGuards) withProperties(o *goja.Object, props []string) *goja.Object {
	keys := make([]any, len(props))
	for i, p := range props {
		keys[i] = p
	}
	p := g.vm.NewProxy(g.vm.NewObject(), &goja.ProxyTrapConfig{
		OwnKeys: func(*goja.Object) *goja.Object { return g.vm.NewArray(keys...) },
		GetOwnPropertyDescriptor: func(*goja.Object, string) goja.PropertyDescriptor {
			return goja.PropertyDescriptor{Value: goja.Undefined(), Writable: goja.FLAG_TRUE, Enumerable: goja.FLAG_TRUE, Configurable: goja.FLAG_TRUE}
		},
		Get: func(_ *goja.Object, name string, _ goja.Value) goja.Value {
			if v := o.Get(name); v != nil {
				return v
			}
			return goja.Undefined()
		},
	})
	return g.vm.ToValue(p).(*goja.Object)
}
