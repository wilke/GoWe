package main

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"github.com/me/gowe/internal/hostres"
	"log/slog"
	"net"
	"os"
	"os/exec"
	"os/signal"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"
	"syscall"
	"time"
	"unicode"

	"github.com/me/gowe/internal/cwlexpr"
	"github.com/me/gowe/internal/logging"
	"github.com/me/gowe/internal/worker"
	"github.com/me/gowe/pkg/model"
	"github.com/me/gowe/pkg/staging"
)

// Version is set at build time via -ldflags.
var Version = "dev"

func main() {
	var cfg worker.Config

	// Server connection flags.
	showVersion := flag.Bool("version", false, "Print the build version and exit")
	flag.StringVar(&cfg.ServerURL, "server", "http://localhost:8080", "GoWe server URL")
	flag.StringVar(&cfg.Name, "name", "", "Worker name (default: hostname)")
	flag.StringVar(&cfg.Group, "group", "default", "Worker group for task scheduling")
	flag.StringVar(&cfg.HostID, "host-id", "", "Host identity reported at registration, used verbatim (1-64 chars of [A-Za-z0-9._-]; default: hash of /etc/machine-id, boot id or hostname)")
	var workerKeyArgv, workerKeyFile string
	flag.StringVar(&workerKeyArgv, "worker-key", "", "REFUSED (any use, even empty): the key would be visible in /proc/<pid>/cmdline; use --worker-key-file")
	flag.StringVar(&workerKeyFile, "worker-key-file", "", "File holding the worker authentication key sent as X-Worker-Key (regular file, mode 0600 or stricter, and not under --workdir/--image-dir/--pre-stage-dir/--extra-bind/--dataset/--input-root paths, which tools can read). Key file only: --worker-key (argv) and "+workerKeyEnv+" (environment) are refused because both are readable by same-uid host processes (/proc/<pid>/cmdline, /proc/<pid>/environ), and tools without DockerRequirement run on the host on a worker with --allow-host-tools")
	flag.StringVar(&cfg.Runtime, "runtime", "none", "Container runtime(s), comma-separated (docker, apptainer, none)")
	flag.StringVar(&cfg.WorkDir, "workdir", "", "Local working directory (default: $TMPDIR/gowe-worker)")
	flag.StringVar(&cfg.StageOut, "stage-out", "local", "Output staging mode (local, file:///path, http://..., s3://bucket; shock:// is refused: Shock uploads follow a submission's output_destination)")
	flag.DurationVar(&cfg.Poll, "poll", 5*time.Second, "Poll interval")
	expressionTimeout := flag.Duration("expression-timeout", cwlexpr.DefaultTimeLimit, "Wall-clock time limit for one CWL JavaScript expression evaluation (expressionLib included); an evaluation over it fails (0 = no limit)")
	flag.BoolVar(&cfg.KeepTaskDirs, "keep-task-dirs", false, "Retain task working directories after successful completion (failed tasks are always kept)")
	flag.DurationVar(&cfg.KeptTaskDirTTL, "kept-task-dir-ttl", 0, "Remove kept task directories (failed, cancelled, debug, --keep-task-dirs, earlier attempts) whose <dir>.kept marker is older than this, checked at start-up and hourly (0 = never; otherwise at least 1h, e.g. 720h)")
	flag.DurationVar(&cfg.ReportRetryWindow, "report-retry-window", worker.DefaultReportRetryWindow, "How long to keep trying to report a task's result while the server is away; the task keeps its slot meanwhile (at least 30s)")

	// Staging mode flags.
	var stageMode string
	flag.StringVar(&stageMode, "stage-mode", "copy", "File staging mode (copy, symlink, reference)")

	// Docker-in-Docker path mapping (also reads DOCKER_HOST_PATH_MAP env var).
	var dockerHostPathMapStr string
	flag.StringVar(&dockerHostPathMapStr, "docker-host-path-map", "", "Path mapping for DinD: 'container1=host1:container2=host2' (or DOCKER_HOST_PATH_MAP env)")

	// Docker volume name for sharing files between worker and tool containers.
	var dockerVolume string
	flag.StringVar(&dockerVolume, "docker-volume", "", "Named Docker volume shared with tool containers (or DOCKER_VOLUME env)")

	// Input path mapping - translates host paths in task inputs to local container paths.
	var inputPathMapStr string
	flag.StringVar(&inputPathMapStr, "input-path-map", "", "Input path mapping: 'hostpath1=localpath1:hostpath2=localpath2' (or INPUT_PATH_MAP env)")

	// Degraded-mode flags (reduced tool isolation).
	flag.BoolVar(&cfg.InheritHostEnv, "inherit-host-env", false, "DEGRADED: let tools run directly on the host (--runtime none) inherit the worker's full environment instead of an allow-list")
	flag.BoolVar(&cfg.ApptainerNoContainall, "apptainer-no-containall", false, "DEGRADED: run Apptainer without --containall (--cleanenv is kept), for hosts without namespace support")
	flag.BoolVar(&cfg.AllowHostTools, "allow-host-tools", false, "DEGRADED: run tools without a container (no DockerRequirement) directly on this host as the worker's user, which can read the worker key file, --secret values and other tasks' files (trusted single-tenant groups only); without it such tasks fail, and the server routes them to a worker that has it. Required with --runtime none")

	// GPU flags.
	flag.BoolVar(&cfg.GPU.Enabled, "gpu", false, "Enable GPU support (passes --nv to Apptainer, --gpus to Docker)")
	flag.StringVar(&cfg.GPU.DeviceID, "gpu-id", "", "Specific GPU device ID (e.g., '0', '1', '0,1') - empty means all/auto")

	// Resource limit flags.
	flag.Int64Var(&cfg.Resources.MaxMemMB, "max-mem", 0, "Maximum memory in MiB for containers (0 = auto-detect from system)")
	flag.IntVar(&cfg.Resources.MaxCPUs, "max-cpus", 0, "Maximum CPUs for containers (0 = auto-detect from system)")
	flag.StringVar(&cfg.Resources.ApptainerCgroupsMode, "apptainer-cgroups", "auto", "Apptainer --cpus/--memory limits: auto (only for cgroup controllers delegated to the user's systemd service, or all when root), on (always), off (never)")

	// Concurrency flags.
	flag.IntVar(&cfg.Concurrency, "concurrency", 1, "Maximum number of tasks run at once (not above the worker's CPUs; with --gpu above 1, each task gets its own GPUs from the nvidia-smi inventory, which is then required)")
	flag.IntVar(&cfg.DefaultTaskCores, "default-task-cores", 0, "Cores charged to and given to a task that requests none, when --concurrency > 1 (0 = max CPUs / concurrency)")
	flag.Int64Var(&cfg.DefaultTaskRamMB, "default-task-ram", 0, "Memory in MiB charged to and given to a task that requests none, when --concurrency > 1 (0 = max memory / concurrency)")

	// Service mode flags (gowe:Service tasks).
	flag.BoolVar(&cfg.ServiceMode, "service-mode", false, "Run long-lived services (gowe:Service tasks) only, at most --concurrency at once; requires --runtime apptainer alone, --worker-key-file and a host id (see docs/tools/worker.md)")
	var servicePortRange string
	flag.StringVar(&servicePortRange, "service-port-range", worker.DefaultServicePortRange, "Ports given to services, LO-HI within 1024-65535, at least --concurrency of them (with --service-mode only)")
	flag.StringVar(&cfg.AdvertiseHost, "advertise-host", "", "Host name or address reported for this worker's services (default: the hostname; with --service-mode only)")
	flag.BoolVar(&cfg.KeepServices, "keep-services", false, "Leave running services running when the worker shuts down, and take them up again at its next start on the same --workdir (with --service-mode only; needs a server of GoWe 0.35.0 or later and a work directory no other worker process uses; see docs/tools/worker.md)")
	flag.BoolVar(&cfg.GPUShare, "gpu-share", false, "Let services that declare gowe:Execution.gpu_memory share a GPU (with --service-mode and --gpu only; the server places them by declared memory; see docs/tools/worker.md)")

	// Image directory for local SIF files.
	flag.StringVar(&cfg.ImageDir, "image-dir", "", "Base directory for resolving relative .sif image paths in DockerRequirement")

	// Pre-staged reference data.
	var preStageDir string
	var extraBindPaths []string
	var datasetAliases map[string]string
	flag.StringVar(&preStageDir, "pre-stage-dir", "", "Directory with pre-staged datasets (auto-scanned, bind-mounted into containers)")
	flag.Var(&rawListFlag{values: &cfg.RouteLabels}, "label", "Worker label 'key=value' (repeatable): tasks whose gowe:Execution.labels it carries may run here; it also takes tasks without labels (not with --service-mode; needs a worker key that names --group)")
	flag.Var(&rawListFlag{values: &cfg.ExclusiveLabels}, "exclusive-label", "Exclusive worker label 'key=value' (repeatable; implies --label): the worker takes only tasks that require every exclusive label (not with --service-mode; needs a worker key that names --group and a server that knows labels)")
	flag.Var(&hostres.StringSliceFlag{Values: &extraBindPaths}, "extra-bind", "Extra bind mount path (repeatable, also comma-separated)")
	flag.Var(&hostres.StringMapFlag{Values: &datasetAliases}, "dataset", "Dataset alias 'id=path' (repeatable, also comma-separated)")
	flag.Var(&hostres.StringSliceFlag{Values: &cfg.InputRoots}, "input-root", "Directory local job inputs may come from (repeatable, also comma-separated). With at least one, local File/Directory inputs must lie (symlinks resolved) below an --input-root, --workdir, a file:// --stage-out, --shared-stage-out-dir, --pre-stage-dir, a --dataset or an --extra-bind path; without any, local inputs are not confined (WARN)")

	// Secret environment variables for containers.
	var secretVars map[string]string
	var secretFile string
	flag.Var(&hostres.StringMapFlag{Values: &secretVars}, "secret", "Secret env var 'NAME=value' injected into containers (repeatable, never sent to server)")
	flag.StringVar(&secretFile, "secret-file", "", "File with secret env vars (NAME=value per line, # comments)")

	// Non-secret environment variables for containers.
	var envVars map[string]string
	var envFile string
	flag.Var(&hostres.StringMapFlag{Values: &envVars}, "env", "Environment var 'NAME=value' injected into containers (repeatable)")
	flag.StringVar(&envFile, "env-file", "", "File with environment vars (NAME=value per line, # comments)")

	// TLS flags (applies to server API + HTTPS staging).
	var caCert string
	var insecure bool
	flag.StringVar(&caCert, "ca-cert", "", "Path to CA certificate PEM file for internal PKI")
	flag.BoolVar(&insecure, "insecure", false, "Skip TLS verification (testing only)")

	// HTTP stager flags.
	var httpTimeout time.Duration
	var httpRetries int
	var httpRetryDelay time.Duration
	var httpCredentials string
	var httpUploadURL string
	var httpUploadMethod string
	flag.DurationVar(&httpTimeout, "http-timeout", 5*time.Minute, "HTTP request timeout")
	flag.IntVar(&httpRetries, "http-retries", 3, "HTTP retry attempts")
	flag.DurationVar(&httpRetryDelay, "http-retry-delay", 1*time.Second, "Initial HTTP retry delay")
	flag.StringVar(&httpCredentials, "http-credentials", "", "Path to credentials JSON file")
	flag.StringVar(&httpUploadURL, "http-upload-url", "", "URL template for StageOut uploads (e.g., https://data.example.com/outputs/{taskID}/{filename}; {relpath} expands to the output path below the task root)")
	flag.StringVar(&httpUploadMethod, "http-upload-method", "PUT", "HTTP method for uploads (PUT or POST)")
	var stagingTokenHostArgs []string
	flag.Var(&rawListFlag{values: &stagingTokenHostArgs}, "staging-token-http-hosts", "Hosts ('host' or 'host:port', ASCII names only, exact and case-insensitive match against the URL's host, the scheme's default port implied when absent, no wildcards) that may receive the submitter's staging token over https (never with --insecure), or http to a loopback IP address (127.0.0.0/8, [::1]; not 'localhost') (repeatable, also comma-separated; default none: the token is never sent over http(s))")
	var stageInDenyPrivate bool
	flag.BoolVar(&stageInDenyPrivate, "stage-in-deny-private", false, "Also refuse http(s) staging connections to loopback, private (RFC 1918, fc00::/7) and unspecified addresses (link-local and cloud metadata addresses are always refused); hosts named in --staging-token-http-hosts, --http-credentials, --http-upload-url and --shock-host are exempt")

	// S3 stager flags.
	var s3Endpoint string
	var s3Region string
	var s3AccessKey string
	var s3SecretKey string
	var s3Bucket string
	var s3PathStyle bool
	var s3DisableSSL bool
	flag.StringVar(&s3Endpoint, "s3-endpoint", "", "S3-compatible endpoint URL (e.g., minio.example.com:9000)")
	flag.StringVar(&s3Region, "s3-region", "us-east-1", "S3 region")
	flag.StringVar(&s3AccessKey, "s3-access-key", "", "S3 access key ID (or AWS_ACCESS_KEY_ID env)")
	flag.StringVar(&s3SecretKey, "s3-secret-key", "", "S3 secret access key (or AWS_SECRET_ACCESS_KEY env)")
	flag.StringVar(&s3Bucket, "s3-bucket", "", "Default S3 bucket for stage-out")
	flag.BoolVar(&s3PathStyle, "s3-path-style", false, "Use path-style S3 addressing (required for MinIO)")
	flag.BoolVar(&s3DisableSSL, "s3-disable-ssl", false, "Disable SSL for S3 (local development only)")

	// Workspace stager flags.
	var workspaceStager bool
	var workspaceURL string
	flag.BoolVar(&workspaceStager, "workspace-stager", false, "Enable workspace (ws://) staging for BV-BRC workspace files")
	flag.StringVar(&workspaceURL, "workspace-url", "", "BV-BRC Workspace service URL (default: production)")

	// Shock stager flags. There is no worker-wide Shock credential: a task's
	// Shock requests carry the credential that came with the task.
	var shockHostArgs []string
	var shockTokenArgv string
	var shockUseHTTP bool
	flag.Var(&rawListFlag{values: &shockHostArgs}, "shock-host", "Shock hosts ('host' or 'host:port', same form as --staging-token-http-hosts) the worker may stage from and upload to with the task's credential (repeatable, also comma-separated; the first is the default for shock://<node id>; default none: no Shock staging)")
	flag.StringVar(&shockTokenArgv, "shock-token", "", "REFUSED (any use, even empty): a worker holds no Shock credential of its own; Shock staging uses the credential that comes with each task, and "+shockTokenEnv+" is refused too")
	flag.BoolVar(&shockUseHTTP, "shock-use-http", false, "Use HTTP instead of HTTPS for Shock (only when every --shock-host is a loopback IP address)")

	// Artifact cache: container images stored as Shock nodes.
	var artifactCacheSize, artifactCacheMinFree string
	flag.StringVar(&cfg.ArtifactCacheDir, "artifact-cache-dir", "", "Directory caching container images stored as Shock nodes (0700; not under --workdir, an --input-root, --extra-bind, --dataset, --pre-stage-dir or a stage-out directory; one host only). With the Apptainer runtime and a --shock-host the worker runs such images (default none: it does not)")
	flag.StringVar(&artifactCacheSize, "artifact-cache-size", "0", "Size limit of the artifact cache, e.g. 200GiB (B, KiB, MiB, GiB, TiB; 0 = no limit)")
	flag.StringVar(&artifactCacheMinFree, "artifact-cache-min-free", "0", "Free space to keep on the artifact cache's file system, e.g. 50GiB (0 = none)")
	flag.DurationVar(&cfg.ArtifactCacheMaxAge, "artifact-cache-max-age", 0, "Remove artifact cache entries unused for longer than this (0 = never; otherwise at least 1h)")

	// Shared filesystem stager flags.
	var sharedEnabled bool
	var sharedPathMapStr string
	var sharedStageOutDir string
	flag.BoolVar(&sharedEnabled, "shared-fs", false, "Enable shared filesystem stager")
	flag.StringVar(&sharedPathMapStr, "shared-path-map", "", "Shared filesystem path mapping: 'host1=local1:host2=local2'")
	flag.StringVar(&sharedStageOutDir, "shared-stage-out-dir", "", "Shared filesystem stage-out directory")

	// Logging flags.
	logLevel := flag.String("log-level", "info", "Log level (debug, info, warn, error)")
	logFormat := flag.String("log-format", "text", "Log format (text, json)")
	debug := flag.Bool("debug", false, "Shorthand for --log-level=debug")
	flag.Parse()

	if *showVersion {
		fmt.Println("gowe-worker " + Version)
		os.Exit(0)
	}

	if *debug {
		*logLevel = "debug"
	}

	logger := logging.NewLogger(logging.ParseLevel(*logLevel), *logFormat)
	cwlexpr.SetTimeLimit(*expressionTimeout)
	if *expressionTimeout <= 0 {
		logger.Warn("CWL expression time limit disabled (--expression-timeout)")
	}

	// Resolve the worker key (file or env only; argv is refused).
	workerKeyOnArgv, shockTokenOnArgv := false, false
	portRangeSet, advertiseHostSet := false, false
	flag.Visit(func(f *flag.Flag) {
		switch f.Name {
		case "worker-key":
			workerKeyOnArgv = true
		case "shock-token":
			shockTokenOnArgv = true
		case "service-port-range":
			portRangeSet = true
		case "advertise-host":
			advertiseHostSet = true
		}
	})
	workerKey, err := resolveWorkerKey(workerKeyOnArgv, workerKeyFile, os.Getenv)
	if err != nil {
		fmt.Fprintf(os.Stderr, "%v\n", err)
		os.Exit(1)
	}
	cfg.WorkerKey = workerKey

	if cfg.InheritHostEnv {
		logger.Warn("--inherit-host-env is set: tools running directly on the host inherit the worker's full environment, including any provider tokens or secrets in it")
	}
	if cfg.ApptainerNoContainall {
		logger.Warn("--apptainer-no-containall is set: Apptainer containers share the host PID namespace and /tmp; only --cleanenv remains")
	}
	if cfg.AllowHostTools {
		logger.Warn("--allow-host-tools is set: tools without a container run directly on this host as the worker's user and can read its key file, secrets and other tasks' files")
	}

	// Validate --concurrency (the capacity and GPU inventory checks follow in
	// worker.New, after CPU/memory/GPU auto-detection).
	if err := worker.ValidateConcurrency(cfg.Concurrency); err != nil {
		fmt.Fprintf(os.Stderr, "%v\n", err)
		os.Exit(1)
	}
	if err := worker.ValidateKeptTaskDirTTL(cfg.KeptTaskDirTTL); err != nil {
		fmt.Fprintf(os.Stderr, "%v\n", err)
		os.Exit(1)
	}
	if err := worker.ValidateReportRetryWindow(cfg.ReportRetryWindow); err != nil {
		fmt.Fprintf(os.Stderr, "%v\n", err)
		os.Exit(1)
	}
	// Artifact cache sizes (the location and the rest: worker.New).
	for _, sz := range []struct {
		flag string
		val  string
		dst  *int64
	}{{"--artifact-cache-size", artifactCacheSize, &cfg.ArtifactCacheSize}, {"--artifact-cache-min-free", artifactCacheMinFree, &cfg.ArtifactCacheMinFree}} {
		n, err := worker.ParseByteSize(sz.val)
		if err != nil {
			fmt.Fprintf(os.Stderr, "%s: %v\n", sz.flag, err)
			os.Exit(1)
		}
		*sz.dst = n
	}

	// Validate runtime flag.
	if err := model.ValidateRuntimes(cfg.Runtime); err != nil {
		fmt.Fprintf(os.Stderr, "%v\n", err)
		os.Exit(1)
	}

	// Validate declared runtimes are actually installed.
	declaredRuntime := cfg.Runtime
	cfg.Runtime = validateInstalledRuntimes(cfg.Runtime, logger)

	// Service mode: refuse an invalid flag combination before anything starts
	// (worker.New checks host id, GPU inventory and the advertised host).
	portLo, portHi, err := checkServiceModeFlags(serviceModeFlags{
		serviceMode:      cfg.ServiceMode,
		keepServices:     cfg.KeepServices,
		gpuShare:         cfg.GPUShare,
		gpu:              cfg.GPU.Enabled,
		portRangeSet:     portRangeSet,
		advertiseHostSet: advertiseHostSet,
		portRange:        servicePortRange,
		declaredRuntime:  declaredRuntime,
		installedRuntime: cfg.Runtime,
		apptainerOnPath:  onPath("apptainer"),
		goos:             runtime.GOOS,
		workerKeyFile:    workerKeyFile,
		inheritHostEnv:   cfg.InheritHostEnv,
		noContainall:     cfg.ApptainerNoContainall,
		concurrency:      cfg.Concurrency,
	})
	if err != nil {
		fmt.Fprintf(os.Stderr, "%v\n", err)
		os.Exit(1)
	}
	cfg.ServicePortLo, cfg.ServicePortHi = portLo, portHi

	// Without a container runtime every tool runs on the host.
	if err := checkHostToolsFlag(declaredRuntime, cfg.Runtime, cfg.AllowHostTools); err != nil {
		fmt.Fprintf(os.Stderr, "%v\n", err)
		os.Exit(1)
	}

	// Parse Docker host path map from flag or environment variable.
	if dockerHostPathMapStr == "" {
		dockerHostPathMapStr = os.Getenv("DOCKER_HOST_PATH_MAP")
	}
	if dockerHostPathMapStr != "" {
		cfg.DockerHostPathMap = parsePathMap(dockerHostPathMapStr)
	}

	// Parse Docker volume from flag or environment variable.
	if dockerVolume == "" {
		dockerVolume = os.Getenv("DOCKER_VOLUME")
	}
	if dockerVolume != "" {
		cfg.DockerVolume = dockerVolume
	}

	// Parse input path map from flag or environment variable.
	if inputPathMapStr == "" {
		inputPathMapStr = os.Getenv("INPUT_PATH_MAP")
	}
	if inputPathMapStr != "" {
		cfg.InputPathMap = parsePathMap(inputPathMapStr)
	}

	// Wire pre-stage-dir, extra-bind, and dataset flags into config.
	cfg.PreStageDir = preStageDir
	cfg.ExtraBinds = extraBindPaths
	cfg.Datasets = datasetAliases

	// The key file must not be readable by tools: they run as the worker uid.
	if workerKeyFile != "" {
		workDir := cfg.WorkDir
		if workDir == "" {
			workDir = filepath.Join(os.TempDir(), "gowe-worker")
		}
		bound := []string{cfg.PreStageDir, cfg.ImageDir, workDir}
		bound = append(bound, cfg.ExtraBinds...)
		bound = append(bound, cfg.InputRoots...)
		for _, p := range cfg.Datasets {
			bound = append(bound, p)
		}
		if err := checkKeyFileNotBound(workerKeyFile, bound); err != nil {
			fmt.Fprintf(os.Stderr, "%v\n", err)
			os.Exit(1)
		}
	}

	// Wire build version.
	cfg.Version = Version

	// Wire secrets: merge --secret flags with --secret-file.
	secrets := make(map[string]string)
	if secretFile != "" {
		loaded, err := hostres.ParseEnvFile(secretFile)
		if err != nil {
			fmt.Fprintf(os.Stderr, "load secret file: %v\n", err)
			os.Exit(1)
		}
		for k, v := range loaded {
			secrets[k] = v
		}
	}
	for k, v := range secretVars {
		secrets[k] = v // CLI flags override file entries
	}
	if len(secrets) > 0 {
		cfg.Secrets = secrets
		// Log secret names only, never values.
		names := make([]string, 0, len(secrets))
		for k := range secrets {
			names = append(names, k)
		}
		logger.Info("loaded secrets", "names", names)
	}

	// Wire env vars: merge --env flags with --env-file.
	envMap := make(map[string]string)
	if envFile != "" {
		loaded, err := hostres.ParseEnvFile(envFile) // same format: NAME=value
		if err != nil {
			fmt.Fprintf(os.Stderr, "load env file: %v\n", err)
			os.Exit(1)
		}
		for k, v := range loaded {
			envMap[k] = v
		}
	}
	for k, v := range envVars {
		envMap[k] = v
	}
	if _, ok := envMap[workerKeyEnv]; ok {
		fmt.Fprintf(os.Stderr, "%s must not be set via --env/--env-file: it would be injected into every tool\n", workerKeyEnv)
		os.Exit(1)
	}
	if err := checkNoShockToken(shockTokenOnArgv, os.Getenv, envMap, secrets); err != nil {
		fmt.Fprintf(os.Stderr, "%v\n", err)
		os.Exit(1)
	}
	if len(envMap) > 0 {
		cfg.EnvVars = envMap
		// Names only: values may still be sensitive.
		names := make([]string, 0, len(envMap))
		for k := range envMap {
			names = append(names, k)
		}
		logger.Info("loaded env vars", "names", names)
	}

	// Default worker name to hostname.
	if cfg.Name == "" {
		h, err := os.Hostname()
		if err != nil {
			cfg.Name = "worker"
		} else {
			cfg.Name = h
		}
	}

	// Resolve hostname for registration.
	cfg.Hostname, _ = os.Hostname()

	// Build stager config.
	cfg.Stager = worker.DefaultStagerConfig()
	cfg.Stager.StageOutMode = cfg.StageOut
	cfg.Stager.StageMode = parseStageMode(stageMode)
	cfg.Stager.TLS.CACertPath = caCert
	cfg.Stager.TLS.InsecureSkipVerify = insecure
	cfg.Stager.HTTP.Timeout = httpTimeout
	cfg.Stager.HTTP.MaxRetries = httpRetries
	cfg.Stager.HTTP.RetryDelay = httpRetryDelay
	cfg.Stager.HTTP.UploadMethod = httpUploadMethod
	cfg.Stager.HTTP.UploadPath = httpUploadURL
	stagingTokenHosts, err := parseStagingTokenHTTPHosts(stagingTokenHostArgs)
	if err == nil {
		err = checkStagingTokenInsecure(stagingTokenHosts, insecure)
	}
	if err != nil {
		fmt.Fprintf(os.Stderr, "%v\n", err)
		os.Exit(1)
	}
	for _, h := range stagingTokenHosts {
		if stagingTokenHostIsLoopback(h) {
			logger.Warn("--staging-token-http-hosts lists a loopback address: plain http to a loopback port has no server authentication, any local process that binds the port receives the staging token", "host", h)
		}
	}
	cfg.Stager.HTTP.StagingTokenHosts = stagingTokenHosts
	logger.Info("staging token http hosts", "hosts", stagingTokenHosts)
	cfg.Stager.HTTP.DenyPrivate = stageInDenyPrivate
	logger.Info("http(s) staging network rule", "deny_link_local_and_metadata", true, "deny_private", stageInDenyPrivate)

	// Load credentials from file if specified.
	if httpCredentials != "" {
		creds, err := worker.LoadCredentialsFile(httpCredentials)
		if err != nil {
			fmt.Fprintf(os.Stderr, "load credentials: %v\n", err)
			os.Exit(1)
		}
		cfg.Stager.HTTP.Credentials = creds
		logger.Info("loaded HTTP credentials", "hosts", len(creds))
	}

	// S3 configuration.
	if s3AccessKey == "" {
		s3AccessKey = os.Getenv("AWS_ACCESS_KEY_ID")
	}
	if s3SecretKey == "" {
		s3SecretKey = os.Getenv("AWS_SECRET_ACCESS_KEY")
	}
	cfg.Stager.S3.Endpoint = s3Endpoint
	cfg.Stager.S3.Region = s3Region
	cfg.Stager.S3.AccessKeyID = s3AccessKey
	cfg.Stager.S3.SecretAccessKey = s3SecretKey
	cfg.Stager.S3.DefaultBucket = s3Bucket
	cfg.Stager.S3.UsePathStyle = s3PathStyle
	cfg.Stager.S3.DisableSSL = s3DisableSSL

	// Workspace stager configuration.
	cfg.WorkspaceStager = workspaceStager
	cfg.WorkspaceURL = workspaceURL

	// Shock configuration: the allowed hosts only, never a credential
	// (worker.New refuses --stage-out shock://, --shock-use-http with a
	// non-loopback host and --http-credentials entries for a Shock host).
	shockHosts, err := parseShockHosts(shockHostArgs)
	if err == nil {
		err = checkShockInsecure(shockHosts, insecure, shockUseHTTP)
	}
	if err != nil {
		fmt.Fprintf(os.Stderr, "%v\n", err)
		os.Exit(1)
	}
	for _, h := range shockLoopbackHTTPHosts(shockHosts, shockUseHTTP) {
		logger.Warn(shockLoopbackHTTPWarning, "host", h)
	}
	cfg.Stager.Shock.Hosts = shockHosts
	cfg.Stager.Shock.UseHTTP = shockUseHTTP
	if len(shockHosts) > 0 {
		logger.Info("shock hosts", "hosts", shockHosts)
	}

	// Shared filesystem configuration.
	cfg.Stager.Shared.Enabled = sharedEnabled
	if sharedPathMapStr != "" {
		cfg.Stager.Shared.PathMap = parsePathMap(sharedPathMapStr)
	}
	cfg.Stager.Shared.StageOutDir = sharedStageOutDir

	w, err := worker.New(cfg, logger)
	if err != nil {
		fmt.Fprintf(os.Stderr, "init worker: %v\n", err)
		os.Exit(1)
	}

	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()
	// After the first signal restore the default handling, so a second
	// signal ends the process instead of waiting out the shutdown. In service
	// mode the second signal is caught instead (registered before the first
	// handler is dropped, so no signal falls through to the default action
	// in between): the services' process groups are SIGKILLed before the
	// process exits, so none is left running with nothing watching it; with
	// --keep-services, services left running for the next start are not
	// (worker.KillServices).
	go func() {
		<-ctx.Done()
		if !cfg.ServiceMode {
			stop()
			return
		}
		second := make(chan os.Signal, 1)
		signal.Notify(second, os.Interrupt, syscall.SIGTERM)
		stop()
		sig := <-second
		n := w.KillServices()
		logger.Warn("second signal: killed the running services' process groups; exiting without reporting them", "signal", sig.String(), "services", n)
		os.Exit(1)
	}()

	logger.Info("starting worker",
		"server", cfg.ServerURL,
		"runtime", cfg.Runtime,
		"workdir", cfg.WorkDir,
		"poll", cfg.Poll,
		"gpu", cfg.GPU.Enabled,
		"gpu_id", cfg.GPU.DeviceID,
		"max_cpus", cfg.Resources.MaxCPUs,
		"max_mem_mb", cfg.Resources.MaxMemMB,
		"concurrency", cfg.Concurrency,
		"image_dir", cfg.ImageDir,
		"kept_task_dir_ttl", cfg.KeptTaskDirTTL,
		"service_mode", cfg.ServiceMode,
		"keep_services", cfg.KeepServices,
		"gpu_share", cfg.GPUShare,
		"allow_host_tools", cfg.AllowHostTools,
	)

	// Non-zero also when a newer process of this worker took up its row
	// (--keep-services): this one stopped without deregistering; and when a
	// --keep-services start leaves its kept services alone and stops (the
	// server did not take its row up while they run, or could not be asked
	// which services it holds).
	if err := w.Run(ctx, cfg); err != nil {
		fmt.Fprintf(os.Stderr, "worker error: %v\n", err)
		os.Exit(1)
	}

	logger.Info("worker stopped")
}

