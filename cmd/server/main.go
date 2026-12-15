package main

import (
	"context"
	"crypto/tls"
	"errors"
	"flag"
	"fmt"
	"log/slog"
	"net/http"
	"net/url"
	"os"
	"os/signal"
	"path/filepath"
	"strings"
	"syscall"
	"time"

	"github.com/prometheus/client_golang/prometheus/promhttp"

	"github.com/me/gowe/internal/bvbrc"
	"github.com/me/gowe/internal/config"
	"github.com/me/gowe/internal/cwlexpr"
	"github.com/me/gowe/internal/cwltool"
	"github.com/me/gowe/internal/dbconfig"
	"github.com/me/gowe/internal/executor"
	"github.com/me/gowe/internal/groupacl"
	"github.com/me/gowe/internal/logging"
	"github.com/me/gowe/internal/metrics"
	"github.com/me/gowe/internal/scheduler"
	"github.com/me/gowe/internal/server"
	"github.com/me/gowe/internal/serverfs"
	"github.com/me/gowe/internal/store"
	"github.com/me/gowe/internal/tokencrypt"
	"github.com/me/gowe/internal/validate"
	"github.com/me/gowe/pkg/model"
	"github.com/me/gowe/pkg/staging"
)

// Version is the build version, stamped at release time via -ldflags "-X main.Version=...".
var Version = "dev"

