package toolexec

import (
	"context"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"time"

	"github.com/me/gowe/internal/iwdr"
	"github.com/me/gowe/internal/runtimearg"
	"github.com/me/gowe/pkg/model"
	gort "github.com/me/gowe/pkg/runtime"
	"github.com/me/gowe/pkg/staging"
)

// ResolveApptainerImage resolves a DockerRequirement image name for Apptainer.
// If the image ends with ".sif", it is treated as a local SIF file:
//   - Absolute paths are used as-is.
//   - Relative paths are resolved against imageDir (from --image-dir flag,
//     made absolute); the name itself must stay below it lexically
//     (runtimearg.Image refuses ".."). Symlinks inside imageDir are followed
//     wherever they point: the image dir is the operator's. Without imageDir
//     a relative path is refused.
//
// Non-.sif images are prefixed with "docker://" for registry pulls. Every
// reference must pass runtimearg.Image. A missing file is not an error here
// (the runtime reports it).
func ResolveApptainerImage(dockerImage, imageDir string) (string, error) {
	if err := runtimearg.Image(dockerImage); err != nil {
		return "", err
	}
	if !strings.HasSuffix(dockerImage, ".sif") {
		return "docker://" + dockerImage, nil
	}
	if filepath.IsAbs(dockerImage) {
		return dockerImage, nil
	}
	if imageDir == "" {
		return "", fmt.Errorf("container image %q is a relative .sif path: the worker needs --image-dir to resolve it", dockerImage)
	}
	imageDir, err := filepath.Abs(imageDir)
	if err != nil {
		return "", fmt.Errorf("container image %q: image dir: %w", dockerImage, err)
	}
	return filepath.Join(imageDir, dockerImage), nil
}

// secretMaskMinLength is the minimum secret value length eligible for
// masking, to avoid pathological over-redaction of common short substrings
// (e.g. a 2-byte value matching part of an unrelated argument). Tied to
// model.MinSecretValueBytes: submission secrets are validated to be at least
// that long (model.ValidateSecrets, #260 fix round), so every real secret is
// coverable; a worker-operator --secret shorter than this is a configuration
// choice outside GoWe's control.
const secretMaskMinLength = model.MinSecretValueBytes

// processGroupGrace is how long a cancelled tool's process group has between
// SIGTERM and SIGKILL (see setupProcessGroupCancel).
const processGroupGrace = 10 * time.Second

// MaskSecretValues returns a copy of args with every occurrence of a secret
// value replaced by "***REDACTED***", for logging only. The real argv (args)
// is never mutated — callers must keep using the original slice to actually
// run the command. Values shorter than secretMaskMinLength bytes are
// skipped.
func MaskSecretValues(args []string, secrets map[string]string) []string {
	if len(secrets) == 0 {
		return args
	}
	masked := make([]string, len(args))
	copy(masked, args)
	for _, v := range secrets {
		if len(v) < secretMaskMinLength {
			continue
		}
		for i, a := range masked {
			if strings.Contains(a, v) {
				masked[i] = strings.ReplaceAll(a, v, "***REDACTED***")
			}
		}
	}
	return masked
}

// combinedMaskSecrets unions opts.MaskSecrets (the full secret-value set,
// including job-only values that never reach the container env) with
// opts.SecretEnvVars (env-exposed values), so every log-masking call site
// covers both without every caller having to populate MaskSecrets — a
// caller that only ever sets SecretEnvVars (e.g. existing tests, or a
// worker-level --secret with no task involved) still gets full coverage of
// what it set.
func combinedMaskSecrets(opts *Options) map[string]string {
	if len(opts.MaskSecrets) == 0 {
		return opts.SecretEnvVars
	}
	if len(opts.SecretEnvVars) == 0 {
		return opts.MaskSecrets
	}
	merged := make(map[string]string, len(opts.MaskSecrets)+len(opts.SecretEnvVars))
	for k, v := range opts.SecretEnvVars {
		merged[k] = v
	}
	for k, v := range opts.MaskSecrets {
		merged[k] = v
	}
	return merged
}

// secretEnvAssignments returns "<prefix><NAME>=<value>" environment
// assignments for every secret, meant to be appended to an exec.Cmd's Env so
// the container runtime's CLI (docker, or Apptainer via the APPTAINERENV_
// prefix) forwards the value from its own process environment rather than
// having it appear on the child process's argv (H5). Order is
// non-deterministic (map iteration) — callers that need to compare output in
// tests should treat the result as a set.
func secretEnvAssignments(secrets map[string]string, prefix string) []string {
	if len(secrets) == 0 {
		return nil
	}
	out := make([]string, 0, len(secrets))
	for name, value := range secrets {
		out = append(out, prefix+name+"="+value)
	}
	return out
}

// baseToolEnv returns the base environment for a tool process that runs
// directly on the host (no container boundary). Only an allow-list of host
// variables is passed through (PATH, LANG, LC_*, TZ, USER, LOGNAME, SHELL,
// TERM; plus NVIDIA_*, CUDA_* and LD_LIBRARY_PATH when the task has GPU
// access), so the worker's own secrets (BVBRC_TOKEN, SHOCK_TOKEN, AWS_*, ...)
// never reach the tool. opts.InheritHostEnv restores the full os.Environ().
func baseToolEnv(opts *Options) []string {
	if opts.InheritHostEnv {
		return os.Environ()
	}
	env := gort.BaseHostEnv(opts.GPU.HasAccess())
	for _, name := range opts.PreserveEnv {
		if v, ok := os.LookupEnv(name); ok {
			env = append(env, name+"="+v)
		}
	}
	return env
}

// ApptainerIsolationArgs returns the isolation flags placed right after the
// apptainer subcommand: "--containall --cleanenv" by default, or only
// "--cleanenv" when noContainall is set (worker --apptainer-no-containall).
func ApptainerIsolationArgs(noContainall bool) []string {
	if noContainall {
		return []string{"--cleanenv"}
	}
	return []string{"--containall", "--cleanenv"}
}