// onPath reports whether the executable name is found on PATH.
func onPath(name string) bool {
	_, err := exec.LookPath(name)
	return err == nil
}

// parsePathMap parses a path mapping string in the format "src1=dst1:src2=dst2".
func parsePathMap(s string) map[string]string {
	result := make(map[string]string)
	if s == "" {
		return result
	}
	for _, pair := range strings.Split(s, ":") {
		parts := strings.SplitN(pair, "=", 2)
		if len(parts) == 2 {
			result[parts[0]] = parts[1]
		}
	}
	return result
}

// checkHostToolsFlag refuses a worker without a container runtime (after
// validateInstalledRuntimes: --runtime none, or no declared runtime
// installed) unless --allow-host-tools is set: it could run every tool only
// directly on the host. A "none" next to a container runtime changes
// nothing: tools with a DockerRequirement run in that runtime and tools
// without one need --allow-host-tools in any case.
func checkHostToolsFlag(declared, installed string, allow bool) error {
	if allow || model.HasContainerRuntime(model.ContainerRuntime(installed)) {
		return nil
	}
	return fmt.Errorf("--runtime %s leaves no container runtime (installed: %s): every tool would run directly on this host as the worker's user; "+
		"use --runtime apptainer or docker, or start with --allow-host-tools (trusted single-tenant groups only)", declared, installed)
}

