package cwlexpr

import (
	"fmt"
	"reflect"
	"strings"
	"testing"
	"time"
)

func samePtr(a, b any) bool {
	return reflect.ValueOf(a).Pointer() == reflect.ValueOf(b).Pointer()
}

func bigDir(n int) map[string]any {
	listing := make([]any, n)
	for i := range listing {
		listing[i] = map[string]any{"class": "File", "basename": "f"}
	}
	return map[string]any{"class": "Directory", "listing": listing}
}

func deepInput(n int) any {
	var v any = []any{}
	for i := 1; i < n; i++ {
		v = []any{v}
	}
	return v
}

// Holes count against the size cap before anything is allocated or read.
func TestEvaluate_ArrayHolesCount(t *testing.T) {
	limitStack(t)
	start := time.Now()
	_, err := NewEvaluator(nil).Evaluate(`${ var r = []; for (var i = 0; i < 300; i++) { var a = []; a.length = 3999000; r.push(a); } return r; }`, NewContext(nil))
	if err == nil || !strings.Contains(err.Error(), "more than") {
		t.Errorf("err = %v, want size cap", err)
	}
	if d := time.Since(start); d > 5*time.Second {
		t.Errorf("took %v", d)
	}
}

// Caller data returned unchanged is not walked or capped the first time;
// repeating it is charged with its full size.
func TestEvaluate_CallerDataPassesThrough(t *testing.T) {
	limitStack(t)
	dir := bigDir(450_000)
	deep := deepInput(2000)
	ctx := NewContext(map[string]any{"dir": dir, "deep": deep})
	eval := NewEvaluator(nil)

	start := time.Now()
	passes := []struct {
		expr string
		pick func(any) any
		want any
	}{
		{`${ return inputs.dir; }`, func(g any) any { return g }, dir},
		{`${ return {out: inputs.dir}; }`, func(g any) any { return g.(map[string]any)["out"] }, dir},
		{`${ return [inputs.dir, inputs.deep]; }`, func(g any) any { return g.([]any)[1] }, deep},
		{`${ return {a: {b: inputs.deep}}; }`, func(g any) any { return g.(map[string]any)["a"].(map[string]any)["b"] }, deep},
	}
	for _, p := range passes {
		got, err := eval.Evaluate(p.expr, ctx)
		if err != nil {
			t.Fatalf("%s: %v", p.expr, err)
		}
		if !samePtr(p.pick(got), p.want) {
			t.Errorf("%s: caller data not returned as is", p.expr)
		}
	}
	if d := time.Since(start); d > time.Second {
		t.Errorf("pass-through took %v", d)
	}
	// .length on a big input needs no export.
	if got, err := eval.Evaluate(`$(inputs.dir.listing.length)`, ctx); err != nil || got != int64(450_000) {
		t.Errorf("length: %v, %v", got, err)
	}

	start = time.Now()
	for _, expr := range []string{
		`${ var r = []; for (var i = 0; i < 1000000; i++) { r.push(inputs.dir); } return r; }`,
		`${ var o = [inputs.dir]; var r = []; for (var i = 0; i < 100; i++) { r.push(o); } return r; }`,
		`${ var r = []; for (var i = 0; i < 10; i++) { r.push(inputs.dir.listing); } return r; }`,
	} {
		if _, err := eval.Evaluate(expr, ctx); err == nil || !strings.Contains(err.Error(), "more than") {
			t.Errorf("%s: err = %v, want size cap", expr, err)
		}
	}
	if d := time.Since(start); d > 10*time.Second {
		t.Errorf("repeats took %v", d)
	}
	// A few repeats of small data are fine and stay shared.
	got, err := eval.Evaluate(`${ return [inputs.dir.listing[0], inputs.dir.listing[0]]; }`, ctx)
	if err != nil || !samePtr(got.([]any)[0], got.([]any)[1]) {
		t.Errorf("small repeat: %v", err)
	}
}

// Writes through one alias of caller data show through the other.
func TestEvaluate_AliasedWrites(t *testing.T) {
	limitStack(t)
	eval := NewEvaluator(nil)
	mk := func() (*Context, map[string]any) {
		f := map[string]any{"class": "File", "basename": "a"}
		return NewContext(map[string]any{"f": f}).WithSelf(f), f
	}

	ctx, f := mk()
	got, err := eval.Evaluate(`${ self.basename = "z"; return inputs; }`, ctx)
	if err != nil {
		t.Fatal(err)
	}
	if b := got.(map[string]any)["f"].(map[string]any)["basename"]; b != "z" {
		t.Errorf("self write via inputs: basename = %v", b)
	}
	if f["basename"] != "a" {
		t.Error("caller data changed")
	}

	ctx, _ = mk()
	got, err = eval.Evaluate(`${ inputs.f.x = 1; return self; }`, ctx)
	if err != nil {
		t.Fatal(err)
	}
	if x := got.(map[string]any)["x"]; x != int64(1) {
		t.Errorf("inputs write via self: x = %v", x)
	}

	// The same Go map under two keys, one of them never read.
	m := map[string]any{"k": "v"}
	ctx = NewContext(map[string]any{"a": m, "c": map[string]any{"inner": m}})
	got, err = eval.Evaluate(`${ inputs.a.x = 1; return inputs.c; }`, ctx)
	if err != nil {
		t.Fatal(err)
	}
	if x := got.(map[string]any)["inner"].(map[string]any)["x"]; x != int64(1) {
		t.Errorf("unread alias: x = %v", x)
	}
	// Written below a read child: the parent is rebuilt.
	got, err = eval.Evaluate(`${ var c = inputs.c; c.inner.y = 2; return inputs; }`, ctx)
	if err != nil {
		t.Fatal(err)
	}
	if y := got.(map[string]any)["a"].(map[string]any)["y"]; y != int64(2) {
		t.Errorf("parent of written child: y = %v", y)
	}
}

