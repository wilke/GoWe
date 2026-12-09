package worker

import (
	"context"
	"go/ast"
	"go/parser"
	"go/token"
	"go/types"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"testing"

	"github.com/me/gowe/internal/execution"
	"github.com/me/gowe/pkg/model"
	"github.com/me/gowe/pkg/staging"
)

// The stager a task gets (stagerWithOverrides) sends the task's credential
// over http(s) only to the hosts on --staging-token-http-hosts.
func TestStagerWithOverrides_StagingTokenHosts(t *testing.T) {
	var requests int
	var authHeader string
	server := httptest.NewServer(http.HandlerFunc(func(rw http.ResponseWriter, r *http.Request) {
		requests++
		authHeader = r.Header.Get("Authorization")
		_, _ = rw.Write([]byte("ok"))
	}))
	defer server.Close()
	hostPort := strings.TrimPrefix(server.URL, "http://")
	lg := slog.New(slog.NewTextHandler(io.Discard, nil))

	tests := []struct {
		name  string
		hosts []string
		want  string
	}{
		{"empty list: not sent", nil, ""},
		{"server listed: sent", []string{hostPort}, "Bearer " + testToken},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			requests, authHeader = 0, ""
			w := &Worker{
				stageOut: "local",
				logger:   lg,
				httpStager: execution.NewHTTPStager(execution.HTTPStagerConfig{
					MaxRetries:        1,
					StagingTokenHosts: tc.hosts,
					Logger:            lg,
				}, nil),
			}
			st := w.stagerWithOverrides(&model.StagerOverrides{
				HTTPCredential: &model.HTTPCredential{Type: "bearer", Token: testToken},
			})
			dest := filepath.Join(t.TempDir(), "f")
			if err := st.StageIn(context.Background(), server.URL+"/f", dest, staging.StageOptions{}); err != nil {
				t.Fatalf("StageIn failed: %v", err)
			}
			if requests != 1 {
				t.Fatalf("requests = %d, want 1", requests)
			}
			if authHeader != tc.want {
				t.Errorf("Authorization = %q, want %q", authHeader, tc.want)
			}
		})
	}
}

// stageOptionsCredentialAllowList holds the "file: expression" writes to a
// field named Token or Credentials that are not on a StageOptions.
var stageOptionsCredentialAllowList = map[string]bool{
	"worker.go: httpCfg.Credentials": true, // execution.HTTPStagerConfig (--http-credentials)
}

// stageOptionsCredentialWrites reports the places in f that may set
// StageOptions.Token or StageOptions.Credentials. It is syntactic (go/ast,
// no type information), and errs on the side of reporting:
//
//   - a composite literal of type StageOptions / <pkg>.StageOptions with a
//     Token: or Credentials: key or positional elements, and a composite
//     literal whose type is elided (inside a slice or map literal) with a
//     Token: or Credentials: key, whatever its type;
//   - any assignment to, or address-of, <expr>.Token or <expr>.Credentials,
//     whatever the type of <expr>, unless "file: <expr>.Field" is in allow.
//
// It does not catch: a StageOptions type under another name (an alias or a
// defined type), a value built outside internal/worker and passed in,
// reflection, or a write that an allow-listed expression happens to name.
func stageOptionsCredentialWrites(fset *token.FileSet, name string, f *ast.File, allow map[string]bool) []string {
	guarded := func(field string) bool { return field == "Token" || field == "Credentials" }
	var out []string
	report := func(pos token.Pos, what string) {
		out = append(out, fset.Position(pos).String()+": "+what)
	}
	checkSel := func(e ast.Expr, what string) {
		for {
			p, ok := e.(*ast.ParenExpr)
			if !ok {
				break
			}
			e = p.X
		}
		se, ok := e.(*ast.SelectorExpr)
		if !ok || !guarded(se.Sel.Name) {
			return
		}
		if expr := types.ExprString(se); !allow[name+": "+expr] {
			report(se.Pos(), what+" of "+expr)
		}
	}
	isStageOptions := func(e ast.Expr) bool {
		switch x := e.(type) {
		case *ast.Ident:
			return x.Name == "StageOptions"
		case *ast.SelectorExpr:
			return x.Sel.Name == "StageOptions"
		}
		return false
	}
	ast.Inspect(f, func(n ast.Node) bool {
		switch x := n.(type) {
		case *ast.CompositeLit:
			if x.Type != nil && !isStageOptions(x.Type) {
				return true
			}
			for _, el := range x.Elts {
				kv, ok := el.(*ast.KeyValueExpr)
				if !ok {
					if x.Type != nil {
						report(el.Pos(), "positional StageOptions literal")
					}
					continue
				}
				if id, ok := kv.Key.(*ast.Ident); ok && guarded(id.Name) {
					report(kv.Pos(), "composite literal key "+id.Name)
				}
			}
		case *ast.AssignStmt:
			for _, l := range x.Lhs {
				checkSel(l, "assignment")
			}
		case *ast.UnaryExpr:
			if x.Op == token.AND {
				checkSel(x.X, "address-of")
			}
		}
		return true
	})
	return out
}