// validateInstalledRuntimes checks that each declared runtime binary actually
// exists on the system. Runtimes that aren't found are dropped with a warning.
// Returns "none" if no declared runtimes are available.
func validateInstalledRuntimes(declared string, logger *slog.Logger) string {
	var valid []string
	for _, rt := range strings.Split(declared, ",") {
		rt = strings.TrimSpace(rt)
		switch rt {
		case "docker", "apptainer":
			if _, err := exec.LookPath(rt); err != nil {
				// Also check for "singularity" as apptainer alias.
				if rt == "apptainer" {
					if _, err2 := exec.LookPath("singularity"); err2 == nil {
						valid = append(valid, rt)
						continue
					}
				}
				logger.Warn("declared runtime not found, skipping", "runtime", rt)
				continue
			}
			valid = append(valid, rt)
		case "none":
			valid = append(valid, rt)
		}
	}
	if len(valid) == 0 {
		return "none"
	}
	return strings.Join(valid, ",")
}

// rawListFlag is a repeatable flag whose values are also split on commas,
// like hostres.StringSliceFlag, but keeps every entry as given (no trimming,
// empty entries kept) so that parseStagingTokenHTTPHosts can refuse them.
type rawListFlag struct {
	values *[]string
}

func (f *rawListFlag) String() string {
	if f == nil || f.values == nil {
		return ""
	}
	return strings.Join(*f.values, ",")
}

