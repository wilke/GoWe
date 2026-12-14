package cwlexpr

import (
	"fmt"
	"reflect"
	"runtime/debug"
	"strings"
	"testing"
	"time"
)

// limitStack makes a regression (an unbounded recursion over a refused
// value) fail fast instead of growing the stack to 1 GB first. A Go stack
// overflow is fatal either way; the checks under test run before any
// unbounded recursion, so the tests pass within this limit.
func limitStack(t *testing.T) {
	t.Helper()
	old := debug.SetMaxStack(64 << 20)
	t.Cleanup(func() { debug.SetMaxStack(old) })
}

func TestEvaluate_RefusesUnwalkableResults(t *testing.T) {
	limitStack(t)
	getterChain := `function mk() { var o = {}; Object.defineProperty(o, 'x', {enumerable: true, get: function() { return mk(); }}); return o; }`
	tests := []struct {
		name    string
		expr    string
		wantErr string
	}{
		{"cyclic object", `${ var o = {}; o.s = o; return {out: o}; }`, "cyclic"},
		{"cyclic array", `${ var a = []; a.push(a); return a; }`, "cyclic"},
		{"object in its own array", `${ var o = {}; o.l = [o]; return o; }`, "cyclic"},
		{"mutual cycle", `${ var a = {}; var b = {a: a}; a.b = b; return [a]; }`, "cyclic"},
		{"cyclic parameter reference", `$((function() { var o = {}; o.s = o; return o; })())`, "cyclic"},
		{"nested over the cap", fmt.Sprintf(`${ var a = []; for (var i = 0; i < %d; i++) { a = [a]; } return a; }`, MaxResultDepth+1), "deeper than"},
		{"100000 levels deep", `${ var a = []; for (var i = 0; i < 100000; i++) { a = [a]; } return a; }`, "deeper than"},
		{"getter returning new objects forever", `${ ` + getterChain + ` return mk(); }`, "deeper than"},
		{"getter chain in parameter reference", `$((function() { ` + getterChain + ` return mk(); })())`, "deeper than"},
		{"getter chain before length", `$((function() { ` + getterChain + ` return mk(); })().length)`, "returned undefined"},
		{"throwing getter", `${ var o = {}; Object.defineProperty(o, 'x', {enumerable: true, get: function() { throw new Error("boom"); }}); return o; }`, "boom"},
		{"exponential DAG", `${ var o = {}; for (var i = 0; i < 60; i++) { o = {a: o, b: o}; } return o; }`, "more than"},
		{"huge sparse array", `${ var a = []; a.length = 4000000000; return a; }`, "more than"},
		{"Map", `${ return new Map([[1, 2]]); }`, "Map"},
		{"Set", `${ return new Set([1]); }`, "Set"},
		{"cyclic code block with suffix", `${ var o = {}; o.s = o; return o; }-x`, "cyclic"},
		{"cyclic in interpolation", `x-$((function() { var o = {}; o.s = o; return o; })())`, "cyclic"},
	}
	eval := NewEvaluator(nil)
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			start := time.Now()
			got, err := eval.Evaluate(tt.expr, NewContext(map[string]any{}))
			if d := time.Since(start); d > 10*time.Second {
				t.Errorf("took %v", d)
			}
			if err == nil {
				t.Fatalf("Evaluate = %T, want error containing %q", got, tt.wantErr)
			}
			if !strings.Contains(err.Error(), tt.wantErr) {
				t.Fatalf("error %q, want it to contain %q", err, tt.wantErr)
			}
		})
	}
}

