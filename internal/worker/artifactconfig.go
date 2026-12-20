package worker

import (
	"errors"
	"fmt"
	"log/slog"
	"path/filepath"
	"strconv"
	"strings"
	"time"

	"github.com/me/gowe/internal/toolexec"
	"github.com/me/gowe/pkg/cwl"
	"github.com/me/gowe/pkg/staging"
)

// minArtifactCacheMaxAge is the smallest positive --artifact-cache-max-age.
const minArtifactCacheMaxAge = time.Hour

// maxAdvertisedShockHosts is the most shock_hosts a registration may send
// (the server's limit).
const maxAdvertisedShockHosts = 32

// errArtifactFlock marks a cache refused by the flock probe: the worker
// starts, but without fetching (no artifact_fetch).
var errArtifactFlock = errors.New("flock")

// ParseByteSize parses a size: a non-negative integer number of bytes,
// optionally followed by B, KiB, MiB, GiB or TiB (case-sensitive), e.g.
// "200GiB".
func ParseByteSize(s string) (int64, error) {
	t := strings.TrimSpace(s)
	mult := int64(1)
	for _, u := range []struct {
		suffix string
		mult   int64
	}{{"KiB", 1 << 10}, {"MiB", 1 << 20}, {"GiB", 1 << 30}, {"TiB", 1 << 40}, {"B", 1}} {
		if strings.HasSuffix(t, u.suffix) {
			t, mult = strings.TrimSpace(strings.TrimSuffix(t, u.suffix)), u.mult
			break
		}
	}
	n, err := strconv.ParseInt(t, 10, 64)
	if err != nil || n < 0 {
		return 0, fmt.Errorf("invalid size %q: want a non-negative integer, optionally with B, KiB, MiB, GiB or TiB (e.g. 200GiB)", s)
	}
	if n > 0 && mult > (1<<62)/n {
		return 0, fmt.Errorf("invalid size %q: too large", s)
	}
	return n * mult, nil
}

// validateArtifactCacheFlags checks the --artifact-cache-* settings on
// their own: sizes not negative, the maximum age 0 or at least 1h, and no
// size or age without --artifact-cache-dir.
func validateArtifactCacheFlags(cfg Config) error {
	if cfg.ArtifactCacheSize < 0 || cfg.ArtifactCacheMinFree < 0 {
		return errors.New("--artifact-cache-size and --artifact-cache-min-free must not be negative")
	}
	if cfg.ArtifactCacheMaxAge < 0 || (cfg.ArtifactCacheMaxAge > 0 && cfg.ArtifactCacheMaxAge < minArtifactCacheMaxAge) {
		return fmt.Errorf("--artifact-cache-max-age must be 0 (never) or at least 1h (got %s)", cfg.ArtifactCacheMaxAge)
	}
	if cfg.ArtifactCacheDir == "" && (cfg.ArtifactCacheSize != 0 || cfg.ArtifactCacheMinFree != 0 || cfg.ArtifactCacheMaxAge != 0) {
		return errors.New("--artifact-cache-size, --artifact-cache-min-free and --artifact-cache-max-age need --artifact-cache-dir")
	}
	return nil
}

// canonicalDir returns p made absolute with its symlinks resolved (as far
// as it exists: a missing tail is joined to the resolved existing part).
func canonicalDir(p string) string {
	abs, err := filepath.Abs(p)
	if err != nil {
		return filepath.Clean(p)
	}
	rest := ""
	cur := abs
	for {
		if real, err := filepath.EvalSymlinks(cur); err == nil {
			return filepath.Join(real, rest)
		}
		parent := filepath.Dir(cur)
		if parent == cur {
			return abs
		}
		rest = filepath.Join(filepath.Base(cur), rest)
		cur = parent
	}
}

// overlaps reports whether a and b (canonical) are the same directory or
// one lies below the other.
func overlaps(a, b string) bool {
	within := func(x, root string) bool {
		rel, err := filepath.Rel(root, x)
		return err == nil && (rel == "." || filepath.IsLocal(rel))
	}
	return within(a, b) || within(b, a)
}