// executeLocal executes a tool locally without Docker in the specified work directory.
func (e *Executor) executeLocal(ctx context.Context, opts *Options) (*Result, error) {
	startTime := time.Now()
	e.logger.Info("executing locally", "command", MaskSecretValues(opts.Command.Command, combinedMaskSecrets(opts)))

	tool := opts.Tool
	workDir := opts.WorkDir
	cmdResult := opts.Command
	inputs := opts.Inputs

	// Create the working directory.
	if err := os.MkdirAll(workDir, 0755); err != nil {
		return nil, fmt.Errorf("create work directory: %w", err)
	}

	// Stage input files.
	if err := stageInputFiles(inputs, workDir); err != nil {
		return nil, fmt.Errorf("stage inputs: %w", err)
	}

	// Build command.
	if len(cmdResult.Command) == 0 {
		return nil, fmt.Errorf("empty command")
	}

	// Check for ShellCommandRequirement - run through shell if present.
	var cmd *exec.Cmd
	if hasShellCommandRequirement(tool) {
		// Join command parts with proper shell quoting.
		cmdStr := cmdResult.JoinForShell()
		cmd = exec.CommandContext(ctx, "/bin/sh", "-c", cmdStr)
	} else {
		cmd = exec.CommandContext(ctx, cmdResult.Command[0], cmdResult.Command[1:]...)
	}
	// On cancel, signal the whole process group, not just the direct child.
	release := setupProcessGroupCancel(cmd, processGroupGrace)
	defer release()
	cmd.Dir = workDir

	// Set environment variables.
	// Start from an allow-listed base environment (never the full host
	// environment, which can carry provider tokens and worker secrets), then
	// add the CWL-required vars. --inherit-host-env restores the old behavior.
	cmd.Env = baseToolEnv(opts)

	// CWL spec requires HOME=$runtime.outdir and TMPDIR=$runtime.tmpdir
	tmpDir := workDir + "_tmp"
	if err := os.MkdirAll(tmpDir, 0755); err != nil {
		return nil, fmt.Errorf("create tmp dir: %w", err)
	}
	cmd.Env = append(cmd.Env, "HOME="+workDir)
	cmd.Env = append(cmd.Env, "TMPDIR="+tmpDir)

	// Add environment variables from EnvVarRequirement.
	envVars := extractEnvVars(tool, inputs, opts.JobRequirements, opts.Runtime)
	for name, value := range envVars {
		cmd.Env = append(cmd.Env, fmt.Sprintf("%s=%s", name, value))
	}

	// Add environment variables from worker config.
	for name, value := range opts.EnvVars {
		cmd.Env = append(cmd.Env, name+"="+value)
	}
	for name, value := range opts.SecretEnvVars {
		cmd.Env = append(cmd.Env, name+"="+value)
	}

	// GPU support: CUDA_VISIBLE_DEVICES (with CUDA_DEVICE_ORDER) for specific
	// devices, or empty when GPU access is denied (GPUConfig.CUDAEnv).
	// Appended last, so it wins over inherited and requirement values.
	cmd.Env = append(cmd.Env, opts.GPU.CUDAEnv()...)

	// Handle stdin.
	if cmdResult.Stdin != "" {
		stdin, err := e.openStdin(workDir, cmdResult.Stdin)
		if err != nil {
			return nil, err
		}
		defer stdin.Close()
		cmd.Stdin = stdin
	}

	// Determine stdout capture filename.
	stdoutCapture := cmdResult.Stdout
	if stdoutCapture == "" && hasStdoutOutput(tool) {
		stdoutCapture = "cwl.stdout.txt"
	}

	// Handle stdout - capture to temp file first, then move to workDir after execution.
	// This prevents the stdout file from appearing in the workDir during execution
	// (e.g., affecting `find` commands that scan the workDir).
	// Always tee into a buffer for log reporting.
	var stdoutFile *os.File
	var stdoutTempPath string
	stdoutBuf := newTailBuffer(maxLogCapture)
	if stdoutCapture != "" {
		var err error
		stdoutFile, err = os.CreateTemp("", "cwl-stdout-*")
		if err != nil {
			return nil, fmt.Errorf("create stdout temp file: %w", err)
		}
		stdoutTempPath = stdoutFile.Name()
		defer os.Remove(stdoutTempPath)
		defer stdoutFile.Close()
		cmd.Stdout = io.MultiWriter(stdoutFile, stdoutBuf)
	} else {
		cmd.Stdout = stdoutBuf
	}

	// Determine stderr capture filename.
	stderrCapture := cmdResult.Stderr
	if stderrCapture == "" && hasStderrOutput(tool) {
		stderrCapture = "cwl.stderr.txt"
	}

	// Handle stderr - capture to temp file first, then move to workDir after execution.
	// Always tee into a buffer for log reporting.
	var stderrFile *os.File
	var stderrTempPath string
	stderrBuf := newTailBuffer(maxLogCapture)
	if stderrCapture != "" {
		var err error
		stderrFile, err = os.CreateTemp("", "cwl-stderr-*")
		if err != nil {
			return nil, fmt.Errorf("create stderr temp file: %w", err)
		}
		stderrTempPath = stderrFile.Name()
		defer os.Remove(stderrTempPath)
		defer stderrFile.Close()
		cmd.Stderr = io.MultiWriter(stderrFile, stderrBuf)
	} else {
		cmd.Stderr = stderrBuf
	}

	// Run command and capture exit code.
	var exitCode int
	runErr := cmd.Run()
	release()
	if ctx.Err() != nil {
		// Cancelled or timed out: never a success, whatever exit code the tool
		// chose when it caught SIGTERM.
		return nil, fmt.Errorf("command cancelled: %w", ctx.Err())
	}
	if err := runErr; err != nil {
		exitErr, ok := err.(*exec.ExitError)
		if ok {
			exitCode = exitErr.ExitCode()
			if !isSuccessCode(exitCode, tool.SuccessCodes) {
				return nil, fmt.Errorf("command failed: %w", err)
			}
		} else {
			return nil, fmt.Errorf("command failed: %w", err)
		}
	}

	// Move stdout/stderr from temp files to the workDir after command completion.
	if stdoutCapture != "" && stdoutTempPath != "" {
		stdoutFile.Close()
		stdoutFinalPath, err := iwdr.LocalDest(workDir, stdoutCapture, "stdout")
		if err != nil {
			return nil, err
		}
		if err := moveFile(stdoutTempPath, stdoutFinalPath); err != nil {
			return nil, fmt.Errorf("move stdout file: %w", err)
		}
	}
	if stderrCapture != "" && stderrTempPath != "" {
		stderrFile.Close()
		stderrFinalPath, err := iwdr.LocalDest(workDir, stderrCapture, "stderr")
		if err != nil {
			return nil, err
		}
		if err := moveFile(stderrTempPath, stderrFinalPath); err != nil {
			return nil, fmt.Errorf("move stderr file: %w", err)
		}
	}

	// Capture resource usage from ProcessState.
	peakMemoryKB := getResourceUsage(cmd.ProcessState)
	duration := time.Since(startTime)

	// Collect outputs (passing exit code for runtime.exitCode).
	outputs, err := e.CollectOutputs(tool, workDir, inputs, exitCode, opts.OutDir, opts.Namespaces)
	if err != nil {
		return nil, collectOutputsError(err, stderrBuf.String(), combinedMaskSecrets(opts))
	}

	return &Result{
		Outputs:      outputs,
		ExitCode:     exitCode,
		Stdout:       stdoutBuf.String(),
		Stderr:       stderrBuf.String(),
		PeakMemoryKB: peakMemoryKB,
		StartTime:    startTime,
		Duration:     duration,
	}, nil
}

