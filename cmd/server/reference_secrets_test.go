package main

import (
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/me/gowe/internal/server"
)

func TestSQLiteFilePath(t *testing.T) {
	for in, want := range map[string]string{
		"/var/gowe/gowe.db":                     "/var/gowe/gowe.db",
		"file:/var/gowe/gowe.db?_pragma=wal":    "/var/gowe/gowe.db",
		"file:///var/gowe/gowe.db":              "/var/gowe/gowe.db",
		"file://localhost/var/gowe/gowe.db?x=1": "/var/gowe/gowe.db",
		":memory:":                              "",
		"file::memory:?cache=shared":            "",
		"postgres://db/gowe":                    "",
		"":                                      "",
	} {
		if got := sqliteFilePath(in); got != want {
			t.Errorf("sqliteFilePath(%q) = %q, want %q", in, got, want)
		}
	}
}

// A reference dir must not contain the server's home, its token files or
// ~/.pgpass, a SQLite database given as a file: URI, nor lie inside
// ~/.gowe.
func TestReferenceDirSecrets(t *testing.T) {
	base := t.TempDir()
	home := filepath.Join(base, "home")
	refsInHome := filepath.Join(home, "refs")
	goweDir := filepath.Join(home, ".gowe")
	insideGowe := filepath.Join(goweDir, "refs")
	dbDir := filepath.Join(base, "db")
	for _, d := range []string{refsInHome, insideGowe, dbDir} {
		if err := os.MkdirAll(d, 0o755); err != nil {
			t.Fatal(err)
		}
	}
	tests := []struct {
		name, dir, db string
		wantErr       string
	}{
		{"contains home", base, "", "reference dir"},
		{"inside home, not a secret: fine", refsInHome, "", ""},
		{"inside ~/.gowe", insideGowe, "", "server credentials"},
		{"SQLite file: URI", dbDir, "file:" + filepath.Join(dbDir, "gowe.db") + "?_pragma=wal", "gowe.db"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			sensitive, private, err := referenceDirSecrets(home, tt.db)
			if err != nil {
				t.Fatal(err)
			}
			_, err = server.ResolveReferenceDirs([]string{tt.dir}, nil, sensitive, private)
			if tt.wantErr == "" {
				if err != nil {
					t.Fatalf("err = %v, want none", err)
				}
				return
			}
			if err == nil || !strings.Contains(err.Error(), tt.wantErr) {
				t.Errorf("err = %v, want one with %q", err, tt.wantErr)
			}
		})
	}
	sensitive, _, _ := referenceDirSecrets(home, "")
	for _, n := range []string{".bvbrc_token", ".patric_token", ".p3_token", ".pgpass"} {
		found := false
		for _, s := range sensitive {
			found = found || s == filepath.Join(home, n)
		}
		if !found {
			t.Errorf("%s not among the sensitive files", n)
		}
	}
}