// checkArtifactCacheLocation refuses a cache directory that tools can reach
// (they could change cached images): at, under or above --workdir, an
// --input-root, an --extra-bind, a --dataset, --pre-stage-dir, a file://
// --stage-out, the shared stage-out directory (extraBinds and datasets as
// hostres.ResolveBinds returned them) or --image-dir (a relative .sif name
// resolves below it). Paths are compared with their symlinks resolved.
func checkArtifactCacheLocation(cfg Config, extraBinds []toolexec.ExtraBind, datasets map[string]string) error {
	cache := canonicalDir(cfg.ArtifactCacheDir)
	type named struct{ flag, path string }
	bound := []named{{"--workdir", cfg.WorkDir}, {"--pre-stage-dir", cfg.PreStageDir}, {"--image-dir", cfg.ImageDir}}
	for _, r := range cfg.InputRoots {
		bound = append(bound, named{"--input-root", r})
	}
	for _, eb := range extraBinds {
		bound = append(bound, named{"--extra-bind", eb.HostPath})
	}
	for _, p := range datasets {
		bound = append(bound, named{"--dataset/--pre-stage-dir", p})
	}
	if scheme, p := cwl.ParseLocationScheme(cfg.StageOut); scheme == cwl.SchemeFile && filepath.IsAbs(p) {
		bound = append(bound, named{"--stage-out", p})
	}
	if cfg.Stager.Shared.Enabled && cfg.Stager.Shared.StageOutDir != "" {
		bound = append(bound, named{"--shared-stage-out-dir", cfg.Stager.Shared.StageOutDir})
	}
	for _, b := range bound {
		if b.path == "" {
			continue
		}
		if overlaps(cache, canonicalDir(b.path)) {
			return fmt.Errorf("--artifact-cache-dir %s overlaps %s %s, which tools can reach: use a directory of its own outside every path a task can reach", cfg.ArtifactCacheDir, b.flag, b.path)
		}
	}
	return nil
}

// setupArtifactCache applies --artifact-cache-dir at start-up (New): no
// --apptainer-no-containall (Apptainer then binds $HOME, /tmp, /var/tmp
// and the working directory into every container) and the location rules,
// each an error that stops the start before anything is created; then the
// cache itself (openArtifactCache; a file system on which flock is not
// enforced leaves the worker without a cache, with a WARN). It returns the
// cache (nil without one), whether the worker advertises artifact_fetch,
// and the normalised Shock hosts it advertises: only with the Apptainer
// runtime (a Shock image is a .sif), a usable cache and at least one
// --shock-host. Another runtime keeps the cache but advertises nothing
// (INFO): the cache is not an Apptainer feature.
func setupArtifactCache(cfg Config, containerRuntime string, extraBinds []toolexec.ExtraBind, datasets map[string]string, logger *slog.Logger) (cache *artifactCache, fetch bool, hosts []string, err error) {
	if err := validateArtifactCacheFlags(cfg); err != nil {
		return nil, false, nil, err
	}
	if cfg.ArtifactCacheDir == "" {
		return nil, false, nil, nil
	}
	if cfg.ApptainerNoContainall {
		return nil, false, nil, errors.New("--artifact-cache-dir cannot be used with --apptainer-no-containall: without --containall Apptainer binds $HOME, /tmp, /var/tmp and the working directory into every container")
	}
	if err := checkArtifactCacheLocation(cfg, extraBinds, datasets); err != nil {
		return nil, false, nil, err
	}
	cache, err = openArtifactCache(artifactCacheConfig{
		Dir:      cfg.ArtifactCacheDir,
		MaxBytes: cfg.ArtifactCacheSize,
		MinFree:  cfg.ArtifactCacheMinFree,
		MaxAge:   cfg.ArtifactCacheMaxAge,
	}, nil, logger)
	if errors.Is(err, errArtifactFlock) {
		logger.Warn("artifact cache disabled: this worker fetches no container image from Shock", "dir", cfg.ArtifactCacheDir, "error", err)
		return nil, false, nil, nil
	}
	if err != nil {
		return nil, false, nil, err
	}
	if cfg.ArtifactCacheSize == 0 {
		logger.Warn("artifact cache without a size limit (--artifact-cache-size 0): cached images are removed only by --artifact-cache-max-age", "dir", cache.dir)
	}
	if cfg.AllowHostTools {
		logger.Warn("--allow-host-tools with --artifact-cache-dir: tools run on the host as the worker's user and can change cached images (the same exposure as --image-dir)", "dir", cache.dir)
	}
	for _, h := range cfg.Stager.Shock.Hosts {
		n, nerr := staging.NormalizeShockHost(h)
		if nerr != nil {
			logger.Warn("--shock-host entry not advertised for image fetches", "host", h, "error", nerr)
			continue
		}
		hosts = append(hosts, n)
	}
	switch {
	case containerRuntime != "apptainer":
		logger.Info("artifact cache open, but container images from Shock are not fetched: they are .sif images, which need --runtime apptainer", "dir", cache.dir, "runtime", containerRuntime)
		return cache, false, nil, nil
	case len(hosts) == 0:
		logger.Warn("artifact cache set, but no --shock-host: no container image is fetched from Shock")
		return cache, false, nil, nil
	case len(hosts) > maxAdvertisedShockHosts:
		logger.Warn("too many --shock-host entries to advertise for image fetches", "count", len(hosts), "max", maxAdvertisedShockHosts)
		return cache, false, nil, nil
	}
	logger.Info("artifact cache: container images from Shock are fetched", "dir", cache.dir,
		"size_limit_bytes", cfg.ArtifactCacheSize, "min_free_bytes", cfg.ArtifactCacheMinFree,
		"max_age", cfg.ArtifactCacheMaxAge, "shock_hosts", hosts)
	return cache, true, hosts, nil
}
