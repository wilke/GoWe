package cwlexpr

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"runtime"
	"runtime/debug"
	"strings"
	"testing"
	"time"
	"unicode/utf8"

	"github.com/dop251/goja"
)

// setTimeLimit sets the time limit for one test.
func setTimeLimit(t *testing.T, d time.Duration) {
	t.Helper()
	old := TimeLimit()
	SetTimeLimit(d)
	t.Cleanup(func() { SetTimeLimit(old) })
}

func TestEvaluate_TimeLimit(t *testing.T) {
	setTimeLimit(t, 200*time.Millisecond)
	const want = "expression exceeded the time limit of 200ms"
	tests := []struct {
		name string
		lib  []string
		expr string
	}{
		{"code block", nil, `${ while (true) {} }`},
		{"caught", nil, `${ try { while (true) {} } catch (e) { return 1; } finally { return 2; } }`},
		{"parameter reference", nil, `$((function() { for (;;) {} })())`},
		{"interpolated", nil, `a $(inputs.x) b $((function() { for (;;) {} })())`},
		{"expressionLib", []string{`while (true) {}`}, `$(inputs.x)`},
		{"lib function", []string{`function spin() { for (;;) {} }`}, `$(spin())`},
		{"getter run while exporting", nil, `${ var o = {}; Object.defineProperty(o, 'a', {enumerable: true, get: function() { for (;;) {} }}); return o; }`},
		{"toJSON in stringify", nil, `${ return JSON.stringify({toJSON: function() { for (;;) {} }}); }`},
		{"reviver", nil, `${ return JSON.parse('[1]', function(k, v) { for (;;) {} }); }`},
		{"sort comparator", nil, `${ return [2, 1].sort(function() { for (;;) {} }); }`},
		{"length of a getter", []string{`var foo = {get bar() { for (;;) {} }};`}, `$(foo.bar.length)`},
		{"length of a global getter", []string{`Object.defineProperty(this, 'g', {get: function() { for (;;) {} }});`}, `$(g.length)`},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			start := time.Now()
			_, err := NewEvaluator(tt.lib).Evaluate(tt.expr, NewContext(map[string]any{"x": int64(1)}))
			if err == nil || err.Error() != want {
				t.Fatalf("err = %v, want %q", err, want)
			}
			if el := time.Since(start); el > 5*time.Second {
				t.Errorf("took %v", el)
			}
		})
	}
}

// Without a limit, and below it, evaluations run to the end.
func TestEvaluate_TimeLimitOff(t *testing.T) {
	expr := `${ var end = Date.now() + 300; while (Date.now() < end) {} return 'done'; }`
	setTimeLimit(t, 0)
	if got, err := NewEvaluator(nil).Evaluate(expr, NewContext(nil)); err != nil || got != "done" {
		t.Fatalf("no limit: %v, %v", got, err)
	}
	setTimeLimit(t, 5*time.Second)
	if got, err := NewEvaluator(nil).Evaluate(expr, NewContext(nil)); err != nil || got != "done" {
		t.Fatalf("below the limit: %v, %v", got, err)
	}
}

// Every evaluation stops its watch: none fires later, and nothing is left
// running.
func TestEvaluate_TimeLimitLeavesNothingBehind(t *testing.T) {
	setTimeLimit(t, 50*time.Millisecond)
	e := NewEvaluator(nil)
	ctx := NewContext(map[string]any{"x": int64(1)})
	before := runtime.NumGoroutine()
	for i := 0; i < 2000; i++ {
		if _, err := e.Evaluate("$(inputs.x + 1)", ctx); err != nil {
			t.Fatal(err)
		}
	}
	// A watch reused after a time-out starts afresh.
	if _, err := e.Evaluate(`${ while (true) {} }`, ctx); err == nil {
		t.Fatal("no time-out")
	}
	time.Sleep(150 * time.Millisecond) // past every limit set above
	for i := 0; i < 100; i++ {
		got, err := e.Evaluate(`${ var end = Date.now() + 1; while (Date.now() < end) {} return inputs.x; }`, ctx)
		if err != nil || got != int64(1) {
			t.Fatalf("after a time-out: %v, %v", got, err)
		}
	}
	if after := runtime.NumGoroutine(); after > before+2 {
		t.Errorf("goroutines: %d before, %d after", before, after)
	}
}

