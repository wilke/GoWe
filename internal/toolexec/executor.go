// Package toolexec provides shared CWL tool execution logic.
// This package is used by both cwl-runner and worker to execute CommandLineTools.
package toolexec

import (
	"context"
	"fmt"
	"github.com/me/gowe/internal/cwlexpr"
	"log/slog"
	"time"

	"github.com/me/gowe/internal/cmdline"
	"github.com/me/gowe/internal/iwdr"
	"github.com/me/gowe/pkg/cwl"
	gort "github.com/me/gowe/pkg/runtime"
)

// ExecutionMode specifies how the tool should be executed.
type ExecutionMode int

const (
	// ModeLocal executes tools directly on the host.
	ModeLocal ExecutionMode = iota
	// ModeDocker executes tools in Docker containers.
	ModeDocker
	// ModeApptainer executes tools in Apptainer containers.
	ModeApptainer
)

// Result holds the result of a tool execution including metrics.
type Result struct {
	Outputs      map[string]any
	ExitCode     int
	Stdout       string
	Stderr       string
	PeakMemoryKB int64
	StartTime    time.Time
	Duration     time.Duration

	// Service is the handle of a service started with Options.Service (nil
	// otherwise); Outputs, ExitCode, Stdout and Stderr are then unset.
	Service ServiceHandle

	// Scope is the task's scope as it was before the tool ran (nil with
	// Options.TrustPaths): the outputs were checked against it, and later
	// checks (worker stage-out) use it too, so a tool cannot widen it by
	// replacing a staged input.
	Scope *iwdr.TaskScope
}

// maxLogCapture is the maximum number of bytes captured for stdout/stderr
// reporting. Output beyond this limit is truncated to the last maxLogCapture
// bytes so that the tail (most useful for debugging) is preserved.
const maxLogCapture = 256 * 1024 // 256 KB

// GPUConfig holds GPU configuration for one execution: the worker's static
// --gpu / --gpu-id (Enabled, DeviceID), the devices assigned to this task
// (Devices), or GPU access denied (AccessDenied). It is the shared
// runtime.GPUConfig, so the legacy runtimes and toolexec make the same
// decisions (HasAccess, CUDAEnv, DockerGPUArgs).
type GPUConfig = gort.GPUConfig

// ResourceConfig holds resource limits for container execution.
type ResourceConfig struct {
	Cores            int   // Effective CPU cores for this task
	RamMB            int64 // Effective memory in MiB for this task
	ApptainerCgroups bool  // System supports cgroups v2 unified (Apptainer --memory/--cpus)
	CgroupCPU        bool  // cpu controller usable: gate for Apptainer --cpus
	CgroupMemory     bool  // memory controller usable: gate for Apptainer --memory
}

// ExtraBind represents an additional bind mount for container execution.
type ExtraBind struct {
	HostPath      string
	ContainerPath string
}

// ImageMount is a read-only mount of a directory inside an image file (a
// fetched SquashFS dataset): Apptainer mounts the directory ImageSrc of the
// image Source at Destination. Source is a file of the worker's artifact
// cache, set by the worker alone.
type ImageMount struct {
	Source      string
	Destination string
	ImageSrc    string
}