func main() {
	cfg := config.DefaultServerConfig()

	flag.StringVar(&cfg.Addr, "addr", cfg.Addr, "Listen address")
	flag.StringVar(&cfg.LogLevel, "log-level", cfg.LogLevel, "Log level (debug, info, warn, error)")
	flag.StringVar(&cfg.LogFormat, "log-format", cfg.LogFormat, "Log format (text, json)")
	flag.StringVar(&cfg.DBPath, "db", cfg.DBPath, "SQLite database path (default ~/.gowe/gowe.db, :memory: for testing), or a postgres:// / postgresql:// URL without a password to use PostgreSQL (the password goes in database.password of the --config file; see docs/tools/server.md)")
	flag.StringVar(&cfg.DefaultExecutor, "default-executor", cfg.DefaultExecutor, "Default executor when no CWL hint is set: local, docker, worker (empty for auto)")
	forceExecutor := flag.String("force-executor", "", "Force all tasks to this executor, ignoring CWL hints (testing only)")
	imageDir := flag.String("image-dir", "", "Base directory for resolving relative .sif image paths in DockerRequirement")
	debug := flag.Bool("debug", false, "Shorthand for --log-level=debug")
	showVersion := flag.Bool("version", false, "Print the build version and exit")

	// TLS / secure-cookie options.
	flag.StringVar(&cfg.TLSCertFile, "tls-cert", cfg.TLSCertFile, "Path to PEM certificate; enables native HTTPS when set together with --tls-key")
	flag.StringVar(&cfg.TLSKeyFile, "tls-key", cfg.TLSKeyFile, "Path to PEM private key; enables native HTTPS when set together with --tls-cert")
	flag.BoolVar(&cfg.SecureCookies, "secure-cookies", cfg.SecureCookies, "Always set the Secure attribute on session cookies (implied by --tls-cert/--tls-key)")
	flag.BoolVar(&cfg.BehindProxy, "behind-proxy", cfg.BehindProxy, "Server sits behind a trusted TLS-terminating proxy: force Secure cookies and emit HSTS (enable only when the public leg is HTTPS)")
	flag.StringVar(&cfg.GrafanaURL, "grafana-url", cfg.GrafanaURL, "External Grafana URL, linked from the web UI nav (e.g. the GoWe Overview dashboard fed by --metrics-addr); empty hides the link")
	corsOrigins := flag.String("cors-origins", "", "Comma-separated list of exact browser origins allowed to call /api/v1 cross-origin (e.g. https://app.example.com); empty disables CORS entirely (default: no CORS headers, OPTIONS 405s as before). Prefer a same-origin reverse proxy that injects the token server-side over this flag for browser clients — see docs/PRODUCTION.md")
	basePath := flag.String("base-path", "", "Mount the web UI and API under this path prefix (e.g. /gowe) behind a path-preserving reverse proxy; also read from GOWE_BASE_PATH (flag wins). Must start with / and must not be exactly /; root paths keep working unchanged for workers/CLI/API clients")

	// Scheduler options
	schedulerPoll := flag.Duration("scheduler-poll", 2*time.Second, "Scheduler poll interval")
	expressionTimeout := flag.Duration("expression-timeout", cwlexpr.DefaultTimeLimit, "Wall-clock time limit for one CWL JavaScript expression evaluation (expressionLib included); an evaluation over it fails (0 = no limit)")
	workspaceStaging := flag.String("workspace-staging", "", "Workspace staging mode: 'server' (pre/post-stage ws:// on server) or empty (passthrough to workers)")
	wsStagingURL := flag.String("workspace-url", "", "BV-BRC Workspace service URL for server-side staging and the web UI workspace browser (default: production)")
	var referenceDirFlags listFlag
	flag.Var(&referenceDirFlags, "reference-dirs", "Read-only reference data directory every submitter's server-side file access may read (stat, secondaryFiles lookups, listings, loadContents), e.g. /local_databases; repeatable and comma-separated. Each must be an existing absolute directory, not a symbolic link, not /, and must not overlap the upload, download or server staging directories. Never served for download or delivered as an output. Empty (default): none")
	redeliverSourceDirs := flag.String("redeliver-source-dirs", "", "Comma-separated directories the admin re-delivery endpoint may read staged originals from (e.g. the shared stage-out dir); empty refuses local re-upload")
	preflightDeferral := flag.Int("preflight-deferral", 30, "Ticks to defer worker task dispatch when no capable worker exists (0=disable)")
	stuckTaskThreshold := flag.Int("stuck-task-threshold", 30, "Consecutive zero-progress ticks before QUEUED tasks are flagged as stuck (0=disable)")
	stuckTaskAction := flag.String("stuck-task-action", "warn", "Action for stuck tasks: 'warn' (log only) or 'fail' (also fail oldest task)")
	checkoutHoldAfter := flag.Duration("checkout-hold-after", 10*time.Minute, "After a queued task has waited this long for capacity on a worker that runs several tasks, that worker stops taking later tasks that need the same capacity (0 disables)")
	tokenInjectGroups := flag.String("token-inject-groups", "", "DEPRECATED, staging-only: comma-separated worker groups whose tasks receive the submitter's provider token as a staging credential. It no longer injects the token into any tool environment (that needs the tool to request it AND an administrator blessing); worker tasks now get the staging credential by need, so this flag is unnecessary")
	tokenBlessing := flag.String("token-blessing", "enforce", "Provider-token policy: 'enforce' (default) injects the token into a tool's environment only if the tool requests it AND an administrator blessed its exact content (gowe admin bless); 'dev' ALSO grants it to unblessed tools (loud: WARN on every grant, banner in the UI, warning on submissions, token_blessing=dev in /api/v1/health for authenticated callers) so development workflows run end to end")
	shockIntermediateExpiration := flag.String("shock-intermediate-expiration", "30D", "Expiration of the Shock nodes workers create for intermediate outputs (no workflow output can point at them) under a shock:// output_destination, in Shock's form: a number followed by M, H or D (e.g. 30D); empty: never expire. Final outputs never expire")
	devImageDir := flag.String("dev-image-dir", "", "Dev mode only: directory relative .sif images of unblessed token-requesting tools are resolved against to pin the image digest the worker verifies. Without it (or for non-.sif images) an unblessed grant is denied")

	// Metrics options
	metricsAddr := flag.String("metrics-addr", "", "Listen address for a second, unauthenticated HTTP server exposing only /metrics (Prometheus); empty disables metrics entirely. Bind to localhost or a private interface — this endpoint has no auth")
	metricsWorkflowLabel := flag.Bool("metrics-workflow-label", true, "Include the (unbounded, user-authored) workflow name as a Prometheus label; false maps every observation to workflow=\"_all\" instead")
	metricsLabelCap := flag.Int("metrics-label-cap", metrics.DefaultLabelCap, "Per-label distinct-value cap for the user-authored workflow/step Prometheus labels; values beyond the cap collapse into \"_other\"")

	// Authentication options
	allowAnonymous := flag.Bool("allow-anonymous", false, "Allow unauthenticated access as anonymous user")
	anonymousExecutors := flag.String("anonymous-executors", "local,docker,worker", "Comma-separated list of executors allowed for anonymous users")
	admins := flag.String("admins", "", "Comma-separated list of admin usernames (also: GOWE_ADMINS env)")
	configFile := flag.String("config", "", "Path to server config file (JSON: admins and the PostgreSQL database block url/password/schema; with a password the file must be mode 0600). The worker group access policy is stored in the database: gowe admin worker-groups")
	workerKeyFile := flag.String("worker-keys", "", "Path to worker keys JSON file")
	insecureSkipTokenVerify := flag.Bool("insecure-skip-token-verify", false, "Disable cryptographic verification of provider token signatures (testing/air-gapped only); identities are then trusted as claimed")
	allowUnverifiedMGRAST := flag.Bool("allow-unverified-mgrast", false, "Allow the X-MG-RAST-Token header path, which is never cryptographically verified, even when provider token verification is enabled")
	authDenylistFile := flag.String("auth-denylist", "", "Path to a file of denylisted users/tokens, one entry per line as 'user:<username>' or 'tokenid:<uuid>' ('#' comments allowed); empty disables the denylist")
	secretsRetentionFlag := flag.String("secrets-retention", "", "Default secrets_retention policy for a submission that doesn't specify one: keep, ttl:<duration>, on_success, or on_terminal (also: GOWE_SECRETS_RETENTION env, flag wins; default ttl:720h)")
	inputValidationFlag := flag.String("input-validation", "", "Input value/type validation mode: warn (default), enforce, or off (also: GOWE_INPUT_VALIDATION env, flag wins). Stamped into every task's RuntimeHints so workers follow the same policy")

	// Provider-token encryption at rest
	tokenKeyFile := flag.String("token-key-file", "", "Path to a file holding the token-encryption key (base64 or hex, 32 bytes); overrides GOWE_TOKEN_KEY")
	allowPlaintextTokens := flag.Bool("allow-plaintext-tokens", false, "Permit storing provider tokens in plaintext when no encryption key is set (migration/dev only)")

	// File upload proxy options
	uploadBackend := flag.String("upload-backend", "", "Enable file upload proxy with backend: shock, s3, local")
	uploadMaxSize := flag.Int64("upload-max-size", 1<<30, "Maximum upload size in bytes for the file proxy and web UI workspace uploads (default: 1GB)")

	// Shock upload options
	uploadShockHost := flag.String("upload-shock-host", "", "Shock server host for uploads (e.g., localhost:7445)")
	uploadShockHTTP := flag.Bool("upload-shock-http", false, "Use HTTP instead of HTTPS for Shock uploads")
	uploadShockToken := flag.String("upload-shock-token", "", "DEPRECATED, refused in the next release: Shock authentication token for uploads on the command line (readable by every local process); use --upload-shock-token-file")
	uploadShockTokenFile := flag.String("upload-shock-token-file", "", "File holding the Shock authentication token for uploads (regular file, mode 0600 or stricter)")

	// S3 upload options
	uploadS3Endpoint := flag.String("upload-s3-endpoint", "", "S3 endpoint for uploads (empty = AWS)")
	uploadS3Region := flag.String("upload-s3-region", "us-east-1", "S3 region for uploads")
	uploadS3Bucket := flag.String("upload-s3-bucket", "", "S3 bucket for uploads")
	uploadS3Prefix := flag.String("upload-s3-prefix", "uploads/", "S3 key prefix for uploads")
	uploadS3AccessKey := flag.String("upload-s3-access-key", "", "S3 access key (or AWS_ACCESS_KEY_ID env)")
	uploadS3SecretKey := flag.String("upload-s3-secret-key", "", "DEPRECATED, refused in the next release: S3 secret key on the command line (readable by every local process); use --upload-s3-secret-key-file (or AWS_SECRET_ACCESS_KEY env)")
	uploadS3SecretKeyFile := flag.String("upload-s3-secret-key-file", "", "File holding the S3 secret key for uploads (regular file, mode 0600 or stricter); wins over AWS_SECRET_ACCESS_KEY")
	uploadS3PathStyle := flag.Bool("upload-s3-path-style", false, "Use path-style S3 addressing")
	uploadS3DisableSSL := flag.Bool("upload-s3-disable-ssl", false, "Disable SSL for S3 uploads")

	// Local upload options
	uploadLocalDir := flag.String("upload-local-dir", "", "Local directory for file uploads")

	// Download options
	uploadDownloadDirs := flag.String("upload-download-dirs", "", "Comma-separated list of directories allowed for file download")

	flag.Parse()
	argvSet := map[string]bool{}
	flag.Visit(func(f *flag.Flag) { argvSet[f.Name] = true })

	if *showVersion {
		fmt.Println("gowe-server " + Version)
		os.Exit(0)
	}
	cfg.Version = Version

	if *debug {
		cfg.LogLevel = "debug"
	}

	logger := logging.NewLogger(logging.ParseLevel(cfg.LogLevel), cfg.LogFormat)
	cwlexpr.SetTimeLimit(*expressionTimeout)
	if *expressionTimeout <= 0 {
		logger.Warn("CWL expression time limit disabled (--expression-timeout): an endless expression blocks the scheduler")
	}

	// Validate TLS flags: cert and key must be provided together.
	if (cfg.TLSCertFile == "") != (cfg.TLSKeyFile == "") {
		fmt.Fprintln(os.Stderr, "both --tls-cert and --tls-key must be provided to enable native HTTPS")
		os.Exit(1)
	}
	if cfg.TLSEnabled() {
		// Native TLS implies Secure cookies.
		cfg.SecureCookies = true
	} else if cfg.BehindProxy {
		// A TLS-terminating proxy means the browser leg is always HTTPS even
		// though this server sees plain HTTP. Force Secure cookies so a missing
		// or non-standard X-Forwarded-Proto header can't silently downgrade the
		// session cookie to non-Secure and leak it on a plaintext hop (GH #136).
		cfg.SecureCookies = true
	} else if cfg.SecureCookies {
		// Forcing Secure cookies on a plaintext deployment (no TLS, no proxy)
		// means browsers will refuse to send the cookie over plain HTTP,
		// breaking sessions. Warn so misconfiguration is visible.
		logger.Warn("--secure-cookies is set without native TLS or --behind-proxy; session cookies will not be sent over plain HTTP")
	}

	// --base-path (or GOWE_BASE_PATH) mounts the web UI/API under a path
	// prefix behind a path-preserving reverse proxy. Empty (the default)
	// preserves today's root-mounted behavior exactly.
	rawBasePath := *basePath
	if rawBasePath == "" {
		rawBasePath = os.Getenv("GOWE_BASE_PATH")
	}
	normalizedBasePath, err := normalizeBasePath(rawBasePath)
	if err != nil {
		fmt.Fprintf(os.Stderr, "--base-path: %v\n", err)
		os.Exit(1)
	}
	if normalizedBasePath != "" {
		logger.Info("web UI/API mounted under base path", "base_path", normalizedBasePath)
	}

	// CORS is opt-in: a token-issuing API must not become browser-reachable
	// by accident. Empty (the default) leaves /api/v1 exactly as it always
	// behaved. When set, only the listed exact origins get CORS headers.
	if *corsOrigins != "" {
		var origins []string
		for _, o := range strings.Split(*corsOrigins, ",") {
			if o = strings.TrimSpace(o); o != "" {
				origins = append(origins, o)
			}
		}
		cfg.CORSOrigins = origins
		if len(origins) > 0 {
			logger.Info("CORS enabled for /api/v1", "origins", origins)
		}
	}

	// Select the database: SQLite (--db path) or PostgreSQL (postgres:// URL
	// in --db or database.url in --config; password only from --config).
	// This also refuses a --config file with a top-level key other than
	// admins and database (worker_groups included: it lives in the database).
	dbSel, err := dbconfig.Select(cfg.DBPath, *configFile, os.Getenv)
	if err != nil {
		fmt.Fprintf(os.Stderr, "database configuration: %v\n", err)
		os.Exit(1)
	}
	var dbPath string
	if dbSel.Backend == dbconfig.BackendSQLite {
		if dbSel.UnusedURL {
			logger.Warn("database.url in the --config file is ignored: --db selects SQLite", "config", *configFile)
		}
		if dbSel.UnusedPassword {
			logger.Warn("database.password in the --config file is unused: the server uses SQLite", "config", *configFile)
		}
		dbPath, err = dbconfig.ResolveSQLitePath(dbSel.SQLitePath)
		if err != nil {
			fmt.Fprintln(os.Stderr, err)
			os.Exit(1)
		}
	}

	// Open store and run migrations.
	st, err := dbconfig.Open(context.Background(), dbSel, dbPath, logger)
	if err != nil {
		fmt.Fprintf(os.Stderr, "open database: %v\n", err)
		os.Exit(1)
	}
	defer st.Close()

	if err := st.Migrate(context.Background()); err != nil {
		fmt.Fprintf(os.Stderr, "migrate database: %v\n", err)
		os.Exit(1)
	}
	if dbSel.Backend == dbconfig.BackendPostgres {
		// The store logged host, port, database and schema; never the URL.
		logger.Info("database ready", "backend", dbconfig.BackendPostgres)
	} else {
		logger.Info("database ready", "path", dbPath, "backend", dbconfig.BackendSQLite)
	}

	if *checkoutHoldAfter < 0 {
		fmt.Fprintln(os.Stderr, "--checkout-hold-after must not be negative (0 disables)")
		os.Exit(1)
	}
	st.SetCheckoutHoldAfter(*checkoutHoldAfter)

	// Configure provider-token encryption at rest. A configured key encrypts the
	// submitter's token in submissions.user_token, a service identity's storage
	// credential in submissions.storage_token and any bearer or storage
	// credential in tasks.runtime_hints, and a web UI session's token in
	// sessions.token. With no key, delegated submissions (those carrying a
	// provider token or a storage token) and web UI logins are refused unless
	// --allow-plaintext-tokens is set.
	tokenCipher, err := loadTokenCipher(*tokenKeyFile)
	if err != nil {
		fmt.Fprintf(os.Stderr, "token encryption key: %v\n", err)
		os.Exit(1)
	}
	switch {
	case tokenCipher != nil:
		st.ConfigureTokenEncryption(tokenCipher, true)
		if nSub, nTask, rerr := st.ReencryptPlaintextTokens(context.Background()); rerr != nil {
			logger.Warn("re-encrypting existing plaintext tokens", "error", rerr)
		} else if nSub > 0 || nTask > 0 {
			logger.Info("upgraded existing plaintext tokens to encrypted", "submissions", nSub, "tasks", nTask)
		}
		logger.Info("provider-token encryption at rest enabled")
	case *allowPlaintextTokens:
		st.ConfigureTokenEncryption(nil, false)
		logger.Warn("provider tokens will be stored in PLAINTEXT (--allow-plaintext-tokens); set GOWE_TOKEN_KEY to encrypt at rest")
	default:
		// Fail closed: no key, no explicit opt-in.
		st.ConfigureTokenEncryption(nil, true)
		logger.Warn("no token-encryption key configured; delegated submissions carrying a provider token and web UI logins will be refused — set GOWE_TOKEN_KEY (or pass --allow-plaintext-tokens to allow plaintext)")
	}

	// F11 sweep: clear delegated credentials and delivered secrets left on
	// terminal task rows by earlier versions. Runs on the raw stored JSON (no
	// decryption, so rows encrypted under an old key are cleared too), after
	// the plaintext re-encryption pass above; idempotent, log-and-continue.
	if n, serr := st.ScrubTerminalTaskCredentialsRaw(context.Background()); serr != nil {
		logger.Error("scrubbing credentials from terminal task rows failed (continuing)", "error", serr)
	} else if n > 0 {
		logger.Info("cleared stale credentials from terminal task rows", "rows", n)
	}

	if n, serr := st.ClearUnblessedInjectRaw(context.Background()); serr != nil {
		logger.Error("clearing unblessed token requests from queued tasks failed (continuing)", "error", serr)
	} else if n > 0 {
		logger.Warn("pre-upgrade tasks had their unblessed token request cleared; they run without the token", "tasks", n)
	}

	// Create executor registry and register executors.
	reg := executor.NewRegistry(logger)
	localExec := executor.NewLocalExecutor("", logger)
	if *imageDir != "" {
		localExec.SetImageDir(*imageDir)
	}
	reg.Register(localExec)
	// Detect container runtime and register the appropriate executor.
	containerRuntime := cwltool.DetectContainerRuntime()
	switch containerRuntime {
	case "docker":
		reg.Register(executor.NewDockerExecutor("", logger))
		logger.Info("container executor registered", "runtime", "docker")
	case "apptainer":
		apptainerExec := executor.NewApptainerExecutor("", logger)
		if *imageDir != "" {
			apptainerExec.SetImageDir(*imageDir)
		}
		reg.Register(apptainerExec)
		logger.Info("container executor registered", "runtime", "apptainer")
	default:
		logger.Info("no container runtime detected (docker, apptainer); container executor not registered")
	}
	reg.Register(executor.NewWorkerExecutor(st, logger))

	// Prometheus metrics registry. Constructing it unconditionally (nil only
	// when --metrics-addr is left empty) keeps every instrumentation call
	// site in server/scheduler guard-free — a nil *metrics.Registry no-ops
	// every method — while the actual HTTP listener stays opt-in.
	var metricsReg *metrics.Registry
	if *metricsAddr != "" {
		metricsReg = metrics.NewRegistry(metrics.Config{
			LabelCap:             *metricsLabelCap,
			DisableWorkflowLabel: !*metricsWorkflowLabel,
		})
	}

	// Register BVBRCExecutor and create RPC callers if a token is available.
	serverOpts := []server.Option{
		server.WithExecutorRegistry(reg),
		// The web UI browses and uploads to the Workspace as the logged-in
		// user (session token), never as the server's service account.
		server.WithWorkspaceURL(*wsStagingURL),
		server.WithUIUploadMaxSize(*uploadMaxSize),
		server.WithMetrics(metricsReg),
		server.WithBasePath(normalizedBasePath),
	}

	// Configure admin role assignment.
	adminConfig := server.NewAdminConfig(st, "GOWE_ADMINS", *configFile)
	if *admins != "" {
		var cliAdmins []string
		for _, u := range strings.Split(*admins, ",") {
			u = strings.TrimSpace(u)
			if u != "" {
				cliAdmins = append(cliAdmins, u)
			}
		}
		adminConfig.WithCLIAdmins(cliAdmins)
	}
	serverOpts = append(serverOpts, server.WithAdminConfig(adminConfig))
	if len(adminConfig.CLIAdmins()) > 0 {
		logger.Info("admin users from flag", "admins", adminConfig.CLIAdmins())
	}
	if len(adminConfig.EnvAdmins()) > 0 {
		logger.Info("admin users from env", "admins", adminConfig.EnvAdmins())
	}
	if len(adminConfig.FileAdmins()) > 0 {
		logger.Info("admin users from config", "admins", adminConfig.FileAdmins())
	}

	// Worker-group access policy (#261), stored in the database. The same
	// handle (with the same admin lookup) is enforced by the submission
	// handlers (early 403), the UI and the scheduler (at dispatch and
	// re-queue); the admin API reloads it in place after every change. A
	// stored rule that cannot be loaded stops the server (fail closed).
	groupPolicy := groupacl.New().WithAdmins(adminConfig.IsAdmin)
	groupPolicy.SetLogger(logger)
	if err := groupPolicy.Reload(context.Background(), st); err != nil {
		logger.Error("cannot load the worker group policy from the database; refusing to start", "error", err)
		os.Exit(1)
	}
	serverOpts = append(serverOpts, server.WithGroupPolicy(groupPolicy))
	logGroupPolicy(logger, groupPolicy, *insecureSkipTokenVerify, *allowUnverifiedMGRAST)
	// User rows in the reserved service realm not made by a service token
	// (e.g. claimed before the realm was reserved): one WARN, never fatal.
	server.WarnServiceRealmUsers(context.Background(), st, logger)

	// Listing bvbrc in --anonymous-executors has no effect any more: the
	// BV-BRC executor needs the submitter's token, so anonymous submissions
	// that use it are refused (403). Say so once.
	for _, exec := range strings.Split(*anonymousExecutors, ",") {
		if strings.EqualFold(strings.TrimSpace(exec), string(model.ExecutorTypeBVBRC)) {
			logger.Warn("--anonymous-executors lists bvbrc: anonymous submissions cannot use the BV-BRC executor (it needs the submitter's token); remove it from the list",
				"anonymous_executors", *anonymousExecutors)
			break
		}
	}

	// Configure anonymous access.
	if *allowAnonymous {
		var allowedExecutors []model.ExecutorType
		for _, exec := range strings.Split(*anonymousExecutors, ",") {
			exec = strings.TrimSpace(exec)
			if exec != "" {
				allowedExecutors = append(allowedExecutors, model.ExecutorType(exec))
			}
		}
		anonConfig := &server.AnonymousConfig{
			Enabled:          true,
			AllowedExecutors: allowedExecutors,
		}
		serverOpts = append(serverOpts, server.WithAnonymousConfig(anonConfig))
		logger.Info("anonymous access enabled", "allowed_executors", allowedExecutors)
	}

	// Default secrets_retention policy (#260): applied to any submission
	// whose create request leaves secrets_retention empty. --secrets-retention
	// wins over GOWE_SECRETS_RETENTION; an empty value from both defaults to
	// "ttl:720h" (30 days after the submission reaches a terminal state).
	secretsRetentionRaw := *secretsRetentionFlag
	if secretsRetentionRaw == "" {
		secretsRetentionRaw = os.Getenv("GOWE_SECRETS_RETENTION")
	}
	if secretsRetentionRaw == "" {
		secretsRetentionRaw = "ttl:720h"
	}
	secretsRetentionPolicy, err := model.ParseSecretsRetention(secretsRetentionRaw)
	if err != nil {
		fmt.Fprintf(os.Stderr, "--secrets-retention: %v\n", err)
		os.Exit(1)
	}
	serverOpts = append(serverOpts, server.WithSecretsRetention(secretsRetentionPolicy))
	logger.Info("default secrets retention", "policy", secretsRetentionPolicy.String())

	// Input validation mode (#273): --input-validation wins over
	// GOWE_INPUT_VALIDATION; empty from both means warn (validate.ParseMode).
	// Stamped into every task's RuntimeHints by the scheduler so a worker
	// follows the same policy without its own flag.
	inputValidationRaw := *inputValidationFlag
	if inputValidationRaw == "" {
		inputValidationRaw = os.Getenv("GOWE_INPUT_VALIDATION")
	}
	inputValidationMode, err := validate.ParseMode(inputValidationRaw)
	if err != nil {
		fmt.Fprintf(os.Stderr, "--input-validation: %v\n", err)
		os.Exit(1)
	}
	serverOpts = append(serverOpts, server.WithInputValidation(inputValidationMode))
	logger.Info("input validation mode", "mode", inputValidationMode)

	// Configure provider token signature verification. On by default:
	// inbound BV-BRC tokens are cryptographically verified against a
	// hard-pinned set of issuer keys before any identity is trusted.
	if *insecureSkipTokenVerify {
		logger.Warn("provider token signature verification is DISABLED (--insecure-skip-token-verify); identities are trusted as claimed")
	} else {
		verifier := bvbrc.NewVerifier(bvbrc.WithLogger(logger))
		serverOpts = append(serverOpts, server.WithTokenVerifier(verifier))
	}
	if *allowUnverifiedMGRAST {
		serverOpts = append(serverOpts, server.WithAllowUnverifiedMGRAST(true))
		logger.Warn("X-MG-RAST-Token authentication is unverified and enabled (--allow-unverified-mgrast)")
	}

	// Configure the local auth denylist.
	if *authDenylistFile != "" {
		denyUsers, denyTokenIDs, err := server.LoadAuthDenylistFile(*authDenylistFile)
		if err != nil {
			// Fail closed: a configured denylist we cannot load must not be
			// silently skipped.
			fmt.Fprintf(os.Stderr, "auth denylist configuration: %v\n", err)
			os.Exit(1)
		}
		serverOpts = append(serverOpts, server.WithAuthDenylist(denyUsers, denyTokenIDs))
		logger.Info("auth denylist loaded", "users", len(denyUsers), "tokenids", len(denyTokenIDs))
	}

	// Configure worker key authentication.
	workerKeyConfig, err := server.LoadWorkerKeyConfig(*workerKeyFile)
	if err != nil {
		// Fail closed: a configured key source we cannot load would otherwise
		// silently leave worker auth open. Refuse to start instead.
		fmt.Fprintf(os.Stderr, "worker key configuration: %v\n", err)
		os.Exit(1)
	}
	// Databases holding worker keys from before worker_auth.required existed
	// get the setting now, so worker auth stays on as before. Fail closed: a
	// database whose keys cannot be counted, or whose setting cannot be
	// written, could otherwise run with worker auth off.
	if set, err := server.EnsureWorkerAuthRequired(context.Background(), st); err != nil {
		logger.Error("cannot check the worker authentication setting; refusing to start", "error", err)
		os.Exit(1)
	} else if set {
		logger.Info("worker keys exist in the database: worker authentication is now required (server setting " + store.WorkerAuthRequiredKey + ")")
	}
	if workerKeyConfig.IsEnabled() {
		serverOpts = append(serverOpts, server.WithWorkerKeyConfig(workerKeyConfig))
		logger.Info("worker key authentication enabled", "keys", len(workerKeyConfig.Keys))
	} else if workerAPIIsKeyless(context.Background(), st, workerKeyConfig) {
		logger.Warn("worker API (/api/v1/workers) is running WITHOUT authentication: any client can register workers and receive task checkouts; set --worker-keys to require a worker key")
	}

	// Allowed download directories (also checked against --reference-dirs
	// below).
	downloadDirs := parseDownloadDirs(*uploadDownloadDirs, *uploadLocalDir)

	// Upload proxy secrets: the file forms, or the deprecated argv forms
	// (still accepted for this release, with a WARN).
	shockTokenFlag := secretFlag{argvFlag: "upload-shock-token", fileFlag: "upload-shock-token-file"}
	shockToken, deprecated, err := shockTokenFlag.resolve(argvSet[shockTokenFlag.argvFlag], *uploadShockToken, *uploadShockTokenFile)
	if err != nil {
		fmt.Fprintln(os.Stderr, err)
		os.Exit(2)
	}
	if deprecated {
		logger.Warn(shockTokenFlag.argvDeprecation())
	}
	s3SecretFlag := secretFlag{argvFlag: "upload-s3-secret-key", fileFlag: "upload-s3-secret-key-file"}
	s3SecretKey, deprecated, err := s3SecretFlag.resolve(argvSet[s3SecretFlag.argvFlag], *uploadS3SecretKey, *uploadS3SecretKeyFile)
	if err != nil {
		fmt.Fprintln(os.Stderr, err)
		os.Exit(2)
	}
	if deprecated {
		logger.Warn(s3SecretFlag.argvDeprecation())
	}

	// Configure file upload proxy.
	if *uploadBackend != "" {
		// Resolve S3 credentials from env if not provided
		s3AccessKey := *uploadS3AccessKey
		if s3AccessKey == "" {
			s3AccessKey = os.Getenv("AWS_ACCESS_KEY_ID")
		}
		if s3SecretKey == "" {
			s3SecretKey = os.Getenv("AWS_SECRET_ACCESS_KEY")
		}

		uploadCfg := &server.FileUploadConfig{
			Enabled:             true,
			Backend:             *uploadBackend,
			MaxSize:             *uploadMaxSize,
			AllowedDownloadDirs: downloadDirs,
			Shock: server.ShockUploadConfig{
				Host:    *uploadShockHost,
				UseHTTP: *uploadShockHTTP,
				Token:   shockToken,
			},
			S3: server.S3UploadConfig{
				Endpoint:        *uploadS3Endpoint,
				Region:          *uploadS3Region,
				Bucket:          *uploadS3Bucket,
				Prefix:          *uploadS3Prefix,
				AccessKeyID:     s3AccessKey,
				SecretAccessKey: s3SecretKey,
				UsePathStyle:    *uploadS3PathStyle,
				DisableSSL:      *uploadS3DisableSSL,
			},
			Local: server.LocalUploadConfig{
				Dir: *uploadLocalDir,
			},
		}
		if *uploadBackend == "local" && *uploadLocalDir != "" {
			if err := server.PrepareLocalUploadDir(*uploadLocalDir); err != nil {
				fmt.Fprintf(os.Stderr, "--upload-local-dir: %v\n", err)
				os.Exit(1)
			}
		}
		serverOpts = append(serverOpts, server.WithFileUploadConfig(uploadCfg))
		logger.Info("file upload proxy enabled", "backend", *uploadBackend)
	}

	// Set up BV-BRC callers.
	var defaultBVBRCCaller bvbrc.RPCCaller
	if tok, err := bvbrc.ResolveToken(); err == nil {
		tokenInfo := bvbrc.ParseToken(tok)
		if tokenInfo.IsExpired() {
			logger.Warn("BV-BRC token expired; server token not available")
		} else {
			// AppService caller for /apps listing (read-only, service account).
			bvbrcCfg := bvbrc.DefaultClientConfig()
			bvbrcCfg.Token = tok
			defaultBVBRCCaller = bvbrc.NewHTTPRPCCaller(bvbrcCfg, logger)
			serverOpts = append(serverOpts, server.WithBVBRCCaller(defaultBVBRCCaller))

			logger.Info("bvbrc service account ready", "username", tokenInfo.Username)
		}
	} else {
		logger.Info("bvbrc service account not available (no token)", "hint", "set BVBRC_TOKEN or run gowe login")
	}

	// Register BVBRCExecutor (uses per-task tokens for job submission).
	reg.Register(executor.NewBVBRCExecutor(bvbrc.DefaultAppServiceURL, defaultBVBRCCaller, logger))

	// Create scheduler with configurable poll interval and default executor.
	schedCfg := scheduler.DefaultConfig()
	schedCfg.PollInterval = *schedulerPoll
	schedCfg.DefaultExecutor = cfg.DefaultExecutor
	cfg.ForceExecutor = *forceExecutor
	schedCfg.ForceExecutor = cfg.ForceExecutor
	schedCfg.WorkspaceStaging = *workspaceStaging
	schedCfg.PreflightDeferralTicks = *preflightDeferral
	schedCfg.StuckTaskThreshold = *stuckTaskThreshold
	schedCfg.StuckTaskAction = *stuckTaskAction
	for _, g := range strings.Split(*tokenInjectGroups, ",") {
		if g = strings.TrimSpace(g); g != "" {
			schedCfg.TokenInjectGroups = append(schedCfg.TokenInjectGroups, g)
		}
	}
	if len(schedCfg.TokenInjectGroups) > 0 {
		logger.Warn("--token-inject-groups is DEPRECATED and staging-only: it no longer injects the token into tool environments (requires the tool to request it and an administrator blessing); worker tasks receive the staging credential by need. Remove the flag.",
			"groups", schedCfg.TokenInjectGroups)
	}
	switch *tokenBlessing {
	case scheduler.TokenBlessingEnforce, scheduler.TokenBlessingDev:
		schedCfg.TokenBlessing = *tokenBlessing
	default:
		fmt.Fprintf(os.Stderr, "invalid --token-blessing %q: want enforce or dev\n", *tokenBlessing)
		os.Exit(2)
	}
	schedCfg.DevImageDir = *devImageDir
	if *shockIntermediateExpiration != "" && !staging.ValidShockExpiration(*shockIntermediateExpiration) {
		fmt.Fprintf(os.Stderr, "invalid --shock-intermediate-expiration %q: want a number of at least 1 followed by M, H or D (e.g. 30D), or empty for none\n", *shockIntermediateExpiration)
		os.Exit(2)
	}
	schedCfg.ShockIntermediateExpiration = *shockIntermediateExpiration
	// A storage token is never kept forever: under a "keep" retention it is
	// cleared after the default retention's TTL (or 720h, the scheduler's
	// default, when the default is not a TTL).
	if secretsRetentionPolicy.Kind == model.SecretsRetentionTTL {
		schedCfg.StorageTokenKeepTTL = secretsRetentionPolicy.TTL
	}
	serverOpts = append(serverOpts, server.WithTokenBlessingMode(schedCfg.TokenBlessing))
	if schedCfg.TokenBlessing == scheduler.TokenBlessingDev {
		logger.Warn("DEV MODE: --token-blessing=dev: tools that request the user's provider token are granted it WITHOUT an administrator blessing. Never use this on a production server.",
			"dev_image_dir", *devImageDir)
	} else if *devImageDir != "" {
		fmt.Fprintln(os.Stderr, "--dev-image-dir requires --token-blessing=dev")
		os.Exit(2)
	}
	sched := scheduler.NewLoop(st, reg, schedCfg, logger)
	sched.SetMetrics(metricsReg)
	sched.SetInputValidation(inputValidationMode)
	sched.SetGroupPolicy(groupPolicy)

	// One Workspace stager serves both the scheduler (server-side pre/post
	// staging, only in "server" mode) and the admin output verification /
	// re-delivery endpoints (always: they act with each submission's stored
	// token, so verifying a single submission works in any staging mode).
	wsStager := staging.NewWorkspaceStager(staging.WorkspaceConfig{
		WorkspaceURL: *wsStagingURL,
		Timeout:      5 * time.Minute,
		MaxRetries:   3,
	}, logger)
	serverOpts = append(serverOpts, server.WithWorkspaceStager(wsStager))
	if *redeliverSourceDirs != "" {
		dirs := strings.Split(*redeliverSourceDirs, ",")
		serverOpts = append(serverOpts, server.WithRedeliverSourceDirs(dirs))
		logger.Info("admin re-delivery source directories", "dirs", dirs)
	}
	if *workspaceStaging == "server" {
		sched.SetWorkspaceStager(wsStager)
		serverOpts = append(serverOpts, server.WithServerSideStaging(true))
		logger.Info("server-side workspace staging enabled")
	}

	if len(referenceDirFlags) > 0 {
		writable := append([]string{*uploadLocalDir}, downloadDirs...)
		writable = append(writable, serverfs.StagingParents()...)
		// Server files a reference dir must not contain.
		home, _ := os.UserHomeDir()
		sensitive, private, err := referenceDirSecrets(home, dbPath,
			*tokenKeyFile, *workerKeyFile, *configFile, *authDenylistFile, cfg.TLSCertFile, cfg.TLSKeyFile,
			*uploadShockTokenFile, *uploadS3SecretKeyFile)
		if err != nil {
			fmt.Fprintf(os.Stderr, "--reference-dirs: %v\n", err)
			os.Exit(2)
		}
		refDirs, err := server.ResolveReferenceDirs(referenceDirFlags, writable, sensitive, private)
		if err != nil {
			fmt.Fprintf(os.Stderr, "--reference-dirs: %v\n", err)
			os.Exit(2)
		}
		serverOpts = append(serverOpts, server.WithReferenceDirs(refDirs))
		logger.Info("reference directories (read-only, every submitter)", "dirs", refDirs)
	}

	srv := server.New(cfg, st, sched, logger, serverOpts...)

	// When the client reaches us over HTTPS (native TLS or via a TLS-terminating
	// proxy), tell browsers to pin HTTPS for future visits.
	handler := srv.Handler()
	if cfg.TLSEnabled() || cfg.BehindProxy {
		handler = withHSTS(handler)
	}

	httpServer := &http.Server{
		Addr:    cfg.Addr,
		Handler: handler,
		// Explicit TLS floor. Go's server default is already TLS 1.2, but pin it
		// so a GODEBUG or future default change can't silently regress it.
		TLSConfig: &tls.Config{MinVersion: tls.VersionTLS12},
		// Bound header reads so a slow client can't hold a connection open
		// indefinitely (Slowloris).
		ReadHeaderTimeout: 30 * time.Second,
	}

	// Graceful shutdown
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()

	// Start scheduler and worker reaper in background.
	srv.StartScheduler(ctx)
	srv.StartWorkerReaper(ctx)

	// Second, unauthenticated listener exposing ONLY /metrics — deliberately
	// separate from the main API/UI server (no auth middleware, no request
	// logging, no other routes) so a Prometheus scrape target never shares
	// the main server's auth surface. Bind to localhost or a private
	// interface; this endpoint has no access control of its own.
	var metricsServer *http.Server
	if metricsReg != nil {
		metricsMux := http.NewServeMux()
		metricsMux.Handle("/metrics", promhttp.HandlerFor(metricsReg.Gatherer(), promhttp.HandlerOpts{}))
		metricsServer = &http.Server{
			Addr:              *metricsAddr,
			Handler:           metricsMux,
			ReadHeaderTimeout: 30 * time.Second,
		}
		go func() {
			logger.Info("metrics server starting", "addr", *metricsAddr)
			if err := metricsServer.ListenAndServe(); err != nil && err != http.ErrServerClosed {
				logger.Error("metrics server failed", "error", err)
			}
		}()
	}

	go func() {
		if cfg.TLSEnabled() {
			logger.Info("server starting", "addr", cfg.Addr, "scheme", "https", "tls_cert", cfg.TLSCertFile)
			if err := httpServer.ListenAndServeTLS(cfg.TLSCertFile, cfg.TLSKeyFile); err != nil && err != http.ErrServerClosed {
				logger.Error("server failed", "error", err)
				os.Exit(1)
			}
			return
		}
		scheme := "http"
		if cfg.BehindProxy {
			scheme = "http (behind TLS-terminating proxy)"
		}
		logger.Info("server starting", "addr", cfg.Addr, "scheme", scheme)
		if err := httpServer.ListenAndServe(); err != nil && err != http.ErrServerClosed {
			logger.Error("server failed", "error", err)
			os.Exit(1)
		}
	}()

	<-ctx.Done()
	logger.Info("shutting down")

	// Stop scheduler before HTTP server.
	if err := sched.Stop(); err != nil {
		logger.Error("scheduler stop error", "error", err)
	}

	shutdownCtx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()

	if metricsServer != nil {
		if err := metricsServer.Shutdown(shutdownCtx); err != nil {
			logger.Error("metrics server shutdown error", "error", err)
		}
	}

	if err := httpServer.Shutdown(shutdownCtx); err != nil {
		fmt.Fprintf(os.Stderr, "shutdown error: %v\n", err)
		os.Exit(1)
	}
	logger.Info("server stopped")
}

