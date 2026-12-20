package worker

import (
	"bytes"
	"fmt"
	"log/slog"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/me/gowe/internal/toolexec"
)

// warnImageDirPlacement: one WARN for an --image-dir inside a writable dir
// or the cache, one summary WARN (at most 10 names plus the count) for
// images whose real path lands there, nothing when all is fine.
func TestWarnImageDirPlacement(t *testing.T) {
	type setup struct {
		imageDir string
		roots    []string
		writable []string
	}
	mk := func(t *testing.T) (string, setup) {
		t.Helper()
		base := t.TempDir()
		for _, d := range []string{"work", "cache", "images", "elsewhere"} {
			if err := os.Mkdir(filepath.Join(base, d), 0o755); err != nil {
				t.Fatal(err)
			}
		}
		return base, setup{
			imageDir: filepath.Join(base, "images"),
			roots:    toolexec.DenyRoots(filepath.Join(base, "cache")),
			writable: toolexec.NewInputRoots(filepath.Join(base, "work")),
		}
	}
	file := func(t *testing.T, p string) string {
		t.Helper()
		if err := os.WriteFile(p, []byte("sif"), 0o644); err != nil {
			t.Fatal(err)
		}
		return p
	}
	link := func(t *testing.T, target, p string) {
		t.Helper()
		if err := os.Symlink(target, p); err != nil {
			t.Fatal(err)
		}
	}
	run := func(s setup) string {
		var buf bytes.Buffer
		lg := slog.New(slog.NewTextHandler(&buf, nil))
		warnImageDirPlacement(lg, s.imageDir, s.roots, s.writable, toolexec.NewRootIDs(s.roots, s.writable))
		return buf.String()
	}

	t.Run("silent when all is fine", func(t *testing.T) {
		base, s := mk(t)
		file(t, filepath.Join(s.imageDir, "a.sif"))
		link(t, file(t, filepath.Join(base, "elsewhere", "b.sif")), filepath.Join(s.imageDir, "b.sif"))
		if out := run(s); out != "" {
			t.Fatalf("logged %q", out)
		}
	})
	t.Run("image dir in the workdir", func(t *testing.T) {
		base, s := mk(t)
		s.imageDir = filepath.Join(base, "work", "images")
		if err := os.Mkdir(s.imageDir, 0o755); err != nil {
			t.Fatal(err)
		}
		file(t, filepath.Join(s.imageDir, "a.sif"))
		out := run(s)
		if strings.Count(out, "level=WARN") != 1 || !strings.Contains(out, "--image-dir lies in a directory tasks on this worker can write") {
			t.Fatalf("logged %q", out)
		}
	})
	t.Run("image dir a link into the cache", func(t *testing.T) {
		base, s := mk(t)
		s.imageDir = filepath.Join(base, "imgs")
		link(t, filepath.Join(base, "cache"), s.imageDir)
		out := run(s)
		if strings.Count(out, "level=WARN") != 1 || !strings.Contains(out, "artifact cache") {
			t.Fatalf("logged %q", out)
		}
	})
	t.Run("images resolving into writable dirs or the cache", func(t *testing.T) {
		base, s := mk(t)
		file(t, filepath.Join(s.imageDir, "ok.sif"))
		for i := 0; i < 11; i++ {
			link(t, file(t, filepath.Join(base, "work", fmt.Sprintf("w%02d.sif", i))), filepath.Join(s.imageDir, fmt.Sprintf("w%02d.sif", i)))
		}
		link(t, file(t, filepath.Join(base, "cache", "c.sif")), filepath.Join(s.imageDir, "c.sif"))
		link(t, filepath.Join(base, "work", "gone.sif"), filepath.Join(s.imageDir, "dangling.sif"))
		out := run(s)
		if strings.Count(out, "level=WARN") != 1 || !strings.Contains(out, "count=12") {
			t.Fatalf("logged %q", out)
		}
		if !strings.Contains(out, "c.sif") || strings.Contains(out, "ok.sif") || strings.Contains(out, "dangling.sif") || strings.Contains(out, "w10.sif") {
			t.Fatalf("names listed: %q", out)
		}
	})
}
