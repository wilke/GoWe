package cwlexpr

import (
	"fmt"
	"reflect"
	"runtime"
	"strings"
	"testing"
	"time"
)

// A write far past the end of an input array allocates nothing for the gap.
func TestEvaluate_SparseWritesStaySmall(t *testing.T) {
	limitStack(t)
	l := make([]any, 300)
	for i := range l {
		l[i] = map[string]any{"sf": []any{}}
	}
	ctx := NewContext(map[string]any{"l": l})
	eval := NewEvaluator(nil)

	var before, after runtime.MemStats
	runtime.GC()
	runtime.ReadMemStats(&before)
	got, err := eval.Evaluate(`${ for (var i = 0; i < inputs.l.length; i++) { inputs.l[i].sf[3999999] = 1; } var a = inputs.l[0].sf; return [a.length, a[5] === undefined, a[3999999], 3999999 in a]; }`, ctx)
	runtime.ReadMemStats(&after)
	if err != nil {
		t.Fatal(err)
	}
	if want := []any{int64(4000000), true, int64(1), true}; !reflect.DeepEqual(got, want) {
		t.Errorf("got %#v, want %#v", got, want)
	}
	if d := after.TotalAlloc - before.TotalAlloc; d > 64<<20 {
		t.Errorf("allocated %d MB", d>>20)
	}

	// Exported, the full length counts against the size cap.
	if _, err := eval.Evaluate(`${ inputs.l[0].sf[3999999] = 1; return inputs.l[0].sf; }`, ctx); err == nil || !strings.Contains(err.Error(), "more than") {
		t.Errorf("long sparse export: err = %v", err)
	}
	got, err = eval.Evaluate(`${ var s = inputs.l[0].sf; s[3] = 1; s.push(2); for (var i = 0; i < 1000; i++) { s.push(i); } s.length = 6; return s; }`, ctx)
	if want := []any{nil, nil, nil, int64(1), int64(2), int64(0)}; err != nil || !reflect.DeepEqual(got, want) {
		t.Errorf("sparse then push then shrink: %#v, %v", got, err)
	}
	got, err = eval.Evaluate(`${ var s = [1, 2]; var v = inputs.l[0].sf; v.push(1); v.push(2); v.length = 1; v[4] = 5; return [v, v.length, v[1] === undefined]; }`, ctx)
	if want := []any{[]any{int64(1), nil, nil, nil, int64(5)}, int64(5), true}; err != nil || !reflect.DeepEqual(got, want) {
		t.Errorf("push, shrink, write past end: %#v, %v", got, err)
	}
}

// Free references to caller data are disjoint; any overlapping reference is
// charged with its full size.
func TestEvaluate_CallerReferenceOverlap(t *testing.T) {
	limitStack(t)
	eval := NewEvaluator(nil)

	// A 9,000-deep chain with a large blob at the bottom, returned once per
	// level: every level but the first is charged.
	blob := make([]any, 1_000_000)
	for i := range blob {
		blob[i] = int64(i)
	}
	var d any = map[string]any{"blob": blob}
	for i := 0; i < 9000; i++ {
		d = map[string]any{"c": d}
	}
	start := time.Now()
	_, err := eval.Evaluate(`${ var r = [], x = inputs.d; while (x.c !== undefined) { r.push(x); x = x.c; } r.push(x); return r; }`, NewContext(map[string]any{"d": d}))
	if err == nil || !strings.Contains(err.Error(), "more than") {
		t.Errorf("chain: err = %v", err)
	}
	if el := time.Since(start); el > 5*time.Second {
		t.Errorf("chain took %v", el)
	}

	big := func() []any {
		v := make([]any, 2_100_000)
		for i := range v {
			v[i] = int64(i)
		}
		return v
	}
	x, y := big(), big()
	p := map[string]any{"x": x, "y": y}
	ctx := NewContext(map[string]any{"p": p})
	tests := []struct {
		expr string
		ok   bool
	}{
		{`${ return inputs.p; }`, true},
		{`${ return [inputs.p.x, inputs.p.y]; }`, true}, // disjoint siblings: free
		{`${ return [inputs.p.x, inputs.p]; }`, true},   // parent takes over, child charged 2.1M
		{`${ return [inputs.p.x, inputs.p.y, inputs.p]; }`, false},
		{`${ return [inputs.p, inputs.p.x, inputs.p.y]; }`, false},
		{`${ return [inputs.p, inputs.p.x]; }`, true}, // child charged 2.1M: fits
		{`${ return [inputs.p.x, inputs.p.x]; }`, true},
		{`${ return [inputs.p.x, inputs.p.x, inputs.p.x]; }`, false}, // same value again: charged
	}
	for _, tt := range tests {
		got, err := eval.Evaluate(tt.expr, ctx)
		if tt.ok && err != nil {
			t.Errorf("%s: %v", tt.expr, err)
		}
		if !tt.ok && (err == nil || !strings.Contains(err.Error(), "more than")) {
			t.Errorf("%s: err = %v, want size cap", tt.expr, err)
		}
		if tt.ok && tt.expr == `${ return [inputs.p.x, inputs.p.y]; }` {
			r := got.([]any)
			if !samePtr(r[0], x) || !samePtr(r[1], y) {
				t.Error("siblings not returned as is")
			}
		}
	}
}

func TestEvaluate_CallDepthMessages(t *testing.T) {
	limitStack(t)
	eval := NewEvaluator(nil)
	for _, expr := range []string{
		`${ function f() { f(); } f(); return 1; }`,
		`${ var o = {}; Object.defineProperty(o, 'x', {enumerable: true, get: function g() { return g(); }}); return o; }`,
	} {
		_, err := eval.Evaluate(expr, NewContext(nil))
		if want := fmt.Sprintf("expression exceeded the JavaScript call depth limit of %d", MaxCallStackSize); err == nil || err.Error() != want {
			t.Errorf("%s: err = %v", expr, err)
		}
	}
	// Callback recursion (three frames a level) reaches 2,000 levels.
	got, err := eval.Evaluate(`${ function f(n) { return n == 0 ? 0 : [0].map(function() { return f(n - 1); })[0] + 1; } return f(2000); }`, NewContext(nil))
	if err != nil || got != int64(2000) {
		t.Errorf("2000 callback levels: %v, %v", got, err)
	}
}

// .length evaluates a base with side effects once.
func TestEvaluate_LengthEvaluatesOnce(t *testing.T) {
	ctx := NewContext(map[string]any{"arr": []any{int64(1), int64(2)}})
	got, err := NewEvaluator(nil).Evaluate(`$((inputs.arr.push(1), inputs.arr).length)`, ctx)
	if err != nil || got != int64(3) {
		t.Errorf("got %v, %v; want 3", got, err)
	}
	// A plain reference is still checked.
	if _, err := NewEvaluator(nil).Evaluate(`$(inputs.n.length)`, NewContext(map[string]any{"n": 3})); err == nil || !strings.Contains(err.Error(), "non-array") {
		t.Errorf("number .length: %v", err)
	}
}

// A write to inputs does not make an untouched input below it look written.
func TestEvaluate_WriteAboveKeepsInputUntouched(t *testing.T) {
	files := []any{map[string]any{"class": "File"}}
	ctx := NewContext(map[string]any{"files": files})
	got, err := NewEvaluator(nil).Evaluate(`${ inputs.x = 1; return inputs.files; }`, ctx)
	if err != nil || !samePtr(got, files) {
		t.Errorf("got %#v, %v", got, err)
	}
}