func deepArray(n int) any {
	var v any = []any{}
	for i := 0; i < n; i++ {
		v = []any{v}
	}
	return v
}

func deepMap(n int) any {
	var v any = map[string]any{}
	for i := 0; i < n; i++ {
		v = map[string]any{"a": v}
	}
	return v
}

// deepCases are walks of data nested far deeper than any limit, by goja's
// built-ins that recurse in Go once per level. Unguarded, each ends in a
// fatal Go stack overflow (the child sets a 64 MiB stack, as limitStack
// does) or, through the quadratic cycle checks, runs for minutes.
var deepCases = map[string]struct {
	expr   string
	inputs func() map[string]any
}{
	"String of a built array":           {expr: `${ var a = []; for (var i = 0; i < 1000000; i++) a = [a]; return String(a).length; }`},
	"template literal of built array":   {expr: "${ var a = []; for (var i = 0; i < 1000000; i++) a = [a]; return `${a}`.length; }"},
	"toLocaleString of built array":     {expr: `${ var a = []; for (var i = 0; i < 1000000; i++) a = [a]; return a.toLocaleString().length; }`},
	"flat of built array":               {expr: `${ var a = [1]; for (var i = 0; i < 1000000; i++) a = [a]; return a.flat(Infinity).length; }`},
	"JSON.parse":                        {expr: `${ var n = 2000000; return typeof JSON.parse('['.repeat(n) + ']'.repeat(n)); }`},
	"JSON.parse reviver":                {expr: `${ var deep = []; for (var i = 0; i < 1000000; i++) deep = [deep]; return typeof JSON.parse('[1, 2]', function(k, v) { if (k === '0') this[1] = deep; return v; }); }`},
	"JSON.stringify of built array":     {expr: `${ var a = []; for (var i = 0; i < 1000000; i++) a = [a]; return JSON.stringify(a).length; }`},
	"JSON.stringify of built object":    {expr: `${ var o = {}; for (var i = 0; i < 1000000; i++) o = {a: o}; return JSON.stringify(o).length; }`},
	"JSON.stringify with a list":        {expr: `${ var o = {}; for (var i = 0; i < 1000000; i++) o = {a: o}; return JSON.stringify(o, ['a']).length; }`},
	"String of input array (plain)":     {expr: `$(inputs.x + "")`, inputs: func() map[string]any { return map[string]any{"x": deepArray(1000000)} }},
	"String of input array (code)":      {expr: `${ return String(inputs.x).length; }`, inputs: func() map[string]any { return map[string]any{"x": deepArray(1000000)} }},
	"JSON.stringify of input object":    {expr: `${ return JSON.stringify(inputs.x).length; }`, inputs: func() map[string]any { return map[string]any{"x": deepMap(1000000)} }},
	"flat of input array":               {expr: `${ return inputs.x.flat(Infinity).length; }`, inputs: func() map[string]any { return map[string]any{"x": deepArray(1000000)} }},
	"input array in a template literal": {expr: "$(`${inputs.x}`)", inputs: func() map[string]any { return map[string]any{"x": deepArray(1000000)} }},
}

const deepCaseEnv = "CWLEXPR_DEEP_CASE"

