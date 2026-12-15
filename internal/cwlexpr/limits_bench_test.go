package cwlexpr

import "testing"

// Small expressions, as most CWL documents hold: the per-evaluation set-up
// (VM, guards, time limit) dominates.
func BenchmarkEvaluate_SmallParamRef(b *testing.B) {
	e := NewEvaluator(nil)
	ctx := NewContext(map[string]any{"x": int64(41)})
	for i := 0; i < b.N; i++ {
		if _, err := e.Evaluate("$(inputs.x + 1)", ctx); err != nil {
			b.Fatal(err)
		}
	}
}

func BenchmarkEvaluate_SmallCodeBlock(b *testing.B) {
	e := NewEvaluator(nil)
	ctx := NewContext(map[string]any{"f": map[string]any{"class": "File", "basename": "a.txt"}})
	for i := 0; i < b.N; i++ {
		if _, err := e.Evaluate("${ return inputs.f.basename.split('.')[0] + '.out'; }", ctx); err != nil {
			b.Fatal(err)
		}
	}
}

func BenchmarkEvaluate_SmallParamRefNoTimeLimit(b *testing.B) {
	defer SetTimeLimit(TimeLimit())
	SetTimeLimit(0)
	BenchmarkEvaluate_SmallParamRef(b)
}