func TestEvaluate_AcceptsWalkableResults(t *testing.T) {
	limitStack(t)
	file := map[string]any{"class": "File", "location": "file:///d/a.txt", "basename": "a.txt", "size": int64(3)}
	ctx := NewContext(map[string]any{"f": file, "n": 3, "x": 1.5, "l": []any{"a", int64(2)}})
	eval := NewEvaluator(nil)

	deep := func(n int) any {
		var v any = []any{}
		for i := 1; i < n; i++ {
			v = []any{v}
		}
		return v
	}

	dag := func(n int) any {
		var v any = map[string]any{}
		for i := 0; i < n; i++ {
			v = map[string]any{"a": v, "b": v}
		}
		return v
	}

	tests := []struct {
		name string
		expr string
		want any
	}{
		{"int", `${ return 42; }`, int64(42)},
		{"float", `${ return 1.5; }`, 1.5},
		{"input int", `$(inputs.n)`, int64(3)},
		{"input float", `$(inputs.x)`, 1.5},
		{"null", `${ return null; }`, nil},
		{"undefined", `${ return undefined; }`, nil},
		{"string", `${ return "s"; }`, "s"},
		{"bool", `$(true)`, true},
		{"nested", `${ return {a: [1, {b: "c"}], d: null}; }`, map[string]any{"a": []any{int64(1), map[string]any{"b": "c"}}, "d": nil}},
		{"array with holes", `${ var a = [1]; a[2] = 3; return a; }`, []any{int64(1), nil, int64(3)}},
		{"File input", `$(inputs.f)`, file},
		{"input list", `$(inputs.l)`, []any{"a", int64(2)}},
		{"shared reference", `${ return {a: inputs.f, b: inputs.f}; }`, map[string]any{"a": file, "b": file}},
		{"shared JS object", `${ var o = {k: [1]}; return [o, o, {o: o}]; }`, []any{
			map[string]any{"k": []any{int64(1)}}, map[string]any{"k": []any{int64(1)}}, map[string]any{"o": map[string]any{"k": []any{int64(1)}}},
		}},
		{"small DAG", `${ var o = {}; for (var i = 0; i < 3; i++) { o = {a: o, b: o}; } return o; }`, dag(3)},
		{"nested just under the cap", fmt.Sprintf(`${ var a = []; for (var i = 1; i < %d; i++) { a = [a]; } return a; }`, MaxResultDepth), deep(MaxResultDepth)},
		{"interpolation", `n=$(inputs.n) $(inputs.l)`, `n=3 ["a", 2]`},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got, err := eval.Evaluate(tt.expr, ctx)
			if err != nil {
				t.Fatalf("Evaluate: %v", err)
			}
			if !reflect.DeepEqual(got, tt.want) {
				t.Fatalf("got %#v, want %#v", got, tt.want)
			}
		})
	}
}

// A script must not be able to write into the caller's inputs: such a write
// used to export the assigned value into the Go map (unboundedly, so a getter
// chain overflowed the stack inside the script run) and leave it there.
func TestEvaluate_ScriptWritesStayInVM(t *testing.T) {
	limitStack(t)
	file := map[string]any{"class": "File", "basename": "a.txt"}
	inputs := map[string]any{"f": file, "l": []any{int64(1)}}
	self := map[string]any{"k": "v"}
	ctx := NewContext(inputs).WithSelf(self)
	eval := NewEvaluator(nil)

	exprs := []string{
		`${ var o = {}; o.s = o; inputs.y = o; inputs.f.y = o; inputs.l.push(o); self.y = o; runtime.y = o; return 1; }`,
		`${ function mk() { var o = {}; Object.defineProperty(o, 'x', {enumerable: true, get: function() { return mk(); }}); return o; } inputs.y = mk(); inputs.f.y = mk(); return 1; }`,
	}
	for _, expr := range exprs {
		if _, err := eval.Evaluate(expr, ctx); err != nil {
			t.Fatalf("Evaluate: %v", err)
		}
	}
	if !reflect.DeepEqual(inputs, map[string]any{"f": map[string]any{"class": "File", "basename": "a.txt"}, "l": []any{int64(1)}}) {
		t.Errorf("inputs changed: %#v", inputs)
	}
	if !reflect.DeepEqual(self, map[string]any{"k": "v"}) {
		t.Errorf("self changed: %#v", self)
	}

	// Writes are visible to the script and in its result, not in inputs.
	got, err := eval.Evaluate(`${ inputs.l.push(3); inputs.f.basename = "b"; delete inputs.f.class; inputs.l.length = 1; inputs.l[2] = inputs.f; return [inputs.l, Object.keys(inputs.f), inputs.l.length, inputs.missing === undefined]; }`, ctx)
	if err != nil {
		t.Fatalf("Evaluate: %v", err)
	}
	want := []any{[]any{int64(1), nil, map[string]any{"basename": "b"}}, []any{"basename"}, int64(3), true}
	if !reflect.DeepEqual(got, want) {
		t.Errorf("got %#v, want %#v", got, want)
	}
	if !reflect.DeepEqual(inputs, map[string]any{"f": map[string]any{"class": "File", "basename": "a.txt"}, "l": []any{int64(1)}}) {
		t.Errorf("inputs changed: %#v", inputs)
	}
	// An untouched input comes back as the caller's own value, as before.
	got, err = eval.Evaluate(`$(inputs.f)`, ctx)
	if err != nil || reflect.ValueOf(got).Pointer() != reflect.ValueOf(file).Pointer() {
		t.Errorf("untouched input: %v, %v", got, err)
	}
	// Accessor properties cannot be planted on an input.
	if _, err := eval.Evaluate(`${ Object.defineProperty(inputs, 'x', {get: function() { return 1; }}); return 1; }`, ctx); err == nil {
		t.Error("accessor on inputs accepted")
	}
	// A nil inputs map or self is null, as goja shows a nil map.
	if got, err := eval.Evaluate(`$(inputs === null && self === null)`, NewContext(nil).WithSelf(map[string]any(nil))); err != nil || got != true {
		t.Errorf("nil inputs: %v, %v", got, err)
	}

	// Cyclic Go inputs (not something a caller hands over: its data comes
	// from a decoder) do not hang the views; repeating them is refused.
	cyc := map[string]any{}
	cyc["s"] = cyc
	if _, err := eval.Evaluate(`${ return [inputs.c, inputs.c]; }`, NewContext(map[string]any{"c": cyc})); err == nil || !strings.Contains(err.Error(), "cyclic") {
		t.Errorf("cyclic input: err = %v, want cyclic", err)
	}
	if got, err := eval.Evaluate(`$(inputs.c.s.s.s === inputs.c)`, NewContext(map[string]any{"c": cyc})); err != nil || got != true {
		t.Errorf("cyclic input identity: %v, %v", got, err)
	}
}