// TestEvaluate_DeepNativeWalksRefused runs each deep case in a child
// process (a Go stack overflow cannot be recovered and would end this one):
// each must end with an error, quickly.
func TestEvaluate_DeepNativeWalksRefused(t *testing.T) {
	if name := os.Getenv(deepCaseEnv); name != "" {
		runDeepCase(name)
		return
	}
	if testing.Short() {
		t.Skip("runs child processes")
	}
	for name := range deepCases {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			ctx, cancel := context.WithTimeout(context.Background(), 60*time.Second)
			defer cancel()
			cmd := exec.CommandContext(ctx, os.Args[0], "-test.run=^TestEvaluate_DeepNativeWalksRefused$", "-test.count=1")
			cmd.Env = append(os.Environ(), deepCaseEnv+"="+name)
			start := time.Now()
			out, err := cmd.CombinedOutput()
			if err != nil {
				t.Fatalf("child failed after %v: %v\n%s", time.Since(start), err, tail(out))
			}
			if !strings.Contains(string(out), "REFUSED: ") {
				t.Fatalf("not refused:\n%s", tail(out))
			}
			if el := time.Since(start); el > 20*time.Second {
				t.Errorf("took %v", el)
			}
		})
	}
}

func tail(b []byte) string {
	if len(b) > 2000 {
		b = b[len(b)-2000:]
	}
	return string(b)
}

func runDeepCase(name string) {
	c, ok := deepCases[name]
	if !ok {
		fmt.Println("unknown case", name)
		os.Exit(2)
	}
	debug.SetMaxStack(64 << 20)
	var inputs map[string]any
	if c.inputs != nil {
		inputs = c.inputs()
	}
	got, err := NewEvaluator(nil).Evaluate(c.expr, NewContext(inputs))
	if err == nil {
		fmt.Printf("ACCEPTED: %v\n", got)
		os.Exit(1)
	}
	if !strings.Contains(err.Error(), "nested deeper than") {
		fmt.Printf("OTHER ERROR: %v\n", err)
		os.Exit(1)
	}
	fmt.Printf("REFUSED: %v\n", err)
}

// Up to the limits, the guarded built-ins work.
func TestEvaluate_NestingLimits(t *testing.T) {
	limitStack(t)
	n := MaxNestingDepth
	tests := []struct {
		name string
		expr string
		ok   bool
	}{
		{"parse at the limit", fmt.Sprintf(`${ return typeof JSON.parse('['.repeat(%d) + ']'.repeat(%d)); }`, n, n), true},
		{"parse past the limit", fmt.Sprintf(`${ return typeof JSON.parse('['.repeat(%d) + ']'.repeat(%d)); }`, n+1, n+1), false},
		{"parse with brackets in strings", fmt.Sprintf(`${ var s = '"[{\\'.repeat(%d); return JSON.parse(JSON.stringify([s, s])).length; }`, n), true},
		{"stringify at the limit", fmt.Sprintf(`${ var a = []; for (var i = 1; i < %d; i++) a = [a]; return JSON.stringify(a).length; }`, n), true},
		{"stringify past the limit", fmt.Sprintf(`${ var a = []; for (var i = 0; i < %d; i++) a = [a]; return JSON.stringify(a).length; }`, n), false},
		{"stringify with a replacer at the limit", fmt.Sprintf(`${ var a = []; for (var i = 1; i < %d; i++) a = [a]; return JSON.stringify(a, function(k, v) { return v; }).length; }`, n), true},
		{"stringify with a list past the limit", fmt.Sprintf(`${ var o = {}; for (var i = 0; i < %d; i++) o = {a: o}; return JSON.stringify(o, ['a']).length; }`, n), false},
		{"String at the limit", fmt.Sprintf(`${ var a = [1]; for (var i = 1; i < %d; i++) a = [a]; return String(a); }`, n), true},
		{"String past the limit", fmt.Sprintf(`${ var a = [1]; for (var i = 0; i < %d; i++) a = [a]; return String(a); }`, n), false},
		{"flat at the limit", fmt.Sprintf(`${ var a = [1]; for (var i = 0; i < %d; i++) a = [a]; return a.flat(Infinity); }`, n), true},
		{"flat past the limit", fmt.Sprintf(`${ var a = [1]; for (var i = 0; i < %d; i++) a = [a]; return a.flat(Infinity); }`, n+1), false},
		{"flat with a depth past the limit", fmt.Sprintf(`${ var a = [1]; for (var i = 0; i < 10; i++) a = [a]; return a.flat(%d); }`, 10*n), true},
		{"walks nested in walks", `${ var a = []; for (var i = 0; i < 600; i++) a = [a]; return JSON.stringify([{toJSON: function() { return String(a); }}], null, 0).length; }`, true},
		{"walks nested in walks past the limit", `${ var a = [], b = {toString: function() { return JSON.stringify(a); }}; for (var i = 0; i < 600; i++) { a = [a]; b = [b]; } return String(b).length; }`, false},
		{"cycle with a list", `${ var o = {}; o.a = o; try { return JSON.stringify(o, ['a']); } catch (e) { return e.name + ': ' + e.message; } }`, true},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got, err := NewEvaluator(nil).Evaluate(tt.expr, NewContext(nil))
			if tt.ok && err != nil {
				t.Fatalf("err = %v", err)
			}
			if !tt.ok && (err == nil || !strings.Contains(err.Error(), fmt.Sprintf("nested deeper than %d levels", MaxNestingDepth))) {
				t.Fatalf("got %v, err = %v, want the nesting error", got, err)
			}
		})
	}
}