func (f *rawListFlag) Set(val string) error {
	*f.values = append(*f.values, strings.Split(val, ",")...)
	return nil
}

// parseStagingTokenHTTPHosts checks the --staging-token-http-hosts entries
// and returns them lower-cased (they are ASCII once checked). Each entry is
// "host" or "host:port" (an IPv6 address in brackets), as it appears in a
// URL's host; see checkStagingTokenHTTPHost.
func parseStagingTokenHTTPHosts(entries []string) ([]string, error) {
	hosts := make([]string, 0, len(entries))
	for _, e := range entries {
		if err := checkStagingTokenHTTPHost(e); err != nil {
			return nil, fmt.Errorf("--staging-token-http-hosts: %w", err)
		}
		hosts = append(hosts, strings.ToLower(e))
	}
	return hosts, nil
}

// checkStagingTokenHTTPHost checks one --staging-token-http-hosts entry: a
// host name or IPv4 address of ASCII letters, digits, '.' and '-' (no empty
// label, not starting or ending with '.' or '-'), or an IPv6 address in
// brackets, either optionally followed by ":port" (1-65535, no leading
// zeros). Anything else, non-ASCII names included (give their xn-- form), is
// refused.
func checkStagingTokenHTTPHost(e string) error {
	switch {
	case e == "":
		return errors.New("empty entry")
	case strings.IndexFunc(e, unicode.IsSpace) >= 0:
		return fmt.Errorf("%q: must not contain whitespace", e)
	case strings.Contains(e, "://"):
		return fmt.Errorf("%q: give host or host:port, without a scheme", e)
	case strings.ContainsAny(e, "/@"):
		return fmt.Errorf("%q: must not contain '/' or '@' (give host or host:port)", e)
	case strings.Contains(e, "*"):
		return fmt.Errorf("%q: wildcards are not supported (exact host or host:port only)", e)
	}
	var port string
	hasPort := false
	if strings.HasPrefix(e, "[") {
		end := strings.IndexByte(e, ']')
		if end < 0 {
			return fmt.Errorf("%q: missing ']' after the IPv6 address", e)
		}
		addr := e[1:end]
		if !strings.Contains(addr, ":") || net.ParseIP(addr) == nil {
			return fmt.Errorf("%q: not an IPv6 address in brackets", e)
		}
		if rest := e[end+1:]; rest != "" {
			if !strings.HasPrefix(rest, ":") {
				return fmt.Errorf("%q: not [IPv6] or [IPv6]:port", e)
			}
			port, hasPort = rest[1:], true
		}
	} else {
		host := e
		if i := strings.LastIndexByte(e, ':'); i >= 0 {
			host, port, hasPort = e[:i], e[i+1:], true
			if strings.Contains(host, ":") {
				return fmt.Errorf("%q: not host or host:port (an IPv6 address goes in brackets)", e)
			}
		}
		if err := checkStagingTokenHostName(host); err != nil {
			return fmt.Errorf("%q: %v", e, err)
		}
	}
	if hasPort {
		if port == "" || len(port) > 5 || port[0] == '0' || strings.Trim(port, "0123456789") != "" {
			return fmt.Errorf("%q: port must be a number in 1-65535 without leading zeros", e)
		}
		if n, err := strconv.Atoi(port); err != nil || n < 1 || n > 65535 {
			return fmt.Errorf("%q: port must be a number in 1-65535 without leading zeros", e)
		}
	}
	return nil
}