// A shared, non-cyclic object is accepted and exported once, shared in the
// Go result as goja's Export shares it; its expanded size still counts.
func TestEvaluate_SharedObjectsStayShared(t *testing.T) {
	limitStack(t)
	eval := NewEvaluator(nil)
	got, err := eval.Evaluate(`${ var o = 1; for (var i = 0; i < 20; i++) { o = [o, o]; } return o; }`, NewContext(nil))
	if err != nil {
		t.Fatalf("2^21 values: %v", err)
	}
	arr := got.([]any)
	if reflect.ValueOf(arr[0]).Pointer() != reflect.ValueOf(arr[1]).Pointer() {
		t.Error("shared array exported twice")
	}
	got, err = eval.Evaluate(`${ return {a: inputs.f, b: inputs.f}; }`, NewContext(map[string]any{"f": map[string]any{"class": "File"}}))
	if err != nil {
		t.Fatal(err)
	}
	m := got.(map[string]any)
	if reflect.ValueOf(m["a"]).Pointer() != reflect.ValueOf(m["b"]).Pointer() {
		t.Error("shared input exported twice")
	}

	start := time.Now()
	// Over the size cap once expanded: refused without expanding it.
	if _, err := eval.Evaluate(`${ var o = 1; for (var i = 0; i < 22; i++) { o = [o, o]; } return o; }`, NewContext(nil)); err == nil || !strings.Contains(err.Error(), "more than") {
		t.Errorf("2^23 values: err = %v", err)
	}
	// A shared object of height h reused at depth d counts as d+h levels.
	_, err = eval.Evaluate(fmt.Sprintf(`${ var d = []; for (var i = 1; i < %d; i++) { d = [d]; } var o = d; for (var i = 0; i < 10; i++) { o = [o]; } return [d, o]; }`, MaxResultDepth-5), NewContext(nil))
	if err == nil || !strings.Contains(err.Error(), "deeper than") {
		t.Errorf("deep shared object: err = %v", err)
	}
	if d := time.Since(start); d > 5*time.Second {
		t.Errorf("took %v", d)
	}
}

// The lazy views of inputs behave like plain JavaScript objects and arrays.
func TestEvaluate_InputViewsBehaveLikeJS(t *testing.T) {
	ctx := NewContext(map[string]any{
		"f": map[string]any{"class": "File", "basename": "a.txt", "size": int64(3)},
		"l": []any{int64(3), int64(1), int64(2)},
		"e": []any{},
	})
	eval := NewEvaluator(nil)
	tests := []struct {
		expr string
		want any
	}{
		{`$(Array.isArray(inputs.l))`, true},
		{`$(Array.isArray(inputs.e) && inputs.e.length === 0)`, true},
		{`$(JSON.stringify(inputs.f))`, `{"basename":"a.txt","class":"File","size":3}`},
		{`$(JSON.stringify(inputs.l))`, `[3,1,2]`},
		{`$(inputs.l.concat([4]).slice(1))`, []any{int64(1), int64(2), int64(4)}},
		{`$(inputs.l.slice().sort())`, []any{int64(1), int64(2), int64(3)}},
		{`$(Object.assign({}, inputs.f, {size: 4}).size)`, int64(4)},
		{`$(inputs.f.hasOwnProperty("class") && "basename" in inputs.f && !("x" in inputs.f))`, true},
		{`$(Object.keys(inputs.f).join(","))`, "basename,class,size"},
		{`${ var n = 0; for (var k in inputs.f) { n++; } return n; }`, int64(3)},
		{`$(inputs.l.indexOf(2))`, int64(2)},
		{`$(inputs.l.map(function(x) { return x * 2; }))`, []any{int64(6), int64(2), int64(4)}},
		{`$(inputs.f === inputs.f && inputs.l[0] === 3)`, true},
		{`${ var c = inputs.l; c.reverse(); return [c, inputs.l === c]; }`, []any{[]any{int64(2), int64(1), int64(3)}, true}},
	}
	for _, tt := range tests {
		got, err := eval.Evaluate(tt.expr, ctx)
		if err != nil {
			t.Errorf("%s: %v", tt.expr, err)
			continue
		}
		if !reflect.DeepEqual(got, tt.want) {
			t.Errorf("%s = %#v, want %#v", tt.expr, got, tt.want)
		}
	}
}