// Caller data can be read down to MaxInputDepth, not deeper.
func TestEvaluate_InputDepth(t *testing.T) {
	limitStack(t)
	walk := `${ var x = inputs.x, n = 0; while (x.length) { x = x[0]; n++; } return n; }`
	got, err := NewEvaluator(nil).Evaluate(walk, NewContext(map[string]any{"x": deepArray(MaxInputDepth - 1)}))
	if err != nil || got != int64(MaxInputDepth-1) {
		t.Fatalf("at the limit: %v, %v", got, err)
	}
	for _, expr := range []string{walk, `$(inputs.x + "")`} {
		_, err = NewEvaluator(nil).Evaluate(expr, NewContext(map[string]any{"x": deepArray(MaxInputDepth)}))
		if err == nil || !strings.Contains(err.Error(), fmt.Sprintf("input data is nested deeper than %d levels", MaxInputDepth)) {
			t.Fatalf("%s past the limit: err = %v", expr, err)
		}
	}
	// A view read again through a longer path counts that path.
	shared := deepArray(10)
	chain := shared
	for i := 0; i < MaxInputDepth; i++ {
		chain = []any{chain}
	}
	_, err = NewEvaluator(nil).Evaluate(`${ var s = inputs.s; return String(inputs.c).length; }`, NewContext(map[string]any{"s": shared, "c": chain}))
	if err == nil || !strings.Contains(err.Error(), "nested deeper than") {
		t.Fatalf("shared part: err = %v", err)
	}
}