// Reading never changes Go types; only written containers are rebuilt, and
// their unchanged entries keep their Go types.
func TestEvaluate_ReadKeepsGoTypes(t *testing.T) {
	limitStack(t)
	eval := NewEvaluator(nil)
	big := int64(1)<<60 + 1
	f := map[string]any{"class": "File", "size": float64(3), "n": 5, "secondaryFiles": []any{map[string]any{"class": "File"}}}
	l := []any{int64(2), big}
	ctx := NewContext(map[string]any{"f": f, "l": l})

	got, err := eval.Evaluate(`${ var s = inputs.f.secondaryFiles; var t = inputs.f.size + s.length; return inputs.f; }`, ctx)
	if err != nil || !samePtr(got, f) {
		t.Errorf("read then return: %#v, %v", got, err)
	}
	got, err = eval.Evaluate(`$(inputs.f.size)`, ctx)
	if err != nil || got != int64(3) {
		t.Errorf("size read: %#v, %v", got, err) // a JS number, as on main
	}

	got, err = eval.Evaluate(`${ var c = inputs.l.slice().sort(); return [c, inputs.l]; }`, ctx)
	if err != nil {
		t.Fatal(err)
	}
	r := got.([]any)
	// Numbers above 2^53 become JavaScript doubles once read (goja, as on
	// main); the untouched original keeps its exact value.
	if !reflect.DeepEqual(r[0], []any{float64(big), int64(2)}) || !samePtr(r[1], l) {
		t.Errorf("sort a copy: %#v", r)
	}
	got, err = eval.Evaluate(`${ inputs.l.sort(); return inputs.l; }`, ctx)
	if err != nil || !reflect.DeepEqual(got, []any{float64(big), int64(2)}) {
		t.Errorf("sort in place: %#v, %v", got, err)
	}
	if !reflect.DeepEqual(l, []any{int64(2), big}) {
		t.Errorf("caller slice changed: %#v", l)
	}

	got, err = eval.Evaluate(`${ inputs.f.y = 1; return inputs.f; }`, ctx)
	if err != nil {
		t.Fatal(err)
	}
	m := got.(map[string]any)
	if m["n"] != 5 || m["size"] != float64(3) || m["y"] != int64(1) || !samePtr(m["secondaryFiles"], f["secondaryFiles"]) {
		t.Errorf("written map: %#v", m)
	}
}

func TestEvaluate_Arguments(t *testing.T) {
	got, err := NewEvaluator(nil).Evaluate(`${ return (function() { return arguments; })(1, 2); }`, NewContext(nil))
	if err != nil || !reflect.DeepEqual(got, []any{int64(1), int64(2)}) {
		t.Errorf("arguments: %#v, %v", got, err)
	}
}

func TestEvaluate_CallStackLimit(t *testing.T) {
	limitStack(t)
	eval := NewEvaluator(nil)
	for _, expr := range []string{
		`${ function f() { f(); } f(); return 1; }`,
		`${ function f() { return [0].map(f); } return f(); }`,
	} {
		start := time.Now()
		_, err := eval.Evaluate(expr, NewContext(nil))
		if err == nil || !strings.Contains(err.Error(), "call depth limit") {
			t.Errorf("%s: err = %v", expr, err)
		}
		if d := time.Since(start); d > 5*time.Second {
			t.Errorf("%s: took %v", expr, d)
		}
	}
	got, err := eval.Evaluate(`${ function f(n) { return n == 0 ? 0 : 1 + f(n - 1); } return f(1000); }`, NewContext(nil))
	if err != nil || got != int64(1000) {
		t.Errorf("1000 frames: %v, %v", got, err)
	}
	got, err = eval.Evaluate(fmt.Sprintf(`${ function f(n) { return n == 0 ? [] : [0].map(function() { return f(n - 1); }); } f(%d); return 1; }`, 1000), NewContext(nil))
	if err != nil || got != int64(1) {
		t.Errorf("1000 native frames: %v, %v", got, err)
	}
}