// executeInDocker executes a tool in a Docker container with the specified work directory.
// Note: For containerized execution, resource usage captures the container CLI process overhead,
// not the application inside the container.
func (e *Executor) executeInDocker(ctx context.Context, opts *Options) (*Result, error) {
	startTime := time.Now()
	dockerImage := opts.DockerImage
	e.logger.Info("executing in Docker", "image", dockerImage, "command", MaskSecretValues(opts.Command.Command, combinedMaskSecrets(opts)))

	tool := opts.Tool
	workDir := opts.WorkDir
	cmdResult := opts.Command
	inputs := opts.Inputs
	containerMounts := opts.ContainerMounts
	dockerOutputDir := opts.DockerOutputDir

	// Create directories for this execution.
	tmpDir := workDir + "_tmp"
	outputDir := workDir + "_output" // For dockerOutputDirectory
	for _, dir := range []string{workDir, tmpDir, outputDir} {
		if err := os.MkdirAll(dir, 0755); err != nil {
			return nil, fmt.Errorf("create directory %s: %w", dir, err)
		}
	}

	// Stage input files.
	if err := stageInputFiles(inputs, workDir); err != nil {
		return nil, fmt.Errorf("stage inputs: %w", err)
	}

	// Build Docker command.
	dockerArgs := []string{"run", "--rm", "-i"}

	// GPU support: use --gpus for NVIDIA GPU passthrough.
	// Docker's NVIDIA runtime remaps GPUs inside the container, so device=3
	// on the host becomes device 0 inside. Do not set CUDA_VISIBLE_DEVICES
	// since --gpus already restricts visibility and the host device IDs
	// don't match the remapped container device IDs. The device list is
	// passed as `"device=a,b"`, quotes included (GPUConfig.DockerGPUArgs); no
	// --gpus at all when GPU access is denied.
	dockerArgs = append(dockerArgs, opts.GPU.DockerGPUArgs()...)

	// Resource limits for container execution.
	if opts.Resources.RamMB > 0 {
		dockerArgs = append(dockerArgs, "--memory", fmt.Sprintf("%dm", opts.Resources.RamMB))
	}
	if opts.Resources.Cores > 0 {
		dockerArgs = append(dockerArgs, "--cpus", fmt.Sprintf("%d", opts.Resources.Cores))
	}

	// Network isolation: disable network access unless NetworkAccess requirement enables it.
	// CWL spec: NetworkAccess defaults to false (no network access).
	if !hasNetworkAccess(tool) {
		dockerArgs = append(dockerArgs, "--network", "none")
	}

	// Determine container working directory.
	containerWorkDir := "/var/spool/cwl"
	if dockerOutputDir != "" {
		// When dockerOutputDirectory is specified, outputs go there instead.
		containerWorkDir = dockerOutputDir
	}

	if opts.DockerVolume != "" {
		// Shared volume mode: mount the named volume into the tool container.
		// All files (workdir, staged inputs, uploads) are under the volume mount.
		// Paths are valid as-is — no host path translation needed.
		//
		// Determine the volume mount point by walking up from workDir to the
		// second path component (e.g., /workdir/scratch/task_xxx → /workdir).
		volumeMountPoint := workDir
		for {
			parent := filepath.Dir(volumeMountPoint)
			if parent == "/" || parent == "." {
				break
			}
			volumeMountPoint = parent
		}
		if err := runtimearg.BindValue(opts.DockerVolume); err != nil {
			return nil, fmt.Errorf("docker volume: %w", err)
		}
		if err := runtimearg.BindValue(volumeMountPoint); err != nil {
			return nil, fmt.Errorf("docker volume mount point: %w", err)
		}
		dockerArgs = append(dockerArgs, "-v", opts.DockerVolume+":"+volumeMountPoint)

		// Use the actual workdir path as the container working directory.
		// The runtime context was already built with workDir in cwltool.go.
		containerWorkDir = workDir
		if dockerOutputDir != "" {
			containerWorkDir = dockerOutputDir
			// Mount the output directory at the dockerOutputDirectory path.
			// Use volume-subpath so the tool container can write to the
			// dockerOutputDirectory and outputs are captured on the volume.
			subpath := strings.TrimPrefix(outputDir, volumeMountPoint+"/")
			if err := checkMountPaths(subpath, dockerOutputDir); err != nil {
				return nil, fmt.Errorf("dockerOutputDirectory: %w", err)
			}
			dockerArgs = append(dockerArgs, "--mount",
				fmt.Sprintf("type=volume,source=%s,target=%s,volume-subpath=%s",
					opts.DockerVolume, dockerOutputDir, subpath))
		}
		dockerArgs = append(dockerArgs, "-w", containerWorkDir)

		// CWL spec requires HOME=$runtime.outdir and TMPDIR=$runtime.tmpdir.
		dockerArgs = append(dockerArgs, "-e", "HOME="+containerWorkDir)
		dockerArgs = append(dockerArgs, "-e", "TMPDIR="+tmpDir)

		// Mount input files from outside the volume using path translation.
		mounts := CollectInputMounts(inputs)
		for containerPath, hostPath := range mounts {
			if strings.HasPrefix(hostPath, volumeMountPoint+"/") {
				continue // Already accessible via the named volume.
			}
			// The resolved host path is what gets mounted: check that one.
			if err := CheckInputPath(hostPath, opts.InputRoots); err != nil {
				return nil, fmt.Errorf("input mount: %w", err)
			}
			// Out-of-volume files: use host path translation.
			translatedPath := translateDockerPath(hostPath, opts.DockerHostPathMap)
			mountArgs, err := dockerBindMount(translatedPath, containerPath, true)
			if err != nil {
				return nil, fmt.Errorf("input mount: %w", err)
			}
			dockerArgs = append(dockerArgs, mountArgs...)
		}

		// Mount IWDR files at absolute paths.
		for _, m := range containerMounts {
			if strings.HasPrefix(m.HostPath, volumeMountPoint+"/") {
				if m.HostPath == m.ContainerPath {
					continue // Same path, already in volume.
				}
				// HostPath is on the volume but needs a different container path.
				// Use volume-subpath to mount from the named volume.
				subpath := strings.TrimPrefix(m.HostPath, volumeMountPoint+"/")
				if err := checkMountPaths(subpath, m.ContainerPath); err != nil {
					return nil, fmt.Errorf("InitialWorkDirRequirement mount: %w", err)
				}
				roOpt := ""
				if m.ReadOnly {
					roOpt = ",readonly"
				}
				dockerArgs = append(dockerArgs, "--mount",
					fmt.Sprintf("type=volume,source=%s,target=%s,volume-subpath=%s%s",
						opts.DockerVolume, m.ContainerPath, subpath, roOpt))
				continue
			}
			absHostPath := translateDockerPath(ResolveSymlinks(m.HostPath), opts.DockerHostPathMap)
			mountArgs, err := dockerBindMount(absHostPath, m.ContainerPath, m.ReadOnly)
			if err != nil {
				return nil, fmt.Errorf("InitialWorkDirRequirement mount: %w", err)
			}
			dockerArgs = append(dockerArgs, mountArgs...)
		}

		// Extra bind mounts (pre-staged datasets, admin paths).
		for _, eb := range opts.ExtraBinds {
			src := translateDockerPath(ResolveSymlinks(eb.HostPath), opts.DockerHostPathMap)
			mountArgs, err := dockerBindMount(src, eb.ContainerPath, false)
			if err != nil {
				return nil, fmt.Errorf("extra bind: %w", err)
			}
			dockerArgs = append(dockerArgs, mountArgs...)
		}
	} else {
		// Bind mount mode: mount working directory with optional host path translation.
		// Use --mount syntax to handle paths with colons (Docker -v uses : as separator).
		absWorkDir := translateDockerPath(ResolveSymlinks(workDir), opts.DockerHostPathMap)
		mountArgs, err := dockerBindMount(absWorkDir, "/var/spool/cwl", false)
		if err != nil {
			return nil, fmt.Errorf("working directory mount: %w", err)
		}
		dockerArgs = append(dockerArgs, mountArgs...)

		// If dockerOutputDirectory is specified, mount outputDir there.
		if dockerOutputDir != "" {
			absOutputDir := translateDockerPath(ResolveSymlinks(outputDir), opts.DockerHostPathMap)
			mountArgs, err := dockerBindMount(absOutputDir, dockerOutputDir, false)
			if err != nil {
				return nil, fmt.Errorf("dockerOutputDirectory mount: %w", err)
			}
			dockerArgs = append(dockerArgs, mountArgs...)
		}

		// Set working directory.
		dockerArgs = append(dockerArgs, "-w", containerWorkDir)

		// Mount tmp directory.
		absTmpDir := translateDockerPath(ResolveSymlinks(tmpDir), opts.DockerHostPathMap)
		if mountArgs, err = dockerBindMount(absTmpDir, "/tmp", false); err != nil {
			return nil, fmt.Errorf("tmp directory mount: %w", err)
		}
		dockerArgs = append(dockerArgs, mountArgs...)

		// Mount input files that are outside working directory.
		mounts := CollectInputMounts(inputs)
		for containerPath, hostPath := range mounts {
			// The resolved host path is what gets mounted: check that one.
			if err := CheckInputPath(hostPath, opts.InputRoots); err != nil {
				return nil, fmt.Errorf("input mount: %w", err)
			}
			translatedPath := translateDockerPath(hostPath, opts.DockerHostPathMap)
			mountArgs, err := dockerBindMount(translatedPath, containerPath, true)
			if err != nil {
				return nil, fmt.Errorf("input mount: %w", err)
			}
			dockerArgs = append(dockerArgs, mountArgs...)
		}

		// Mount files/directories at absolute paths (from InitialWorkDirRequirement with absolute entryname).
		for _, m := range containerMounts {
			absHostPath := translateDockerPath(ResolveSymlinks(m.HostPath), opts.DockerHostPathMap)
			mountArgs, err := dockerBindMount(absHostPath, m.ContainerPath, m.ReadOnly)
			if err != nil {
				return nil, fmt.Errorf("InitialWorkDirRequirement mount: %w", err)
			}
			dockerArgs = append(dockerArgs, mountArgs...)
		}

		// Extra bind mounts (pre-staged datasets, admin paths).
		for _, eb := range opts.ExtraBinds {
			src := translateDockerPath(ResolveSymlinks(eb.HostPath), opts.DockerHostPathMap)
			mountArgs, err := dockerBindMount(src, eb.ContainerPath, false)
			if err != nil {
				return nil, fmt.Errorf("extra bind: %w", err)
			}
			dockerArgs = append(dockerArgs, mountArgs...)
		}

		// CWL spec requires HOME=$runtime.outdir and TMPDIR=$runtime.tmpdir
		dockerArgs = append(dockerArgs, "-e", "HOME="+containerWorkDir)
		dockerArgs = append(dockerArgs, "-e", "TMPDIR=/tmp")
	}

	// Set environment variables from EnvVarRequirement.
	envVars := extractEnvVars(tool, inputs, opts.JobRequirements, opts.Runtime)
	for name, value := range envVars {
		dockerArgs = append(dockerArgs, "-e", name+"="+value)
	}

	// Add environment variables from worker config.
	for name, value := range opts.EnvVars {
		dockerArgs = append(dockerArgs, "-e", name+"="+value)
	}
	// H5: secret values never go on the argv (readable for the lifetime of
	// the container launch via `ps auxww` / `/proc/<pid>/cmdline` by any
	// local user on the worker host) — pass "-e NAME" (name only) and let
	// the docker CLI forward the value from its OWN process environment,
	// which we set below via cmd.Env.
	for name := range opts.SecretEnvVars {
		dockerArgs = append(dockerArgs, "-e", name)
	}

	// Add image.
	if err := runtimearg.Image(dockerImage); err != nil {
		return nil, err
	}
	dockerArgs = append(dockerArgs, dockerImage)

	// Add tool command. For ShellCommandRequirement, wrap in /bin/sh -c.
	if hasShellCommandRequirement(tool) {
		cmdStr := cmdResult.JoinForShell()
		dockerArgs = append(dockerArgs, "/bin/sh", "-c", cmdStr)
	} else {
		dockerArgs = append(dockerArgs, cmdResult.Command...)
	}

	e.logger.Debug("docker command", "args", MaskSecretValues(dockerArgs, combinedMaskSecrets(opts)))

	cmd := exec.CommandContext(ctx, "docker", dockerArgs...)
	// On cancel, SIGTERM the docker CLI's process group; the CLI proxies it to
	// the container (sig-proxy, on by default). Limitation: if the container
	// ignores SIGTERM for longer than processGroupGrace, the CLI is SIGKILLed
	// and the container may outlive it (no --cidfile / docker kill yet).
	release := setupProcessGroupCancel(cmd, processGroupGrace)
	defer release()
	// cmd.Env must start from the current environment (matching executeLocal)
	// so nothing else breaks, plus one NAME=value assignment per secret for
	// the bare "-e NAME" entries above — docker forwards the value from its
	// own environment rather than ever seeing it on dockerArgs.
	cmd.Env = append(os.Environ(), secretEnvAssignments(opts.SecretEnvVars, "")...)

	// Handle stdin.
	if cmdResult.Stdin != "" {
		stdin, err := e.openStdin(workDir, cmdResult.Stdin)
		if err != nil {
			return nil, err
		}
		defer stdin.Close()
		cmd.Stdin = stdin
	}

	// Determine stdout capture filename.
	stdoutCapture := cmdResult.Stdout
	if stdoutCapture == "" && hasStdoutOutput(tool) {
		stdoutCapture = "cwl.stdout.txt"
	}

	// Handle stdout - capture to file if specified or needed for output.
	// Always tee into a buffer for log reporting.
	stdoutBuf := newTailBuffer(maxLogCapture)
	var stdoutFile *os.File
	if stdoutCapture != "" {
		var err error
		stdoutFile, err = createCapture(workDir, stdoutCapture, "stdout")
		if err != nil {
			return nil, err
		}
		defer stdoutFile.Close()
		cmd.Stdout = io.MultiWriter(stdoutFile, stdoutBuf)
	} else {
		cmd.Stdout = stdoutBuf
	}

	// Determine stderr capture filename.
	stderrCapture := cmdResult.Stderr
	if stderrCapture == "" && hasStderrOutput(tool) {
		stderrCapture = "cwl.stderr.txt"
	}

	// Handle stderr - capture to file if specified or needed for output.
	// Always capture stderr in a buffer for error/log reporting.
	stderrBuf := newTailBuffer(maxLogCapture)
	var stderrFile *os.File
	if stderrCapture != "" {
		var err error
		stderrFile, err = createCapture(workDir, stderrCapture, "stderr")
		if err != nil {
			return nil, err
		}
		defer stderrFile.Close()
		cmd.Stderr = io.MultiWriter(stderrFile, stderrBuf)
	} else {
		cmd.Stderr = stderrBuf
	}

	// Run Docker command and capture exit code.
	var exitCode int
	runErr := cmd.Run()
	release()
	if ctx.Err() != nil {
		// Cancelled or timed out: never a success, whatever exit code the tool
		// chose when it caught SIGTERM.
		return nil, fmt.Errorf("command cancelled: %w", ctx.Err())
	}
	if err := runErr; err != nil {
		exitErr, ok := err.(*exec.ExitError)
		if ok {
			exitCode = exitErr.ExitCode()
			if !isSuccessCode(exitCode, tool.SuccessCodes) {
				stderrMsg := strings.TrimSpace(stderrBuf.String())
				if stderrMsg != "" {
					return nil, fmt.Errorf("docker command failed (exit %d): %s", exitCode, stderrMsg)
				}
				return nil, fmt.Errorf("docker command failed: %w", err)
			}
		} else {
			return nil, fmt.Errorf("docker command failed: %w", err)
		}
	}

	// Capture resource usage from ProcessState (note: this is for the docker CLI, not the container).
	peakMemoryKB := getResourceUsage(cmd.ProcessState)
	duration := time.Since(startTime)

	// If dockerOutputDirectory was used, copy outputs from outputDir to workDir.
	if dockerOutputDir != "" {
		if err := iwdr.CopyDirContents(outputDir, workDir); err != nil {
			return nil, fmt.Errorf("copy outputs from dockerOutputDirectory: %w", err)
		}
	}

	// Collect outputs (passing exit code for runtime.exitCode).
	outputs, err := e.CollectOutputs(tool, workDir, inputs, exitCode, opts.OutDir, opts.Namespaces)
	if err != nil {
		return nil, collectOutputsError(err, stderrBuf.String(), combinedMaskSecrets(opts))
	}

	return &Result{
		Outputs:      outputs,
		ExitCode:     exitCode,
		Stdout:       stdoutBuf.String(),
		Stderr:       stderrBuf.String(),
		PeakMemoryKB: peakMemoryKB,
		StartTime:    startTime,
		Duration:     duration,
	}, nil
}