// The guarded built-ins behave as goja's own: the same snippets give the
// same results in a VM without the guards.
func TestEvaluate_GuardedBuiltinsUnchanged(t *testing.T) {
	snippets := []string{
		`JSON.stringify({b: 1, a: [1, "x", null, true], c: {d: undefined, e: function() {}}})`,
		`JSON.stringify({b: 1, a: [1, 2]}, null, 2)`,
		`JSON.stringify({b: 1, a: [1, 2]}, null, '--')`,
		`JSON.stringify({b: 1, "1": 2, a: {b: 3, c: 4}}, ['b', 1, 'a', new String('c'), 'b', {}, true])`,
		`JSON.stringify([{a: 1, b: 2}, [{a: 3}]], ['a'])`,
		`JSON.stringify({a: 1, b: {a: 2, c: 3}}, function(k, v) { return k === 'c' ? undefined : (typeof v === 'number' ? v * 10 : v); })`,
		`JSON.stringify({a: new Number(3), b: new String('s'), c: new Boolean(false), d: new Date(0)})`,
		`JSON.stringify({toJSON: function(k) { return {k: k, n: [1, 2]}; }})`,
		`JSON.stringify([undefined, function() {}, Symbol('s')])`,
		`JSON.stringify(undefined) === undefined`,
		`JSON.stringify('a"b\n')`,
		`JSON.stringify(new Proxy({a: 1, b: [2]}, {}))`,
		`JSON.stringify({a: [1, {b: 2}]}, function(k, v) { return this === undefined ? 'x' : v; })`,
		`(function() { var seen = []; JSON.stringify({a: {b: 1}, c: [2]}, function(k, v) { seen.push(k + ':' + JSON.stringify(Object.keys(this))); return v; }); return seen; })()`,
		`(function() { try { var o = {}; o.o = o; return JSON.stringify(o); } catch (e) { return e.name; } })()`,
		`(function() { try { return JSON.stringify({a: 1n}); } catch (e) { return e.name; } })()`,
		`JSON.parse('{"a": [1, 2.5, "x", null, true], "b": {"c": {}}, "__proto__": 1}')`,
		`JSON.parse(' [1] ')`,
		`JSON.parse({toString: function() { return '[3]'; }})`,
		`JSON.parse('{"a": 1, "b": [1, 2, {"c": 3}]}', function(k, v) { return typeof v === 'number' ? v + 1 : v; })`,
		`JSON.parse('{"a": 1, "b": [1, 2]}', function(k, v) { return k === 'a' || k === '0' ? undefined : v; })`,
		`(function() { var log = []; JSON.parse('{"a": [1, {"b": 2}], "c": 3}', function(k, v) { log.push(k); return v; }); return log; })()`,
		`(function() { try { return JSON.parse('[1,'); } catch (e) { return e.name; } })()`,
		`(function() { try { return JSON.parse('{"a" 1}'); } catch (e) { return e.name; } })()`,
		`(function() { try { return JSON.parse('[1]', null); } catch (e) { return e.name; } })()`,
		`JSON.parse('[1]', 5)`,
		`(function() { var o = {}; o.a = o; try { return JSON.stringify(o, ['a']); } catch (e) { return e.name + ': ' + e.message; } })()`,
		`JSON.stringify({b: {c: 1, d: 2}, a: [{c: 3}], 2: 'x', 10: 'y'}, ['10', 'c', 2, 'a', 'b'])`,
		`(function() { var log = []; var o = {get a() { log.push('a'); return {get c() { log.push('c'); return 1; }}; }, get b() { log.push('b'); return 2; }}; JSON.stringify(o, ['b', 'a', 'c']); return log; })()`,
		`[1, [2, [3, null, undefined]], 'a'].join('-')`,
		`[1, [2, [3]]].join()`,
		`String([1, [2, [3, [4]]], {}, null])`,
		`[1, [2, [3]]].toLocaleString()`,
		`(function() { var a = [1]; a.push(a); return String(a) + '|' + a.join(';'); })()`,
		`Array.prototype.join.call({length: 3, 0: 'a', 2: 'c'}, '+')`,
		`Array.prototype.join.call('abc', '.')`,
		`[1, [2, [3, [4, [5]]]]].flat()`,
		`[1, [2, [3, [4, [5]]]]].flat(2)`,
		`[1, [2, [3, [4, [5]]]]].flat(Infinity)`,
		`[1, [2, [3, [4, [5]]]]].flat(-1)`,
		`[1, [2, [3]]].flat('2')`,
		`[1, , [2, , 3]].flat()`,
		`[[1, 2], [3]].flatMap(function(x) { return x; })`,
		`Array.prototype.flat.call({length: 2, 0: [1], 1: 2})`,
		"`${[1, [2, 3]]}`",
		`[1, [2]] + ''`,
		`[typeof JSON.parse, typeof JSON.stringify, typeof [].join, typeof [].flat, typeof [].toLocaleString]`,
		`[JSON.parse.name, JSON.parse.length, JSON.stringify.name, JSON.stringify.length, [].join.name, [].join.length, [].flat.name, [].flat.length, [].toLocaleString.name, [].toLocaleString.length]`,
	}
	for _, s := range snippets {
		t.Run(s, func(t *testing.T) {
			vm := goja.New()
			v, err := vm.RunString(s)
			if err != nil {
				t.Fatalf("plain goja: %v", err)
			}
			want, err := json.Marshal(v.Export())
			if err != nil {
				t.Fatalf("plain goja: %v", err)
			}
			got, err := NewEvaluator(nil).Evaluate("${ return "+s+"; }", NewContext(nil))
			if err != nil {
				t.Fatalf("evaluate: %v", err)
			}
			gotJSON, err := json.Marshal(got)
			if err != nil {
				t.Fatal(err)
			}
			if string(gotJSON) != string(want) {
				t.Errorf("got %s, want %s", gotJSON, want)
			}
		})
	}
}

