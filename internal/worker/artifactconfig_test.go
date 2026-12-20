package worker

import (
	"io"
	"log/slog"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/me/gowe/internal/toolexec"
)

func TestParseByteSize(t *testing.T) {
	tests := []struct {
		in   string
		want int64
		bad  bool
	}{
		{"0", 0, false},
		{"1234", 1234, false},
		{"10B", 10, false},
		{"2KiB", 2048, false},
		{"3MiB", 3 << 20, false},
		{"200GiB", 200 << 30, false},
		{"1TiB", 1 << 40, false},
		{" 5 GiB ", 5 << 30, false},
		{"-1", 0, true},
		{"1GB", 0, true},
		{"1gib", 0, true},
		{"x", 0, true},
		{"99999999999TiB", 0, true},
	}
	for _, tc := range tests {
		got, err := ParseByteSize(tc.in)
		if tc.bad != (err != nil) || got != tc.want {
			t.Errorf("ParseByteSize(%q) = %d, %v; want %d, bad=%v", tc.in, got, err, tc.want, tc.bad)
		}
	}
}

func TestValidateArtifactCacheFlags(t *testing.T) {
	tests := []struct {
		name string
		cfg  Config
		bad  string
	}{
		{"nothing", Config{}, ""},
		{"dir with limits", Config{ArtifactCacheDir: "/c", ArtifactCacheSize: 1, ArtifactCacheMinFree: 1, ArtifactCacheMaxAge: time.Hour}, ""},
		{"age below 1h", Config{ArtifactCacheDir: "/c", ArtifactCacheMaxAge: time.Minute}, "at least 1h"},
		{"negative size", Config{ArtifactCacheDir: "/c", ArtifactCacheSize: -1}, "negative"},
		{"size without dir", Config{ArtifactCacheSize: 1}, "need --artifact-cache-dir"},
		{"age without dir", Config{ArtifactCacheMaxAge: time.Hour}, "need --artifact-cache-dir"},
	}
	for _, tc := range tests {
		err := validateArtifactCacheFlags(tc.cfg)
		if (tc.bad == "") != (err == nil) || (err != nil && !strings.Contains(err.Error(), tc.bad)) {
			t.Errorf("%s: err = %v, want %q", tc.name, err, tc.bad)
		}
	}
}

func TestCheckArtifactCacheLocation(t *testing.T) {
	base := t.TempDir()
	dir := func(names ...string) string { return filepath.Join(append([]string{base}, names...)...) }
	work, roots, bind, data, pre, out, shared, images := dir("work"), dir("roots"), dir("bind"), dir("data"), dir("pre"), dir("out"), dir("shared"), dir("images")
	for _, d := range []string{work, roots, bind, data, pre, out, shared, images} {
		if err := os.MkdirAll(d, 0o755); err != nil {
			t.Fatal(err)
		}
	}
	link := dir("link-to-work")
	if err := os.Symlink(work, link); err != nil {
		t.Fatal(err)
	}
	cfg := func(cache string, mod func(*Config)) Config {
		c := Config{ArtifactCacheDir: cache, WorkDir: work, InputRoots: []string{roots}, PreStageDir: pre, StageOut: "file://" + out, ImageDir: images}
		c.Stager.Shared.Enabled = true
		c.Stager.Shared.StageOutDir = shared
		if mod != nil {
			mod(&c)
		}
		return c
	}
	binds := []toolexec.ExtraBind{{HostPath: bind}}
	datasets := map[string]string{"ds": data}
	tests := []struct {
		name string
		cfg  Config
		bad  string
	}{
		{"own directory", cfg(dir("cache"), nil), ""},
		{"under --workdir", cfg(filepath.Join(work, "cache"), nil), "--workdir"},
		{"under --workdir through a link", cfg(filepath.Join(link, "cache"), nil), "--workdir"},
		{"above --workdir", cfg(base, nil), "overlaps"},
		{"under an --input-root", cfg(filepath.Join(roots, "c"), nil), "--input-root"},
		{"under an --extra-bind", cfg(filepath.Join(bind, "c"), nil), "--extra-bind"},
		{"under a --dataset", cfg(filepath.Join(data, "c"), nil), "--dataset"},
		{"under --pre-stage-dir", cfg(filepath.Join(pre, "c"), nil), "--pre-stage-dir"},
		{"under the file stage-out", cfg(filepath.Join(out, "c"), nil), "--stage-out"},
		{"under the shared stage-out", cfg(filepath.Join(shared, "c"), nil), "--shared-stage-out-dir"},
		{"under --image-dir", cfg(filepath.Join(images, "c"), nil), "--image-dir"},
		{"above --image-dir", cfg(dir("cache2"), func(c *Config) { c.ImageDir = dir("cache2", "images") }), "--image-dir"},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			err := checkArtifactCacheLocation(tc.cfg, binds, datasets)
			if (tc.bad == "") != (err == nil) || (err != nil && !strings.Contains(err.Error(), tc.bad)) {
				t.Errorf("err = %v, want %q", err, tc.bad)
			}
		})
	}
}

