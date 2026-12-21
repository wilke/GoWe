//go:build unix

package toolexec

import (
	"context"
	"io"
	"log/slog"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"

	"github.com/me/gowe/internal/cmdline"
	"github.com/me/gowe/internal/iwdr"
	"github.com/me/gowe/pkg/cwl"
)

// imageMountCache creates an artifact cache dir below root holding one
// entry file and returns the cache dir and the file.
func imageMountCache(t *testing.T, root string) (string, string) {
	t.Helper()
	cache := filepath.Join(root, "cache")
	file := filepath.Join(cache, strings.Repeat("a", 64), "image.sif")
	if err := os.MkdirAll(filepath.Dir(file), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(file, []byte("hsqs"), 0o444); err != nil {
		t.Fatal(err)
	}
	return ResolveSymlinks(cache), ResolveSymlinks(file)
}

// A fetched dataset is mounted read-only with image-src, after the extra
// binds.
func TestApptainerArgs_ImageMountGolden(t *testing.T) {
	root := t.TempDir()
	cache, file := imageMountCache(t, root)
	if err := os.MkdirAll(filepath.Join(root, "refs"), 0o755); err != nil {
		t.Fatal(err)
	}
	args, _ := runFakeApptainer(t, func(o *Options) {
		o.WorkDir = filepath.Join(root, "task")
		o.Tool = &cwl.CommandLineTool{ID: "t", Class: "CommandLineTool"}
		o.InputRoots = DenyRoots(cache)
		o.ExtraBinds = []ExtraBind{{HostPath: filepath.Join(root, "refs"), ContainerPath: "/local_databases/refs"}}
		o.ImageMounts = []ImageMount{
			{Source: file, Destination: "/models/hub", ImageSrc: "/"},
			{Source: file, Destination: "/models/other/x", ImageSrc: "/models--x"},
		}
	})
	want := bgArgv([]string{
		"--mount", "type=bind,source=" + bgRoot + "/refs,destination=/local_databases/refs",
		"--mount", "type=bind,source=" + bgRoot + "/cache/" + strings.Repeat("a", 64) + "/image.sif,destination=/models/hub,image-src=/,ro",
		"--mount", "type=bind,source=" + bgRoot + "/cache/" + strings.Repeat("a", 64) + "/image.sif,destination=/models/other/x,image-src=/models--x,ro",
	}, nil, false, "docker://alpine", "echo", "hi")
	if got := bgStable(args, root); !reflect.DeepEqual(got, want) {
		t.Errorf("argv:\n got %q\nwant %q", got, want)
	}
}

// Docker and the bare runtime refuse a fetched dataset.
func TestExecute_ImageMountsApptainerOnly(t *testing.T) {
	e := NewExecutor(slog.New(slog.NewTextHandler(io.Discard, nil)))
	for _, mode := range []ExecutionMode{ModeDocker, ModeLocal} {
		_, err := e.Execute(context.Background(), &Options{
			Tool:        &cwl.CommandLineTool{ID: "t", Class: "CommandLineTool"},
			Command:     &cmdline.BuildResult{Command: []string{"true"}},
			Inputs:      map[string]any{},
			WorkDir:     t.TempDir(),
			Mode:        mode,
			DockerImage: "alpine",
			ImageMounts: []ImageMount{{Source: "/c/x/image.sif", Destination: "/models/x", ImageSrc: "/"}},
		})
		if err == nil || !strings.Contains(err.Error(), "only by Apptainer") {
			t.Errorf("mode %v: err = %v", mode, err)
		}
	}
}

func TestCheckImageMounts(t *testing.T) {
	root := t.TempDir()
	cache, file := imageMountCache(t, root)
	base := func() *Options {
		return &Options{InputRoots: DenyRoots(cache), ImageMounts: []ImageMount{{Source: file, Destination: "/models/hub", ImageSrc: "/"}}}
	}
	tests := []struct {
		name    string
		mutate  func(o *Options)
		home    string
		inputs  map[string]string
		wantErr string
	}{
		{name: "fine", home: "/var/spool/cwl"},
		{name: "two disjoint datasets", mutate: func(o *Options) {
			o.ImageMounts = append(o.ImageMounts, ImageMount{Source: file, Destination: "/models/hub2", ImageSrc: "/"})
		}, home: "/var/spool/cwl"},
		{name: "source outside the cache", mutate: func(o *Options) { o.ImageMounts[0].Source = filepath.Join(root, "x.sif") }, home: "/var/spool/cwl", wantErr: "not a file of the worker's artifact cache"},
		{name: "source is the cache itself", mutate: func(o *Options) { o.ImageMounts[0].Source = cache }, home: "/var/spool/cwl", wantErr: "not a file of the worker's artifact cache"},
		{name: "no cache roots", mutate: func(o *Options) { o.InputRoots = nil }, home: "/var/spool/cwl", wantErr: "not a file of the worker's artifact cache"},
		{name: "image-src with a comma", mutate: func(o *Options) { o.ImageMounts[0].ImageSrc = "/a,b" }, home: "/var/spool/cwl", wantErr: "image-src"},
		{name: "equal to an input mount", home: "/var/spool/cwl", inputs: map[string]string{"/models/hub": "/x"}, wantErr: "the input mount /models/hub"},
		{name: "above an input mount", home: "/var/spool/cwl", inputs: map[string]string{"/models/hub/in.txt": "/x"}, wantErr: "the input mount /models/hub/in.txt"},
		{name: "below an input mount", home: "/var/spool/cwl", inputs: map[string]string{"/models": "/x"}, wantErr: "the input mount /models"},
		{name: "IWDR mount", mutate: func(o *Options) {
			o.ContainerMounts = []iwdr.ContainerMount{{HostPath: "/h", ContainerPath: "/models/hub/cfg"}}
		}, home: "/var/spool/cwl", wantErr: "InitialWorkDirRequirement mount /models/hub/cfg"},
		{name: "extra bind", mutate: func(o *Options) {
			o.ExtraBinds = []ExtraBind{{HostPath: "/data", ContainerPath: "/models"}}
		}, home: "/var/spool/cwl", wantErr: "the extra bind /models"},
		{name: "another dataset", mutate: func(o *Options) {
			o.ImageMounts = append(o.ImageMounts, ImageMount{Source: file, Destination: "/models/hub/sub", ImageSrc: "/"})
		}, home: "/var/spool/cwl", wantErr: "the fetched dataset at /models/hub"},
		{name: "/tmp", mutate: func(o *Options) { o.ImageMounts[0].Destination = "/tmp/m" }, home: "/var/spool/cwl", wantErr: "/tmp"},
		{name: "home", mutate: func(o *Options) { o.ImageMounts[0].Destination = "/var/spool" }, home: "/var/spool/cwl", wantErr: "the container home /var/spool/cwl"},
		{name: "output directory", home: "/models/hub/out", wantErr: "the output directory /models/hub/out"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			o := base()
			if tt.mutate != nil {
				tt.mutate(o)
			}
			err := checkImageMounts(o, tt.home, tt.inputs)
			if tt.wantErr == "" {
				if err != nil {
					t.Fatalf("refused: %v", err)
				}
				return
			}
			if err == nil || !strings.Contains(err.Error(), tt.wantErr) {
				t.Fatalf("err = %v, want %q", err, tt.wantErr)
			}
		})
	}
}

// A conflict fails the launch: Apptainer is never run.
func TestApptainer_ImageMountConflictNotLaunched(t *testing.T) {
	root := t.TempDir()
	cache, file := imageMountCache(t, root)
	dir := installFakeApptainer(t)
	e := NewExecutor(slog.New(slog.NewTextHandler(io.Discard, nil)))
	_, err := e.Execute(context.Background(), &Options{
		Tool:        &cwl.CommandLineTool{ID: "t", Class: "CommandLineTool"},
		Command:     &cmdline.BuildResult{Command: []string{"true"}},
		Inputs:      map[string]any{},
		WorkDir:     filepath.Join(root, "task"),
		Mode:        ModeApptainer,
		DockerImage: "alpine",
		InputRoots:  DenyRoots(cache),
		ImageMounts: []ImageMount{{Source: file, Destination: "/tmp/models", ImageSrc: "/"}},
	})
	if err == nil || !strings.Contains(err.Error(), "conflicts with") {
		t.Fatalf("err = %v", err)
	}
	if _, serr := os.Stat(filepath.Join(dir, "args.txt")); !os.IsNotExist(serr) {
		t.Error("apptainer ran")
	}
}