// executeInApptainer executes a tool in an Apptainer container with the specified work directory.
// Note: For containerized execution, resource usage captures the container CLI process overhead,
// not the application inside the container.
func (e *Executor) executeInApptainer(ctx context.Context, opts *Options) (*Result, error) {
	startTime := time.Now()
	dockerImage := opts.DockerImage
	e.logger.Info("executing in Apptainer", "image", dockerImage, "image_dir", opts.ImageDir, "command", MaskSecretValues(opts.Command.Command, combinedMaskSecrets(opts)))

	tool := opts.Tool
	workDir := opts.WorkDir
	cmdResult := opts.Command
	inputs := opts.Inputs
	containerMounts := opts.ContainerMounts
	dockerOutputDir := opts.DockerOutputDir

	// Create directories for this execution.
	tmpDir := workDir + "_tmp"
	outputDir := workDir + "_output" // For dockerOutputDirectory
	for _, dir := range []string{workDir, tmpDir, outputDir} {
		if err := os.MkdirAll(dir, 0755); err != nil {
			return nil, fmt.Errorf("create directory %s: %w", dir, err)
		}
	}

	// Stage input files.
	if err := stageInputFiles(inputs, workDir); err != nil {
		return nil, fmt.Errorf("stage inputs: %w", err)
	}

	// Fetched datasets: checked against every other mount of the container
	// before the argv is built.
	if len(opts.ImageMounts) > 0 {
		containerHome := "/var/spool/cwl"
		if dockerOutputDir != "" {
			containerHome = dockerOutputDir
		}
		if err := checkImageMounts(opts, containerHome, CollectInputMounts(inputs)); err != nil {
			return nil, err
		}
	}

	// Build Apptainer command.
	// Use "exec" by default. Switch to "run" when the command relies on the
	// Docker ENTRYPOINT (detected by the first command element being a flag
	// like "-c"). "run" honors the image's runscript (Docker ENTRYPOINT),
	// while "exec" bypasses it.
	apptainerSubcmd := "exec"
	if !hasShellCommandRequirement(tool) && len(cmdResult.Command) > 0 && strings.HasPrefix(cmdResult.Command[0], "-") {
		apptainerSubcmd = "run"
	}
	apptainerArgs := []string{apptainerSubcmd}
	// Isolation: --containall gives the container its own PID namespace, a
	// private /tmp and /var/tmp and no implicit host mounts ($HOME, cwd);
	// --cleanenv stops the host environment (worker secrets) leaking in.
	// Everything the tool needs is bound explicitly below. Secrets are still
	// delivered via APPTAINERENV_* in the process environment.
	apptainerArgs = append(apptainerArgs, ApptainerIsolationArgs(opts.ApptainerNoContainall)...)

	// Determine container working directory.
	containerWorkDir := "/var/spool/cwl"
	if dockerOutputDir != "" {
		containerWorkDir = dockerOutputDir
	}

	// Mount working directory and set HOME.
	// Apptainer does not allow overriding HOME via --env; use --home instead
	// which both bind-mounts the directory and sets $HOME.
	absWorkDir := ResolveSymlinks(workDir)
	if err := runtimearg.BindValue(absWorkDir); err != nil {
		return nil, fmt.Errorf("working directory: %w", err)
	}
	if err := runtimearg.BindValue(containerWorkDir); err != nil {
		return nil, fmt.Errorf("dockerOutputDirectory: %w", err)
	}
	apptainerArgs = append(apptainerArgs, "--home", absWorkDir+":"+containerWorkDir)

	// If dockerOutputDirectory is specified and differs from default,
	// also mount workDir at /var/spool/cwl for CWL compatibility.
	if dockerOutputDir != "" {
		mountArgs, err := apptainerMount(absWorkDir, "/var/spool/cwl", "")
		if err != nil {
			return nil, fmt.Errorf("working directory mount: %w", err)
		}
		apptainerArgs = append(apptainerArgs, mountArgs...)
		absOutputDir := ResolveSymlinks(outputDir)
		if mountArgs, err = apptainerMount(absOutputDir, dockerOutputDir, ""); err != nil {
			return nil, fmt.Errorf("dockerOutputDirectory mount: %w", err)
		}
		apptainerArgs = append(apptainerArgs, mountArgs...)
	}

	// Set working directory.
	apptainerArgs = append(apptainerArgs, "--pwd", containerWorkDir)

	// Mount tmp directory.
	absTmpDir := ResolveSymlinks(tmpDir)
	mountArgs, err := apptainerMount(absTmpDir, "/tmp", "")
	if err != nil {
		return nil, fmt.Errorf("tmp directory mount: %w", err)
	}
	apptainerArgs = append(apptainerArgs, mountArgs...)

	// Mount input files that are outside working directory.
	// Use --mount instead of --bind to handle colons in paths.
	mounts := CollectInputMounts(inputs)
	for containerPath, hostPath := range mounts {
		// The resolved host path is what gets mounted: check that one.
		if err := CheckInputPath(hostPath, opts.InputRoots); err != nil {
			return nil, fmt.Errorf("input mount: %w", err)
		}
		mountArgs, err := apptainerMount(hostPath, containerPath, "ro")
		if err != nil {
			return nil, fmt.Errorf("input mount: %w", err)
		}
		apptainerArgs = append(apptainerArgs, mountArgs...)
	}

	// Mount files/directories at absolute paths (from InitialWorkDirRequirement with absolute entryname).
	for _, m := range containerMounts {
		absHostPath := ResolveSymlinks(m.HostPath)
		mountOpts := ""
		if m.ReadOnly {
			mountOpts = "ro"
		}
		mountArgs, err := apptainerMount(absHostPath, m.ContainerPath, mountOpts)
		if err != nil {
			return nil, fmt.Errorf("InitialWorkDirRequirement mount: %w", err)
		}
		apptainerArgs = append(apptainerArgs, mountArgs...)
	}

	// Extra bind mounts (pre-staged datasets, admin paths).
	for _, eb := range opts.ExtraBinds {
		mountArgs, err := apptainerMount(ResolveSymlinks(eb.HostPath), eb.ContainerPath, "")
		if err != nil {
			return nil, fmt.Errorf("extra bind: %w", err)
		}
		apptainerArgs = append(apptainerArgs, mountArgs...)
	}

	// Fetched datasets (SquashFS files of the artifact cache), read-only.
	for _, im := range opts.ImageMounts {
		mountArgs, err := apptainerMount(im.Source, im.Destination, "image-src="+im.ImageSrc+",ro")
		if err != nil {
			return nil, fmt.Errorf("fetched dataset mount: %w", err)
		}
		apptainerArgs = append(apptainerArgs, mountArgs...)
	}

	// CWL spec requires TMPDIR=$runtime.tmpdir (HOME is already set by --home above).
	apptainerArgs = append(apptainerArgs, "--env", "TMPDIR=/tmp")

	// Set environment variables from EnvVarRequirement.
	envVars := extractEnvVars(tool, inputs, opts.JobRequirements, opts.Runtime)
	for name, value := range envVars {
		envArgs, err := apptainerEnvArgs(name + "=" + value)
		if err != nil {
			return nil, fmt.Errorf("EnvVarRequirement: %w", err)
		}
		apptainerArgs = append(apptainerArgs, envArgs...)
	}

	// Add environment variables from worker config.
	for name, value := range opts.EnvVars {
		envArgs, err := apptainerEnvArgs(name + "=" + value)
		if err != nil {
			return nil, fmt.Errorf("worker environment: %w", err)
		}
		apptainerArgs = append(apptainerArgs, envArgs...)
	}
	// H5: no --env for secrets at all (unlike Docker's "-e NAME" bare-name
	// form, Apptainer's --env has no way to name-without-value). Instead set
	// APPTAINERENV_<NAME>=<value> in cmd.Env below — Apptainer auto-injects
	// any APPTAINERENV_* variable from its own process environment into the
	// container, so the value never appears on apptainerArgs / `ps auxww`.

	// GPU support: use --nv for NVIDIA GPU passthrough. --nv exposes every
	// device node, so CUDA_VISIBLE_DEVICES (with CUDA_DEVICE_ORDER) is what
	// restricts a task to its devices, or to none when GPU access is denied
	// (no --nv then either; GPUConfig.CUDAEnv).
	if opts.GPU.HasAccess() {
		apptainerArgs = append(apptainerArgs, "--nv")
	}
	for _, kv := range opts.GPU.CUDAEnv() {
		apptainerArgs = append(apptainerArgs, "--env", kv)
	}

	// Resource limits for container execution. Apptainer --memory/--cpus need
	// cgroups v2 unified mode and, rootless, the matching controller delegated
	// to the user's systemd manager. The worker detects both at startup
	// (internal/worker/cgroup_delegation.go) and logs a WARN for each limit it
	// cannot enforce; each flag is gated on its own controller.
	if opts.Resources.ApptainerCgroups {
		if opts.Resources.RamMB > 0 && opts.Resources.CgroupMemory {
			apptainerArgs = append(apptainerArgs, "--memory", fmt.Sprintf("%dM", opts.Resources.RamMB))
		}
		if opts.Resources.Cores > 0 && opts.Resources.CgroupCPU {
			apptainerArgs = append(apptainerArgs, "--cpus", fmt.Sprintf("%d", opts.Resources.Cores))
		}
	}

	// Network isolation: disable network access unless NetworkAccess requirement enables it.
	// CWL spec: NetworkAccess defaults to false (no network access).
	// Apptainer --net requires unprivileged user namespace support (allow net users/groups
	// in apptainer.conf). On systems without it, the flag is silently ignored.
	// A service (opts.Service) always uses the host network: clients and the
	// worker's health check reach it on its port.
	if opts.Service == nil && !hasNetworkAccess(tool) {
		apptainerArgs = append(apptainerArgs, "--net", "--network", "none")
	}

	// Resolve image: local .sif files are used directly, others get docker:// prefix.
	// When the caller verified an image (token-bearing tasks: the worker hashed
	// opts.ResolvedImage against the blessed digests), launch exactly that
	// path rather than re-resolving, so the verified file is the one run.
	resolvedImage := opts.ResolvedImage
	if resolvedImage == "" {
		var err error
		if resolvedImage, err = ResolveApptainerImage(dockerImage, opts.ImageDir); err != nil {
			return nil, err
		}
	}
	// Only the artifact cache launches its own images (fetched and
	// authorised for this task). Any other local image is resolved once,
	// refused in the cache or in a directory a task can write, and launched
	// by its real path, so check, digest and launch name one file. A path
	// the worker already resolved (and hashed) must resolve to itself.
	if !opts.ResolvedImageCached && !opts.TrustPaths {
		real, err := ResolveLocalImage(resolvedImage, dockerImage, opts.ImageDir, opts.InputRoots, opts.WritableDirs, opts.ImageRootIDs)
		if err != nil {
			return nil, err
		}
		if opts.ResolvedImage != "" && real != opts.ResolvedImage {
			return nil, fmt.Errorf("container image %s changed after it was checked (it now resolves to %s)", opts.ResolvedImage, real)
		}
		resolvedImage = real
	}
	e.logger.Debug("resolved apptainer image", "original", dockerImage, "resolved", resolvedImage)
	// The submitted reference passed runtimearg.Image in the resolution; the
	// resolved path may hold the operator's --image-dir (white space
	// allowed), so only the option form is refused here.
	if strings.HasPrefix(resolvedImage, "-") {
		return nil, fmt.Errorf("container image %q starts with '-'", resolvedImage)
	}
	apptainerArgs = append(apptainerArgs, resolvedImage)

	// Add tool command. For ShellCommandRequirement, wrap in /bin/sh -c.
	if hasShellCommandRequirement(tool) {
		cmdStr := cmdResult.JoinForShell()
		apptainerArgs = append(apptainerArgs, "/bin/sh", "-c", cmdStr)
	} else {
		apptainerArgs = append(apptainerArgs, cmdResult.Command...)
	}

	e.logger.Debug("apptainer command", "args", MaskSecretValues(apptainerArgs, combinedMaskSecrets(opts)))

	// A service starts with this same argv and returns at once with a handle
	// (service.go): files for stdout/stderr, Start instead of Run, its own
	// process context; no output collection.
	if opts.Service != nil {
		return e.startApptainerService(opts, apptainerArgs, startTime)
	}

	cmd := exec.CommandContext(ctx, "apptainer", apptainerArgs...)
	// On cancel, signal the whole apptainer runtime tree, not just the client.
	release := setupProcessGroupCancel(cmd, processGroupGrace)
	defer release()
	// The apptainer client process itself keeps the current environment (it
	// needs HOME, PATH, APPTAINER_* settings); --cleanenv keeps all of it out of
	// the container. One APPTAINERENV_NAME=value assignment per secret is the
	// only way values enter the container — see the H5 note above the
	// (removed) --env loop.
	cmd.Env = append(os.Environ(), secretEnvAssignments(opts.SecretEnvVars, "APPTAINERENV_")...)

	// Handle stdin.
	if cmdResult.Stdin != "" {
		stdin, err := e.openStdin(workDir, cmdResult.Stdin)
		if err != nil {
			return nil, err
		}
		defer stdin.Close()
		cmd.Stdin = stdin
	}

	// Determine stdout capture filename.
	stdoutCapture := cmdResult.Stdout
	if stdoutCapture == "" && hasStdoutOutput(tool) {
		stdoutCapture = "cwl.stdout.txt"
	}

	// Handle stdout - capture to file if specified or needed for output.
	// Always tee into a buffer for log reporting.
	stdoutBuf := newTailBuffer(maxLogCapture)
	var stdoutFile *os.File
	if stdoutCapture != "" {
		var err error
		stdoutFile, err = createCapture(workDir, stdoutCapture, "stdout")
		if err != nil {
			return nil, err
		}
		defer stdoutFile.Close()
		cmd.Stdout = io.MultiWriter(stdoutFile, stdoutBuf)
	} else {
		cmd.Stdout = stdoutBuf
	}

	// Determine stderr capture filename.
	stderrCapture := cmdResult.Stderr
	if stderrCapture == "" && hasStderrOutput(tool) {
		stderrCapture = "cwl.stderr.txt"
	}

	// Handle stderr - capture to file if specified or needed for output.
	// Always capture stderr in a buffer for error/log reporting.
	stderrBuf := newTailBuffer(maxLogCapture)
	var stderrFile *os.File
	if stderrCapture != "" {
		var err error
		stderrFile, err = createCapture(workDir, stderrCapture, "stderr")
		if err != nil {
			return nil, err
		}
		defer stderrFile.Close()
		cmd.Stderr = io.MultiWriter(stderrFile, stderrBuf)
	} else {
		cmd.Stderr = stderrBuf
	}

	// Run Apptainer command and capture exit code.
	var exitCode int
	runErr := cmd.Run()
	release()
	if ctx.Err() != nil {
		// Cancelled or timed out: never a success, whatever exit code the tool
		// chose when it caught SIGTERM.
		return nil, fmt.Errorf("command cancelled: %w", ctx.Err())
	}
	if err := runErr; err != nil {
		exitErr, ok := err.(*exec.ExitError)
		if ok {
			exitCode = exitErr.ExitCode()
			if !isSuccessCode(exitCode, tool.SuccessCodes) {
				stderrMsg := strings.TrimSpace(stderrBuf.String())
				if stderrMsg != "" {
					return nil, fmt.Errorf("apptainer command failed (exit %d): %s", exitCode, stderrMsg)
				}
				return nil, fmt.Errorf("apptainer command failed: %w", err)
			}
		} else {
			return nil, fmt.Errorf("apptainer command failed: %w", err)
		}
	}

	// Capture resource usage from ProcessState (note: this is for the apptainer CLI, not the container).
	peakMemoryKB := getResourceUsage(cmd.ProcessState)
	duration := time.Since(startTime)

	// If dockerOutputDirectory was used, copy outputs from outputDir to workDir.
	if dockerOutputDir != "" {
		if err := iwdr.CopyDirContents(outputDir, workDir); err != nil {
			return nil, fmt.Errorf("copy outputs from dockerOutputDirectory: %w", err)
		}
	}

	// Collect outputs (passing exit code for runtime.exitCode).
	outputs, err := e.CollectOutputs(tool, workDir, inputs, exitCode, opts.OutDir, opts.Namespaces)
	if err != nil {
		return nil, collectOutputsError(err, stderrBuf.String(), combinedMaskSecrets(opts))
	}

	return &Result{
		Outputs:      outputs,
		ExitCode:     exitCode,
		Stdout:       stdoutBuf.String(),
		Stderr:       stderrBuf.String(),
		PeakMemoryKB: peakMemoryKB,
		StartTime:    startTime,
		Duration:     duration,
	}, nil
}