// No non-test file in internal/worker sets StageOptions.Token or
// StageOptions.Credentials: the HTTP stager sends those to any host, past
// --staging-token-http-hosts.
func TestStageOptionsCredentialFields_NotSetInWorker(t *testing.T) {
	names, err := filepath.Glob("*.go")
	if err != nil {
		t.Fatal(err)
	}
	fset := token.NewFileSet()
	var violations []string
	checked := 0
	for _, name := range names {
		if strings.HasSuffix(name, "_test.go") {
			continue
		}
		f, err := parser.ParseFile(fset, name, nil, parser.SkipObjectResolution)
		if err != nil {
			t.Fatal(err)
		}
		checked++
		violations = append(violations, stageOptionsCredentialWrites(fset, name, f, stageOptionsCredentialAllowList)...)
	}
	if checked < 10 {
		t.Fatalf("scanned only %d files; run from internal/worker", checked)
	}
	if len(violations) > 0 {
		t.Fatalf("StageOptions.Token / StageOptions.Credentials must not be set in internal/worker (they bypass --staging-token-http-hosts); found:\n  %s\n(a write to a same-named field of another type goes in stageOptionsCredentialAllowList)",
			strings.Join(violations, "\n  "))
	}
}

// The scanner reports every form it claims to, and not the allow-listed
// write or other types' literals.
func TestStageOptionsCredentialScanner_Self(t *testing.T) {
	const src = `package fixture

func f() {
	a := staging.StageOptions{Token: "t"}
	b := &execution.StageOptions{Credentials: nil}
	var c staging.StageOptions
	c.Token = "t"
	(c).Credentials = nil
	p := &c.Token
	d := []staging.StageOptions{{Token: "t"}}
	e := staging.StageOptions{"t"}

	ok := staging.StageOptions{RelPath: "x", Headers: nil}
	cfg.Credentials = nil
	other := execution.CredentialSet{Token: "x"}
}
`
	fset := token.NewFileSet()
	f, err := parser.ParseFile(fset, "fixture.go", src, parser.SkipObjectResolution)
	if err != nil {
		t.Fatal(err)
	}
	var got []string // "line: what", without the file name and column
	for _, g := range stageOptionsCredentialWrites(fset, "fixture.go", f, map[string]bool{"fixture.go: cfg.Credentials": true}) {
		parts := strings.SplitN(g, ":", 4)
		if len(parts) != 4 {
			t.Fatalf("unexpected report format %q", g)
		}
		got = append(got, parts[1]+":"+parts[3])
	}
	want := []string{
		"4: composite literal key Token",
		"5: composite literal key Credentials",
		"7: assignment of c.Token",
		"8: assignment of (c).Credentials",
		"9: address-of of c.Token",
		"10: composite literal key Token",
		"11: positional StageOptions literal",
	}
	if strings.Join(got, "\n") != strings.Join(want, "\n") {
		t.Errorf("scanner reported:\n  %s\nwant:\n  %s", strings.Join(got, "\n  "), strings.Join(want, "\n  "))
	}
}