// Options configures a tool execution.
type Options struct {
	// Tool is the CWL CommandLineTool to execute.
	Tool *cwl.CommandLineTool

	// Command is the built command line from cmdline package.
	Command *cmdline.BuildResult

	// Inputs are the resolved input values.
	Inputs map[string]any

	// WorkDir is the execution working directory.
	WorkDir string

	// OutDir is the output directory path (for runtime.outdir expressions).
	OutDir string

	// Mode specifies the execution mode (local, docker, apptainer).
	Mode ExecutionMode

	// DockerImage is the container image to use (for docker/apptainer modes).
	DockerImage string

	// ContainerMounts are additional mounts for InitialWorkDirRequirement.
	ContainerMounts []iwdr.ContainerMount

	// DockerOutputDir is a custom output directory inside the container.
	DockerOutputDir string

	// Namespaces maps namespace prefixes to URIs for format resolution.
	Namespaces map[string]string

	// DockerHostPathMap maps container paths to Docker host paths.
	// This is needed for Docker-in-Docker scenarios where the worker runs
	// in a container but uses the host's Docker socket.
	// Format: container_path -> host_path
	DockerHostPathMap map[string]string

	// DockerVolume is a named Docker volume shared between the worker and
	// tool containers. When set, the volume is mounted into tool containers
	// and all paths under the volume mount point are used directly without
	// host path translation.
	DockerVolume string

	// ImageDir is the base directory for resolving relative .sif image paths.
	// When a DockerRequirement specifies a .sif file (e.g., "all.sif"),
	// it is resolved relative to this directory.
	ImageDir string

	// ResolvedImage, when non-empty, is the exact image reference passed to
	// Apptainer instead of ResolveApptainerImage(DockerImage, ImageDir). The
	// worker sets it to the symlink-resolved path whose sha256 it verified
	// against the blessed digests, so verification and launch use the same file.
	ResolvedImage string

	// ResolvedImageCached marks ResolvedImage as set by the worker's
	// artifact cache (a Shock image fetched and authorised for this task).
	// Any other local image, resolved here or given in ResolvedImage, is
	// resolved once by ResolveLocalImage (InputRoots' DenyRoots entries,
	// WritableDirs) and launched by its real path, unless TrustPaths.
	ResolvedImageCached bool

	// WritableDirs are the directories a task on this worker can write
	// (NewInputRoots form: work dir, stage-out dirs, extra binds, datasets,
	// pre-stage dir). No local image may lie in one (ResolveLocalImage).
	WritableDirs []string

	// ImageRootIDs are the identities of the cache and of WritableDirs
	// (NewRootIDs, taken at start-up): an image reached under another path
	// to one of them is refused as well (ResolveLocalImage).
	ImageRootIDs RootIDs

	// GPU configuration for container execution.
	GPU GPUConfig

	// Resources holds resource limits for container execution.
	Resources ResourceConfig

	// JobRequirements are cwl:requirements from the job file.
	// These can add or override tool requirements.
	JobRequirements []any

	// Runtime is the runtime context used for building the command line. It is
	// also used to evaluate EnvVarRequirement expressions so $(runtime.*) agrees
	// with arguments. nil falls back to cwlexpr.DefaultRuntimeContext.
	Runtime *cwlexpr.RuntimeContext

	// ExtraBinds are additional bind mounts injected into containers.
	// Used for pre-staged reference datasets and admin-specified paths.
	ExtraBinds []ExtraBind

	// ImageMounts are the task's fetched datasets, mounted read-only after
	// the ExtraBinds (Apptainer only: any other mode refuses them). Each
	// Source must lie in the artifact cache (a DenyRoots entry of
	// InputRoots), the one place no job input may name; no Destination may
	// be equal to, above or below another mount of the container.
	ImageMounts []ImageMount

	// InputRoots, when set (NewInputRoots), confines the input files and
	// directories bind-mounted into a container: each must pass
	// CheckInputPath. It also narrows the task scope (stdin, outputs): an
	// input that fails CheckInputPath is not part of it. Empty: no
	// allow-list.
	InputRoots []string

	// SecretEnvVars are environment variables injected into containers.
	// These are set by the worker admin and never stored in task data.
	// Delivered via the process environment (cmd.Env), never on the
	// container-runtime argv — see H5: docker gets a bare "-e NAME" argv
	// entry and the value in cmd.Env; apptainer gets an APPTAINERENV_NAME
	// entry in cmd.Env and no --env for it at all.
	SecretEnvVars map[string]string

	// EnvVars are non-secret environment variables injected into containers.
	EnvVars map[string]string

	// MaskSecrets is the full set of secret values (a superset of
	// SecretEnvVars: it also covers job-only secret values, e.g. a
	// cwltool:Secrets input consumed via $(inputs.x) in a commandLineBinding,
	// which never appear in SecretEnvVars but can still land in the built
	// command argv) used ONLY to redact log lines before they are written —
	// never for container delivery. Falls back to SecretEnvVars when unset
	// so callers that only ever set SecretEnvVars keep working.
	MaskSecrets map[string]string

	// InheritHostEnv restores the pre-hardening behavior for ModeLocal: the
	// tool process inherits the full host environment instead of the
	// allow-list built by baseToolEnv. Degraded mode (worker
	// --inherit-host-env).
	InheritHostEnv bool

	// PreserveEnv names host variables that ModeLocal tools may inherit in
	// addition to the allow-list (cwl-runner --preserve-environment).
	PreserveEnv []string

	// ApptainerNoContainall drops --containall (but keeps --cleanenv) from
	// the apptainer command line, for hosts without PID/mount namespace
	// support. Degraded mode (worker --apptainer-no-containall).
	ApptainerNoContainall bool

	// Service, when set, starts the tool as a long-running service instead
	// of running it to completion (worker --service-mode; see ServiceLaunch).
	// ModeApptainer only. Nil runs the tool exactly as without it.
	Service *ServiceLaunch

	// TrustPaths accepts any host path as the tool's stdin and as a
	// collected output. Only the standalone cwl-runner sets it (the local
	// user's own tool and job). Worker and server executors leave it false:
	// stdin and every collected output (glob match, cwl.output.json entry,
	// outputEval result, secondaryFile, Directory listing entry) must
	// resolve inside the task's directories or to an input of the job.
	TrustPaths bool
}