// moveFile moves a file from src to dst, attempting rename first then falling back to copy.
func moveFile(src, dst string) error {
	if err := os.Rename(src, dst); err == nil {
		return nil
	}
	// Cross-device fallback: copy then remove.
	data, err := os.ReadFile(src)
	if err != nil {
		return err
	}
	if err := os.WriteFile(dst, data, 0644); err != nil {
		return err
	}
	return os.Remove(src)
}

// ResolveSymlinks resolves symlinks in a path for Docker mounts.
// Delegates to the shared staging package.
// apptainerMount returns the arguments for an Apptainer bind mount.
// Uses --mount instead of --bind to correctly handle colons in paths
// (--bind uses colons as delimiters, which breaks on paths like "A:Gln2Cys").
// A source or destination the mount syntax would split is refused.
func apptainerMount(src, dst, opts string) ([]string, error) {
	if err := checkMountPaths(src, dst); err != nil {
		return nil, err
	}
	spec := "type=bind,source=" + src + ",destination=" + dst
	if opts != "" {
		spec += "," + opts
	}
	return []string{"--mount", spec}, nil
}

func ResolveSymlinks(path string) string {
	return staging.ResolveSymlinks(path)
}

// dockerBindMount returns the arguments for a Docker bind mount, read-only
// when readOnly is set. A source or target the mount syntax would split is
// refused.
func dockerBindMount(src, dst string, readOnly bool) ([]string, error) {
	if err := checkMountPaths(src, dst); err != nil {
		return nil, err
	}
	spec := fmt.Sprintf("type=bind,source=%s,target=%s", src, dst)
	if readOnly {
		spec += ",readonly"
	}
	return []string{"--mount", spec}, nil
}

