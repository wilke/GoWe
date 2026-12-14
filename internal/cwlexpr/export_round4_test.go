package cwlexpr

import (
	"strings"
	"testing"
	"time"
)

// Whether a reference is charged does not depend on the order in which the
// result names a value and a part of it.
func TestEvaluate_CallerReferenceOrder(t *testing.T) {
	limitStack(t)
	files := make([]any, 510_000)
	for i := range files {
		// 8 values a File: the listing alone is over 4M values.
		files[i] = map[string]any{"class": "File", "basename": "f", "location": "l", "path": "p", "nameroot": "f", "nameext": "", "size": int64(1)}
	}
	dir := map[string]any{"class": "Directory", "listing": files}
	ctx := NewContext(map[string]any{"files": files, "dir": dir})
	eval := NewEvaluator(nil)
	for _, expr := range []string{
		`${ return {primary: inputs.files[0], all: inputs.files}; }`,
		`${ return {all: inputs.files, primary: inputs.files[0]}; }`,
		`${ return [inputs.dir.listing[0], inputs.dir]; }`,
		`${ return [inputs.dir, inputs.dir.listing[0]]; }`,
		`${ return [inputs.dir.listing[0], inputs.dir.listing[1], inputs.dir]; }`,
		`${ return [inputs.dir, inputs.dir.listing[0], inputs.dir.listing[1]]; }`,
	} {
		if _, err := eval.Evaluate(expr, ctx); err != nil {
			t.Errorf("%s: %v", expr, err)
		}
	}
	// The same large value twice is still charged, in either order.
	for _, expr := range []string{
		`${ return [inputs.dir.listing[0], inputs.dir, inputs.dir]; }`,
		`${ return [inputs.dir, inputs.dir, inputs.dir.listing[0]]; }`,
	} {
		if _, err := eval.Evaluate(expr, ctx); err == nil || !strings.Contains(err.Error(), "more than") {
			t.Errorf("%s: err = %v, want size cap", expr, err)
		}
	}
}

// Shrinking a view array with many sparse entries is linear overall.
func TestEvaluate_SparseShrinkIsFast(t *testing.T) {
	ctx := NewContext(map[string]any{"arr": []any{int64(1)}})
	start := time.Now()
	got, err := NewEvaluator(nil).Evaluate(`${ var a = inputs.arr; for (var i = 0; i < 100000; i++) { a[2 * i + 5] = i; } for (var i = 0; i < 100000; i++) { a.pop(); } return a.length; }`, ctx)
	if err != nil || got != int64(100004) {
		t.Errorf("got %v, %v", got, err)
	}
	if d := time.Since(start); d > 5*time.Second {
		t.Errorf("took %v", d)
	}
}

// A view array index or length beyond the result size cap is refused.
func TestEvaluate_ViewArrayLengthCapped(t *testing.T) {
	ctx := NewContext(map[string]any{"arr": []any{int64(1)}})
	eval := NewEvaluator(nil)
	for _, expr := range []string{
		`${ inputs.arr[4294967294] = 1; return Object.keys(inputs.arr).length; }`,
		`${ inputs.arr.length = 4000001; return 1; }`,
	} {
		start := time.Now()
		_, err := eval.Evaluate(expr, ctx)
		if err == nil || !strings.Contains(err.Error(), "result limit") {
			t.Errorf("%s: err = %v", expr, err)
		}
		if d := time.Since(start); d > 2*time.Second {
			t.Errorf("%s: took %v", expr, d)
		}
	}
	got, err := eval.Evaluate(`${ inputs.arr[3999999] = 1; return inputs.arr.length; }`, ctx)
	if err != nil || got != int64(4000000) {
		t.Errorf("index 3999999: %v, %v", got, err)
	}
}