func TestEvaluate_ResultTextLimit(t *testing.T) {
	big := strings.Repeat("x", 40<<20)
	ctx := NewContext(map[string]any{"s": big})
	tests := []struct {
		name string
		expr string
		ok   bool
	}{
		{"one string under the limit", `$(inputs.s)`, true},
		{"one long string", fmt.Sprintf(`${ return 'a'.repeat(%d); }`, MaxResultStringBytes+1), false},
		{"many strings", `${ var s = 'a'.repeat(1 << 20), r = []; for (var i = 0; i < 65; i++) r.push(s); return r; }`, false},
		{"one string many times", `${ var s = 'a'.repeat(1 << 20), o = {v: s}, r = []; for (var i = 0; i < 65; i++) r.push(o); return r; }`, false},
		{"long keys", `${ var k = 'k'.repeat(1 << 20), o = {}; for (var i = 0; i < 65; i++) o[k + i] = 1; return o; }`, false},
		{"input strings", `${ return [inputs.s, inputs.s]; }`, false},
		{"interpolated", `$(inputs.s)$(inputs.s)`, false},
		{"code block with suffix", fmt.Sprintf(`${ return 'a'.repeat(%d); }x`, MaxResultStringBytes), false},
		{"input returned unchanged", `${ return inputs; }`, true},
		{"small typed array", `${ return {a: new Uint8Array(16), b: new Float64Array(4)}; }`, true},
		{"byte array", fmt.Sprintf(`${ return new Uint8Array(%d); }`, MaxResultStringBytes+1), false},
		{"nested byte array", fmt.Sprintf(`${ return {a: [new Uint8Array(%d)]}; }`, MaxResultStringBytes+1), false},
		{"float array", fmt.Sprintf(`${ return new Float64Array(%d); }`, MaxResultStringBytes/8+1), false},
		{"array buffer", fmt.Sprintf(`${ return new ArrayBuffer(%d); }`, MaxResultStringBytes+1), false},
		{"byte arrays together", `${ var r = []; for (var i = 0; i < 65; i++) r.push(new Uint8Array(1 << 20)); return r; }`, false},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			_, err := NewEvaluator(nil).Evaluate(tt.expr, ctx)
			if tt.ok && err != nil {
				t.Fatalf("err = %v", err)
			}
			if !tt.ok && (err == nil || !strings.Contains(err.Error(), fmt.Sprint(MaxResultStringBytes, " bytes"))) {
				t.Fatalf("err = %v, want the text limit", err)
			}
		})
	}
}

