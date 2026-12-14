package cwlexpr

import (
	"errors"
	"testing"

	"github.com/me/gowe/internal/loadcontents"
)

// A File marked unavailable is seen without contents; reading its contents
// fails the evaluation (also inside try/catch), every other use works and
// the exported value keeps the mark.
func TestEvaluate_UnavailableContents(t *testing.T) {
	marked := func() map[string]any {
		return map[string]any{"class": "File", "basename": "a.txt", loadcontents.UnavailableKey: true}
	}
	inputs := map[string]any{"f": marked(), "list": []any{marked()}, "rec": map[string]any{"g": marked()}, "n": 2}
	tests := []struct {
		expr    string
		wantErr bool
		check   func(any) bool
	}{
		{"$(inputs.f.contents)", true, nil},
		{"${ try { return inputs.f.contents } catch (e) { return 'x' } }", true, nil},
		{"$(inputs.list[0].contents)", true, nil},
		{"$(inputs.rec.g.contents === undefined)", true, nil},
		{"$(self.contents)", true, nil},
		{"$(inputs.f.basename)", false, func(v any) bool { return v == "a.txt" }},
		{"$(inputs.n + 1)", false, func(v any) bool { return v == int64(3) }},
		{"$(JSON.parse(JSON.stringify(inputs.f)).contents === undefined)", false, func(v any) bool { return v == true }},
		{"$(inputs.f)", false, func(v any) bool {
			m, _ := v.(map[string]any)
			_, has := m["contents"]
			return m != nil && !has && loadcontents.IsUnavailable(m)
		}},
		{"$(inputs.list)", false, func(v any) bool {
			l, _ := v.([]any)
			if len(l) != 1 {
				return false
			}
			m, _ := l[0].(map[string]any)
			return m != nil && loadcontents.IsUnavailable(m)
		}},
	}
	for _, tt := range tests {
		t.Run(tt.expr, func(t *testing.T) {
			ctx := NewContext(inputs).WithSelf(marked())
			got, err := NewEvaluator(nil).Evaluate(tt.expr, ctx)
			if tt.wantErr {
				if !errors.Is(err, ErrContentsUnavailable) {
					t.Fatalf("err = %v, want ErrContentsUnavailable", err)
				}
				return
			}
			if err != nil {
				t.Fatal(err)
			}
			if !tt.check(got) {
				t.Errorf("result = %#v", got)
			}
		})
	}
	if _, err := NewEvaluator(nil).Evaluate("$(inputs.f.contents)", NewContext(inputs)); err == nil || err.Error() != "contents of input f are not available to the server" {
		t.Errorf("message = %v", err)
	}
}