// checkMountPaths checks the source and target of one --mount option.
func checkMountPaths(src, dst string) error {
	if err := runtimearg.MountValue(src); err != nil {
		return fmt.Errorf("mount source: %w", err)
	}
	if err := runtimearg.MountValue(dst); err != nil {
		return fmt.Errorf("mount target: %w", err)
	}
	return nil
}

// checkImageMounts checks opts.ImageMounts before the Apptainer argv is
// built: every value fits the --mount syntax, every Source is a file of the
// artifact cache (strictly below a DenyRoots entry of opts.InputRoots: the
// only path below one a container may get, set by the worker alone), and no
// Destination is equal to, an ancestor of or a descendant of the container
// home (/var/spool/cwl), the output directory (containerHome), /tmp, an
// input mount (inputMounts' container paths), an InitialWorkDirRequirement
// mount, an extra bind or another fetched dataset.
func checkImageMounts(opts *Options, containerHome string, inputMounts map[string]string) error {
	if len(opts.ImageMounts) == 0 {
		return nil
	}
	_, deny := splitRoots(opts.InputRoots)
	type mount struct{ what, path string }
	others := []mount{{"the container home", "/var/spool/cwl"}, {"the output directory", containerHome}, {"the container's", "/tmp"}}
	for p := range inputMounts {
		others = append(others, mount{"the input mount", p})
	}
	for _, m := range opts.ContainerMounts {
		others = append(others, mount{"the InitialWorkDirRequirement mount", m.ContainerPath})
	}
	for _, eb := range opts.ExtraBinds {
		others = append(others, mount{"the extra bind", eb.ContainerPath})
	}
	nested := func(a, b string) bool { return pathWithinDir(a, b) || pathWithinDir(b, a) }
	for i, im := range opts.ImageMounts {
		if err := checkMountPaths(im.Source, im.Destination); err != nil {
			return fmt.Errorf("fetched dataset mount: %w", err)
		}
		if err := runtimearg.MountValue(im.ImageSrc); err != nil {
			return fmt.Errorf("fetched dataset mount: image-src: %w", err)
		}
		if !filepath.IsAbs(im.Source) || filepath.Clean(im.Source) != im.Source || !strictlyBelow(im.Source, deny) {
			return fmt.Errorf("fetched dataset mount: %s is not a file of the worker's artifact cache", im.Source)
		}
		for _, o := range others {
			if nested(im.Destination, o.path) {
				return fmt.Errorf("fetched dataset at %s conflicts with %s %s: a dataset path may not be equal to, above or below another mount of the container", im.Destination, o.what, o.path)
			}
		}
		for _, o := range opts.ImageMounts[:i] {
			if nested(im.Destination, o.Destination) {
				return fmt.Errorf("fetched dataset at %s conflicts with the fetched dataset at %s: a dataset path may not be equal to, above or below another mount of the container", im.Destination, o.Destination)
			}
		}
	}
	return nil
}