// checkStagingTokenHostName checks the host part (not bracketed) of a
// --staging-token-http-hosts entry.
func checkStagingTokenHostName(h string) error {
	if h == "" {
		return errors.New("missing host")
	}
	for i := 0; i < len(h); i++ {
		c := h[i]
		if !('a' <= c && c <= 'z' || 'A' <= c && c <= 'Z' || '0' <= c && c <= '9' || c == '.' || c == '-') {
			return errors.New("the host must be ASCII letters, digits, '.' and '-' only (a non-ASCII name in its xn-- form) or an IPv6 address in brackets")
		}
	}
	switch {
	case strings.HasPrefix(h, ".") || strings.HasSuffix(h, "."):
		return errors.New("the host must not start or end with '.'")
	case strings.HasPrefix(h, "-") || strings.HasSuffix(h, "-"):
		return errors.New("the host must not start or end with '-'")
	case strings.Contains(h, ".."):
		return errors.New("the host must not have an empty label ('..')")
	}
	return nil
}

// stagingTokenHostIsLoopback reports whether a checked
// --staging-token-http-hosts entry is a loopback IP address literal
// (127.0.0.0/8, ::1, IPv4-mapped 127.0.0.0/8), with or without a port. A
// name, even "localhost", is not.
func stagingTokenHostIsLoopback(e string) bool {
	var host string
	if h, _, err := net.SplitHostPort(e); err == nil {
		host = h
	} else {
		host = strings.TrimSuffix(strings.TrimPrefix(e, "["), "]")
	}
	ip := net.ParseIP(host)
	return ip != nil && ip.IsLoopback()
}

// checkStagingTokenInsecure refuses --insecure with a
// --staging-token-http-hosts entry that is not a loopback IP address: with
// TLS verification off, the stager never sends the token over https, so
// such an entry would only ever be a silent no-op.
func checkStagingTokenInsecure(hosts []string, insecure bool) error {
	if !insecure {
		return nil
	}
	for _, h := range hosts {
		if !stagingTokenHostIsLoopback(h) {
			return fmt.Errorf("--insecure cannot be combined with --staging-token-http-hosts entry %q: with TLS verification off the staging token is never sent over https; drop --insecure, or list loopback IP addresses only", h)
		}
	}
	return nil
}

// parseStageMode parses a stage mode string.
func parseStageMode(s string) staging.StageMode {
	switch strings.ToLower(s) {
	case "symlink":
		return staging.StageModeSymlink
	case "reference", "ref":
		return staging.StageModeReference
	default:
		return staging.StageModeCopy
	}
}
