//go:build unix

package toolexec

import (
	"os"
	"path/filepath"
	"reflect"
	"testing"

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