// parseDownloadDirs returns the --upload-download-dirs entries, trimmed;
// none given: the local upload directory, when set.
func parseDownloadDirs(raw, uploadLocalDir string) []string {
	var dirs []string
	for _, d := range strings.Split(raw, ",") {
		if d = strings.TrimSpace(d); d != "" {
			dirs = append(dirs, d)
		}
	}
	if len(dirs) == 0 && uploadLocalDir != "" {
		dirs = []string{uploadLocalDir}
	}
	return dirs
}

// listFlag is a repeatable flag whose values may also be comma-separated.
type listFlag []string

func (f *listFlag) String() string { return strings.Join(*f, ",") }

func (f *listFlag) Set(v string) error {
	for _, s := range strings.Split(v, ",") {
		if s = strings.TrimSpace(s); s != "" {
			*f = append(*f, s)
		}
	}
	return nil
}

// referenceDirSecrets returns the server's own secret-bearing files and
// directories a --reference-dirs entry must not contain (the given flag
// files, a SQLite database with its -wal/-shm files, the BV-BRC token files
// read from home, ~/.pgpass, ~/.gowe and home itself), and the directories
// it must neither contain nor lie inside (~/.gowe). Without a home
// directory it fails: those files cannot be located.
func referenceDirSecrets(home, dbPath string, files ...string) (sensitive, private []string, err error) {
	if home == "" {
		return nil, nil, errors.New("cannot determine the server's home directory, so its credential files cannot be excluded")
	}
	sensitive = append(sensitive, files...)
	if p := sqliteFilePath(dbPath); p != "" {
		sensitive = append(sensitive, p, p+"-wal", p+"-shm")
	}
	for _, n := range []string{".bvbrc_token", ".patric_token", ".p3_token", ".pgpass", ".gowe"} {
		sensitive = append(sensitive, filepath.Join(home, n))
	}
	sensitive = append(sensitive, home)
	private = append(private, filepath.Join(home, ".gowe"))
	return sensitive, private, nil
}