// artifact_fetch is advertised only with the Apptainer runtime, a usable
// cache and at least one --shock-host; the hosts are normalised. Another
// runtime keeps the cache without advertising; --apptainer-no-containall
// stops the start before anything is created.
func TestSetupArtifactCache_Advertise(t *testing.T) {
	lg := slog.New(slog.NewTextHandler(io.Discard, nil))
	work := t.TempDir()
	tests := []struct {
		name      string
		dir       bool
		runtime   string
		hosts     []string
		wantCache bool
		wantFetch bool
		wantHosts []string
	}{
		{"no cache dir", false, "apptainer", []string{"shock.example.org"}, false, false, nil},
		{"apptainer and a host", true, "apptainer", []string{"Shock.Example.org:443", "127.0.0.1:7445"}, true, true, []string{"shock.example.org", "127.0.0.1:7445"}},
		{"no --shock-host", true, "apptainer", nil, true, false, nil},
		{"docker runtime: cache kept, not advertised", true, "docker", []string{"shock.example.org"}, true, false, nil},
		{"no container runtime: cache kept, not advertised", true, "", []string{"shock.example.org"}, true, false, nil},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			cfg := Config{WorkDir: work}
			if tc.dir {
				cfg.ArtifactCacheDir = filepath.Join(t.TempDir(), "cache")
			}
			cfg.Stager.Shock.Hosts = tc.hosts
			cache, fetch, hosts, err := setupArtifactCache(cfg, tc.runtime, nil, nil, lg)
			if err != nil {
				t.Fatal(err)
			}
			if (cache != nil) != tc.wantCache || fetch != tc.wantFetch || !slices.Equal(hosts, tc.wantHosts) {
				t.Errorf("cache %v, fetch %v, hosts %v; want cache %v, fetch %v, hosts %v", cache != nil, fetch, hosts, tc.wantCache, tc.wantFetch, tc.wantHosts)
			}
		})
	}
	// A refused location stops the start.
	cfg := Config{WorkDir: work, ArtifactCacheDir: filepath.Join(work, "cache")}
	if _, _, _, err := setupArtifactCache(cfg, "apptainer", nil, nil, lg); err == nil {
		t.Error("cache under --workdir accepted")
	}
	refusals := []struct {
		name    string
		runtime string
		mod     func(*Config)
		want    string
	}{
		{"--apptainer-no-containall", "apptainer", func(c *Config) { c.ApptainerNoContainall = true }, "--apptainer-no-containall"},
	}
	for _, tc := range refusals {
		t.Run(tc.name, func(t *testing.T) {
			dir := filepath.Join(t.TempDir(), "cache")
			cfg := Config{WorkDir: work, ArtifactCacheDir: dir}
			cfg.Stager.Shock.Hosts = []string{"shock.example.org"}
			if tc.mod != nil {
				tc.mod(&cfg)
			}
			_, _, _, err := setupArtifactCache(cfg, tc.runtime, nil, nil, lg)
			if err == nil || !strings.Contains(err.Error(), tc.want) {
				t.Errorf("err = %v, want %q", err, tc.want)
			}
			if _, err := os.Lstat(dir); !os.IsNotExist(err) {
				t.Errorf("the cache dir was created: %v", err)
			}
		})
	}
}

// New: a worker with an artifact cache refuses every local job input in
// it, with or without --input-root, registers artifact_fetch and the
// normalised hosts, and primes its digest cache from downloads.
func TestNew_ArtifactCache(t *testing.T) {
	lg := slog.New(slog.NewTextHandler(io.Discard, nil))
	cache := filepath.Join(t.TempDir(), "cache")
	cfg := Config{
		ServerURL: "http://127.0.0.1:1", Name: "w", Hostname: "h", Runtime: "apptainer",
		WorkDir: filepath.Join(t.TempDir(), "work"), AllowHostTools: true, HostID: "test-host",
		ArtifactCacheDir: cache,
	}
	cfg.Stager.Shock.Hosts = []string{"Shock.Example.org"}
	w, err := New(cfg, lg)
	if err != nil {
		t.Fatal(err)
	}
	if w.artifacts == nil || !w.artifactFetch || !slices.Equal(w.artifactHosts, []string{"shock.example.org"}) {
		t.Fatalf("artifacts %v, fetch %v, hosts %v", w.artifacts != nil, w.artifactFetch, w.artifactHosts)
	}
	if w.artifacts.digests != &w.imageDigests {
		t.Error("the cache does not share the worker's digest cache")
	}
	img := filepath.Join(cache, strings.Repeat("a", 64), artifactImageName)
	if err := os.MkdirAll(filepath.Dir(img), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(img, []byte("x"), 0o444); err != nil {
		t.Fatal(err)
	}
	job := map[string]any{"class": "File", "location": "file://" + img}
	if err := toolexec.CheckJobInputs("in", job, w.inputRoots); err == nil {
		t.Error("a job input in the artifact cache was accepted without --input-root")
	}
	other := filepath.Join(t.TempDir(), "f")
	_ = os.WriteFile(other, nil, 0o600)
	if err := toolexec.CheckJobInputs("in", map[string]any{"class": "File", "path": other}, w.inputRoots); err != nil {
		t.Errorf("another input refused: %v", err)
	}
}
