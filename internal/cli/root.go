package cli

import (
	"log/slog"
	"os"

	"github.com/me/gowe/internal/logging"
	"github.com/spf13/cobra"
)

var (
	flagServer    string
	flagDebug     bool
	flagLogLevel  string
	flagLogFormat string
	flagTokenFile string

	logger *slog.Logger
	client *Client
)

// defaultServer returns the default server URL, checking GOWE_SERVER env var first.
func defaultServer() string {
	if s := os.Getenv("GOWE_SERVER"); s != "" {
		return s
	}
	return "http://localhost:8080"
}

// buildVersion is the binary's build version, injected from cmd/cli via
// SetBuildVersion (stamped there by -ldflags "-X main.Version=..."). "dev"
// when built without stamping.
var buildVersion = "dev"

// SetBuildVersion sets the version reported by `gowe --version`.
func SetBuildVersion(v string) {
	if v != "" {
		buildVersion = v
	}
}

// NewRootCmd creates the root cobra command for the gowe CLI.
func NewRootCmd() *cobra.Command {
	root := &cobra.Command{
		Use:     "gowe",
		Short:   "GoWe — CWL workflow engine for BV-BRC",
		Long:    "GoWe submits, monitors, and manages CWL workflows on BV-BRC.",
		Version: buildVersion,
		PersistentPreRunE: func(cmd *cobra.Command, args []string) error {
			if flagDebug {
				flagLogLevel = "debug"
			}
			logger = logging.NewLogger(logging.ParseLevel(flagLogLevel), flagLogFormat)
			client = NewClient(flagServer, logger)
			// The single place the CLI's token is resolved: --token-file
			// wins over the stored credentials.
			if flagTokenFile != "" {
				token, err := resolveToken(flagTokenFile)
				if err != nil {
					return err
				}
				client.Token = token
			}
			return nil
		},
		SilenceUsage: true,
	}

	root.PersistentFlags().StringVar(&flagServer, "server", defaultServer(), "GoWe server URL (or GOWE_SERVER env)")
	root.PersistentFlags().BoolVar(&flagDebug, "debug", false, "Enable debug logging")
	root.PersistentFlags().StringVar(&flagLogLevel, "log-level", "info", "Log level (debug, info, warn, error)")
	root.PersistentFlags().StringVar(&flagLogFormat, "log-format", "text", "Log format (text, json)")
	root.PersistentFlags().StringVar(&flagTokenFile, "token-file", "", "Read the API token (e.g. a GoWe service token) from this file (regular file, not a symlink, owned by you, mode 0600 or stricter, at most 4096 bytes); takes precedence over gowe login")

	root.AddCommand(
		newLoginCmd(),
		newSubmitCmd(),
		newRegisterCmd(),
		newStatusCmd(),
		newListCmd(),
		newCancelCmd(),
		newLogsCmd(),
		newAppsCmd(),
		newRunCmd(),
		newBundleCmd(),
		newAdminCmd(),
		newWorkerGroupsCmd(),
		newServicesCmd(),
	)

	return root
}