// pathWithinDir reports whether p is dir or lies below it (lexically).
func pathWithinDir(p, dir string) bool {
	rel, err := filepath.Rel(dir, p)
	return err == nil && (rel == "." || filepath.IsLocal(rel))
}

// strictlyBelow reports whether p lies below (not at) one of roots.
func strictlyBelow(p string, roots []string) bool {
	for _, r := range roots {
		if rel, err := filepath.Rel(r, p); err == nil && rel != "." && filepath.IsLocal(rel) {
			return true
		}
	}
	return false
}

// apptainerEnvArgs returns "--env" arguments for kv entries ("NAME=value"),
// encoded so that apptainer reads each as exactly one variable.
func apptainerEnvArgs(kvs ...string) ([]string, error) {
	var args []string
	for _, kv := range kvs {
		v, err := runtimearg.ApptainerEnv(kv)
		if err != nil {
			return nil, err
		}
		args = append(args, "--env", v)
	}
	return args, nil
}

// translateDockerPath translates a container path to the Docker host path.
// This is needed for Docker-in-Docker scenarios where the worker container
// uses the host's Docker socket. Paths in docker run commands must be valid
// on the host, not inside the worker container.
func translateDockerPath(path string, pathMap map[string]string) string {
	if pathMap == nil || len(pathMap) == 0 {
		return path
	}

	// Try each mapping prefix.
	for containerPrefix, hostPrefix := range pathMap {
		if strings.HasPrefix(path, containerPrefix) {
			return hostPrefix + strings.TrimPrefix(path, containerPrefix)
		}
	}

	return path
}
