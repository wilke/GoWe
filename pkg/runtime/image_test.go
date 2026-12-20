package runtime

import (
	"context"
	"testing"
)

// TestRuntimes_RefuseInvalidImage checks that both container runtimes
// refuse an image reference runtimearg.Image refuses, before running.
func TestRuntimes_RefuseInvalidImage(t *testing.T) {
	for _, image := range []string{"--privileged", "img extra", "shock://shock.example.org/node/0f6c8c1e-2d0a-4f3b-9c55-1a2b3c4d5e6f", "docker://alpine"} {
		for name, rt := range map[string]func(CommandRunner) Runtime{
			"docker":    func(r CommandRunner) Runtime { return NewDockerWithRunner(r) },
			"apptainer": func(r CommandRunner) Runtime { return NewApptainerWithRunner(r) },
		} {
			r := &argsRunner{}
			if _, err := rt(r).Run(context.Background(), RunSpec{
				Image: image, Command: []string{"true"}, WorkDir: t.TempDir(),
			}); err == nil {
				t.Errorf("%s: image %q accepted", name, image)
			}
			if r.args != nil {
				t.Errorf("%s: image %q: command ran with %q", name, image, r.args)
			}
		}
	}
}
