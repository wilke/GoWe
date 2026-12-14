//go:build unix

package toolexec

import (
	"context"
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

// TestApptainerArgs_IWDRMountReadOnly checks that an InitialWorkDirRequirement
// mount marked read-only is mounted with "ro" and a writable one without.
func TestApptainerArgs_IWDRMountReadOnly(t *testing.T) {
	root := t.TempDir()
	for _, d := range []string{"ro", "rw"} {
		if err := os.MkdirAll(filepath.Join(root, d), 0o755); err != nil {
			t.Fatal(err)
		}
	}
	args, _ := runFakeApptainer(t, func(o *Options) {
		o.WorkDir = filepath.Join(root, "task")
		o.Tool = &cwl.CommandLineTool{ID: "t", Class: "CommandLineTool"}
		o.ContainerMounts = []iwdr.ContainerMount{
			{HostPath: filepath.Join(root, "ro"), ContainerPath: "/mnt/ro", IsDirectory: true, ReadOnly: true},
			{HostPath: filepath.Join(root, "rw"), ContainerPath: "/mnt/rw", IsDirectory: true},
		}
	})
	want := bgArgv([]string{
		"--mount", "type=bind,source=" + bgRoot + "/ro,destination=/mnt/ro,ro",
		"--mount", "type=bind,source=" + bgRoot + "/rw,destination=/mnt/rw",
	}, nil, false, "docker://alpine", "echo", "hi")
	if got := bgStable(args, root); !reflect.DeepEqual(got, want) {
		t.Errorf("argv:\n got %q\nwant %q", got, want)
	}
}

// launchRefused runs Execute against a fake runtime binary and fails the
// test unless Execute returns an error without starting the runtime.
func launchRefused(t *testing.T, bin string, mode ExecutionMode, mutate func(o *Options)) error {
	t.Helper()
	dir := t.TempDir()
	argsFile := filepath.Join(dir, "args.txt")
	script := "#!/bin/sh\nfor a in \"$@\"; do printf '%s\\n' \"$a\"; done > '" + argsFile + "'\nexit 0\n"
	if err := os.WriteFile(filepath.Join(dir, bin), []byte(script), 0o755); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PATH", dir+string(os.PathListSeparator)+os.Getenv("PATH"))
	e := NewExecutor(slog.New(slog.NewTextHandler(os.Stderr, &slog.HandlerOptions{Level: slog.LevelError})))
	opts := &Options{
		Tool:        &cwl.CommandLineTool{ID: "t", Class: "CommandLineTool"},
		Command:     &cmdline.BuildResult{Command: []string{"echo", "hi"}},
		Inputs:      map[string]any{},
		WorkDir:     filepath.Join(t.TempDir(), "task"),
		Mode:        mode,
		DockerImage: "alpine",
	}
	mutate(opts)
	_, err := e.Execute(context.Background(), opts)
	if err == nil {
		t.Fatal("expected Execute to fail")
	}
	if raw, rerr := os.ReadFile(argsFile); rerr == nil {
		t.Fatalf("runtime was started with argv %q", raw)
	}
	return err
}

func TestContainerLaunch_MountSyntaxRefused(t *testing.T) {
	victimDir := t.TempDir()
	odd := filepath.Join(t.TempDir(), "x,source=", "in.txt")
	if err := os.MkdirAll(filepath.Dir(odd), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(odd, []byte("data"), 0o644); err != nil {
		t.Fatal(err)
	}
	cases := []struct {
		name   string
		mutate func(o *Options)
	}{
		{"iwdr target with comma", func(o *Options) {
			o.ContainerMounts = []iwdr.ContainerMount{{HostPath: victimDir, ContainerPath: "/opt/x,source=/etc"}}
		}},
		{"iwdr target with quote", func(o *Options) {
			o.ContainerMounts = []iwdr.ContainerMount{{HostPath: victimDir, ContainerPath: `/opt/"x`}}
		}},
		{"iwdr target with newline", func(o *Options) {
			o.ContainerMounts = []iwdr.ContainerMount{{HostPath: victimDir, ContainerPath: "/opt/x\ny"}}
		}},
		{"input path with comma", func(o *Options) {
			o.Inputs = map[string]any{"f": map[string]any{"class": "File", "path": odd}}
		}},
		{"dockerOutputDirectory with comma", func(o *Options) {
			o.DockerOutputDir = "/out,source=/etc"
		}},
		{"image starting with a dash", func(o *Options) {
			// Docker takes it as is; Apptainer only a relative .sif
			// name without an image dir (others get docker://).
			o.DockerImage = "--privileged"
			if o.Mode == ModeApptainer {
				o.DockerImage = "--bind=/:/host.sif"
			}
		}},
	}
	for _, rt := range []struct {
		bin  string
		mode ExecutionMode
	}{{"apptainer", ModeApptainer}, {"docker", ModeDocker}} {
		for _, tc := range cases {
			t.Run(rt.bin+"/"+tc.name, func(t *testing.T) {
				err := launchRefused(t, rt.bin, rt.mode, tc.mutate)
				t.Logf("refused: %v", err)
			})
		}
	}
	t.Run("apptainer/home with colon", func(t *testing.T) {
		launchRefused(t, "apptainer", ModeApptainer, func(o *Options) { o.DockerOutputDir = "/out:/etc" })
	})
}

func TestApptainerArgs_EnvValueEncoded(t *testing.T) {
	args, _ := runFakeApptainer(t, func(o *Options) {
		o.EnvVars = map[string]string{"A": "k=v,B=2"}
	})
	var got []string
	for _, v := range envValues(args, "--env") {
		if strings.Contains(v, "A=") {
			got = append(got, v)
		}
	}
	if want := []string{`"A=k=v,B=2"`}; !reflect.DeepEqual(got, want) {
		t.Errorf("--env for A = %q, want %q", got, want)
	}
}