// The text of an evaluation error is cut to MaxErrorTextBytes.
func TestEvaluate_ErrorTextLimit(t *testing.T) {
	tests := []struct{ name, expr string }{
		{"thrown error", `${ throw new Error('x'.repeat(1 << 20)); }`},
		{"thrown string", `${ throw 'x'.repeat(1 << 20); }`},
		{"parameter reference", `$((function() { throw 'x'.repeat(1 << 20); })())`},
		{"multi-byte text", `${ throw 'é'.repeat(1 << 20); }`},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			_, err := NewEvaluator(nil).Evaluate(tt.expr, NewContext(nil))
			if err == nil {
				t.Fatal("no error")
			}
			msg := err.Error()
			if len(msg) > MaxErrorTextBytes+len(truncatedSuffix) || !strings.HasSuffix(msg, truncatedSuffix) || !utf8.ValidString(msg) {
				t.Fatalf("error text of %d bytes: %.100q...", len(msg), msg)
			}
			var ex *goja.Exception
			if !errors.As(err, &ex) {
				t.Errorf("the cut error no longer wraps the exception")
			}
		})
	}
	// A short error is left as it is.
	_, err := NewEvaluator(nil).Evaluate(`${ throw 'short'; }`, NewContext(nil))
	if err == nil || strings.HasSuffix(err.Error(), truncatedSuffix) || !strings.Contains(err.Error(), "short") {
		t.Fatalf("err = %v", err)
	}
}

func TestPlainProgram(t *testing.T) {
	tests := []struct {
		src   string
		plain bool
	}{
		{`inputs.x`, true},
		{`inputs.f.basename + "_" + inputs["a-b"][0]`, true},
		{`runtime.cores * 2 > 4 ? self[0].path : null`, true},
		{"`${inputs.a}-${inputs.b}`", true},
		{`({a: inputs.x, "b": [1, , 2], [inputs.k]: 3, c})`, true},
		{`inputs.a?.b?.[0], typeof inputs.c, !inputs.d, inputs.e in inputs`, true},
		{`inputs.x.split('.')`, false},
		{`String(inputs.x)`, false},
		{`new Array(3)`, false},
		{`(function() { return 1; })()`, false},
		{`(() => 1)`, false},
		{`({get a() { return 1; }})`, false},
		{`({a() { return 1; }})`, false},
		{`({a: function() {}})`, false},
		{`({c = 1} = {})`, false},
		{`x = 1`, false},
		{`var x = 1`, false},
		{`[...inputs.x]`, false},
		{"String.raw`a`", false},
		{`/a+/`, false},
		{`while (true) {}`, false},
		{`for (;;) {}`, false},
		{`if (inputs.x) 1`, false},
		{`class A {}`, false},
	}
	for _, tt := range tests {
		prg, err := goja.Parse("", tt.src)
		if err != nil {
			t.Fatalf("%s: %v", tt.src, err)
		}
		if got := plainProgram(prg); got != tt.plain {
			t.Errorf("%s: plain = %v, want %v", tt.src, got, tt.plain)
		}
	}
}

// Plain scripts run without the guards, others with them.
func TestScript_GuardsInstalledWhenNeeded(t *testing.T) {
	s := &script{vm: goja.New()}
	if _, err := s.run(`1 + 2`); err != nil || s.guarded {
		t.Fatalf("plain: guarded %v, %v", s.guarded, err)
	}
	if _, err := s.run(`String(1)`); err != nil || !s.guarded {
		t.Fatalf("call: guarded %v, %v", s.guarded, err)
	}
	// A syntax error is reported as before.
	_, err := s.run(`1 +`)
	_, want := goja.New().RunString(`1 +`)
	if err == nil || err.Error() != want.Error() {
		t.Fatalf("syntax error: %v, want %v", err, want)
	}
	// Once a later part of an interpolated string is not plain, it runs
	// guarded.
	n := MaxNestingDepth + 1
	_, err = NewEvaluator(nil).Evaluate(fmt.Sprintf(`$(inputs.x)-$((function() { var a = []; for (var i = 0; i < %d; i++) a = [a]; return String(a); })())`, n), NewContext(map[string]any{"x": "a"}))
	if err == nil || !strings.Contains(err.Error(), "nested deeper than") {
		t.Fatalf("interpolated: err = %v", err)
	}
}