// Executor executes CWL CommandLineTools.
type Executor struct {
	logger *slog.Logger
	// preExistingSymlinks tracks symlinks in the working directory created
	// before tool execution (e.g., by IWDR staging). These are excluded from
	// the CWL spec's "no symlinks outside output dir" check on output collection.
	preExistingSymlinks map[string]bool
	// scope, when set (Options.TrustPaths false), confines stdin and
	// collected outputs to the task's directories and the job's inputs.
	scope *iwdr.TaskScope
}

// NewExecutor creates a new Executor with the given logger.
func NewExecutor(logger *slog.Logger) *Executor {
	if logger == nil {
		logger = slog.Default()
	}
	return &Executor{logger: logger}
}

// SnapshotSymlinks records all symlinks currently in workDir so that
// output collection can distinguish engine-staged symlinks from tool-created ones.
// Call this after IWDR staging but before tool execution.
func (e *Executor) SnapshotSymlinks(workDir string) {
	e.preExistingSymlinks = scanSymlinks(workDir)
}

// Execute runs a CWL tool with the given options.
func (e *Executor) Execute(ctx context.Context, opts *Options) (*Result, error) {
	// Snapshot symlinks before execution so output collection can distinguish
	// engine-staged symlinks (IWDR) from tool-created ones.
	if e.preExistingSymlinks == nil {
		e.SnapshotSymlinks(opts.WorkDir)
	}
	if !opts.TrustPaths {
		var check func(string) error
		if len(opts.InputRoots) > 0 {
			check = func(p string) error { return CheckInputPath(p, opts.InputRoots) }
		}
		e.scope = iwdr.NewTaskScope(opts.WorkDir, opts.Inputs, check)
	}
	if opts.Service != nil && opts.Mode != ModeApptainer {
		return nil, fmt.Errorf("a service runs only in an Apptainer container")
	}
	if len(opts.ImageMounts) > 0 && opts.Mode != ModeApptainer {
		return nil, fmt.Errorf("a fetched dataset is mounted only by Apptainer")
	}
	var res *Result
	var err error
	switch opts.Mode {
	case ModeDocker:
		res, err = e.executeInDocker(ctx, opts)
	case ModeApptainer:
		res, err = e.executeInApptainer(ctx, opts)
	default:
		res, err = e.executeLocal(ctx, opts)
	}
	if res != nil {
		res.Scope = e.scope
	}
	return res, err
}