// sqliteFilePath returns the file of a SQLite --db value (a path or a
// file: URI), "" for an in-memory database or a PostgreSQL URL.
func sqliteFilePath(db string) string {
	if strings.HasPrefix(db, "postgres://") || strings.HasPrefix(db, "postgresql://") {
		return ""
	}
	if rest, ok := strings.CutPrefix(db, "file:"); ok {
		rest, _, _ = strings.Cut(rest, "?")
		if dec, err := url.PathUnescape(rest); err == nil {
			rest = dec
		}
		if strings.HasPrefix(rest, "//") {
			rest = strings.TrimPrefix(rest, "//")
			if i := strings.Index(rest, "/"); i > 0 {
				rest = rest[i:] // file://host/path
			}
		}
		db = rest
	}
	if db == "" || strings.HasPrefix(db, ":memory:") {
		return ""
	}
	return db
}

// withHSTS wraps a handler to emit a Strict-Transport-Security header, telling
// browsers to use HTTPS for future visits. Only applied when the client reaches
// the server over TLS (native or via a TLS-terminating proxy).
func withHSTS(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Strict-Transport-Security", "max-age=31536000; includeSubDomains")
		next.ServeHTTP(w, r)
	})
}

// normalizeBasePath validates and normalizes a --base-path/GOWE_BASE_PATH
// value. Empty is unset (root-mounted, today's behavior). Otherwise the
// value must start with "/"; any trailing "/" is trimmed; and the trimmed
// result must not be exactly "/" (that's just the root, i.e. unset) — both
// are rejected as configuration errors so a typo fails loudly at startup
// rather than silently mis-mounting the UI.
func normalizeBasePath(p string) (string, error) {
	if p == "" {
		return "", nil
	}
	if !strings.HasPrefix(p, "/") {
		return "", fmt.Errorf("must start with \"/\", got %q", p)
	}
	trimmed := strings.TrimRight(p, "/")
	if trimmed == "" {
		return "", fmt.Errorf("must not be just \"/\" (omit --base-path/GOWE_BASE_PATH instead)")
	}
	return trimmed, nil
}

