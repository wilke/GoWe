package main

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestSecretFlagResolve(t *testing.T) {
	dir := t.TempDir()
	write := func(name, content string, mode os.FileMode) string {
		p := filepath.Join(dir, name)
		if err := os.WriteFile(p, []byte(content), mode); err != nil {
			t.Fatal(err)
		}
		if err := os.Chmod(p, mode); err != nil {
			t.Fatal(err)
		}
		return p
	}
	good := write("good", "s3cr3t\n", 0o600)
	readOnly := write("ro", "s3cr3t", 0o400)
	groupReadable := write("group", "s3cr3t", 0o640)
	worldReadable := write("world", "s3cr3t", 0o644)
	empty := write("empty", " \n", 0o600)
	link := filepath.Join(dir, "link")
	if err := os.Symlink(good, link); err != nil {
		t.Fatal(err)
	}

	f := secretFlag{argvFlag: "upload-shock-token", fileFlag: "upload-shock-token-file"}
	tests := []struct {
		name           string
		argvSet        bool
		argv, file     string
		want           string
		wantDeprecated bool
		wantErr        string
	}{
		{name: "nothing set"},
		{name: "file", file: good, want: "s3cr3t"},
		{name: "file mode 0400", file: readOnly, want: "s3cr3t"},
		{name: "symlink to a 0600 file", file: link, want: "s3cr3t"},
		{name: "argv only: kept, deprecated", argvSet: true, argv: "tok", want: "tok", wantDeprecated: true},
		{name: "argv set empty: deprecated", argvSet: true, wantDeprecated: true},
		{name: "both", argvSet: true, argv: "tok", file: good, wantErr: "use only --upload-shock-token-file"},
		{name: "group readable", file: groupReadable, wantErr: "0600 or stricter"},
		{name: "world readable", file: worldReadable, wantErr: "0600 or stricter"},
		{name: "directory", file: dir, wantErr: "not a regular file"},
		{name: "missing", file: filepath.Join(dir, "missing"), wantErr: "--upload-shock-token-file"},
		{name: "empty", file: empty, wantErr: "is empty"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got, deprecated, err := f.resolve(tt.argvSet, tt.argv, tt.file)
			if tt.wantErr != "" {
				if err == nil || !strings.Contains(err.Error(), tt.wantErr) {
					t.Fatalf("err = %v, want it to contain %q", err, tt.wantErr)
				}
				if strings.Contains(err.Error(), "s3cr3t") {
					t.Errorf("error names the secret: %v", err)
				}
				return
			}
			if err != nil {
				t.Fatal(err)
			}
			if got != tt.want || deprecated != tt.wantDeprecated {
				t.Errorf("got (%q, %v), want (%q, %v)", got, deprecated, tt.want, tt.wantDeprecated)
			}
		})
	}
}

// The deprecation WARN names the file flag and says the argv form will be
// refused.
func TestSecretFlagArgvDeprecation(t *testing.T) {
	msg := secretFlag{argvFlag: "upload-s3-secret-key", fileFlag: "upload-s3-secret-key-file"}.argvDeprecation()
	for _, want := range []string{"--upload-s3-secret-key on the command line", "will be refused", "--upload-s3-secret-key-file"} {
		if !strings.Contains(msg, want) {
			t.Errorf("message %q lacks %q", msg, want)
		}
	}
}