// logGroupPolicy logs the worker-group access policy (#261) as loaded from
// the database at start-up: one INFO line with the restricted group names
// (never the user lists) and default_deny, or one saying there is no policy.
// With restrictions, it adds one WARN when a flag makes the server accept
// unverified identities: the policy, and the right of worker group managers,
// is only as strong as the username it is given. Later changes through the
// admin and manager APIs log their own INFO lines.
func logGroupPolicy(logger *slog.Logger, p *groupacl.Policy, insecureSkipTokenVerify, allowUnverifiedMGRAST bool) {
	if !p.Restricted() {
		logger.Info("no worker group policy: every user may use every worker group")
		return
	}
	logger.Info("worker group access restricted", "groups", p.Groups(), "default_deny", p.DefaultDeny())
	var weakening []string
	if insecureSkipTokenVerify {
		weakening = append(weakening, "--insecure-skip-token-verify")
	}
	if allowUnverifiedMGRAST {
		weakening = append(weakening, "--allow-unverified-mgrast")
	}
	if len(weakening) > 0 {
		logger.Warn("worker group restrictions rely on verified usernames, but the server accepts unverified identities: a caller can claim a listed username, and worker group managers are identified by username too (a caller claiming a manager's name can change the group's users and issue its worker keys)", "flags", weakening)
	}
}

// workerAPIIsKeyless reports whether the worker API (/api/v1/workers/*, guarded
// by workerAuthMiddleware) would run with no authentication: no static worker
// keys (from --worker-keys/GOWE_WORKER_KEYS), no DB-backed keys minted via
// the admin API, and worker_auth.required not set (it stays set once a DB key
// has existed). Extracted for testability. A store lookup failure is treated
// as "unknown" (not keyless) rather than triggering a possibly-wrong warning —
// callers elsewhere already fail closed on genuine key-config load errors.
func workerAPIIsKeyless(ctx context.Context, st store.Store, cfg *server.WorkerKeyConfig) bool {
	if cfg.IsEnabled() {
		return false
	}
	if st == nil {
		return true
	}
	value, found, err := st.GetServerSetting(ctx, store.WorkerAuthRequiredKey)
	if err != nil || server.WorkerAuthSettingOn(value, found) {
		return false
	}
	n, err := st.CountWorkerKeys(ctx)
	if err != nil {
		return false
	}
	return n == 0
}

// loadTokenCipher builds the at-rest token cipher from --token-key-file (if set)
// or the GOWE_TOKEN_KEY environment variable. Returns (nil, nil) when neither is
// configured, so the caller can decide the no-key policy. A present-but-invalid
// key is a hard error.
func loadTokenCipher(keyFile string) (*tokencrypt.Cipher, error) {
	if keyFile != "" {
		data, err := os.ReadFile(keyFile)
		if err != nil {
			return nil, fmt.Errorf("read token key file: %w", err)
		}
		key, err := tokencrypt.DecodeKey(string(data))
		if err != nil {
			return nil, err
		}
		return tokencrypt.New(key)
	}
	return tokencrypt.FromEnv()
}
