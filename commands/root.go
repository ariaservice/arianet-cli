package commands

import (
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"runtime"
	"strings"

	"github.com/ariaservice/arianet-cli/internal/api"
	"github.com/ariaservice/arianet-cli/internal/config"
	"github.com/ariaservice/arianet-cli/internal/printer"
	"github.com/ariaservice/arianet-cli/internal/update"
	"github.com/ariaservice/arianet-cli/pkg/version"
	"github.com/spf13/cobra"
)

var (
	outputFormat   string
	tokenOverride  string
	apiURLOverride string
	cfg            *config.Config
	cfgErr         error
	updateCheck    *update.Background
)

var rootCmd = &cobra.Command{
	Use:   "arianet",
	Short: "Arianet CLI — manage your cloud infrastructure",
	Long: `Arianet CLI is the official command-line interface for the Arianet cloud platform.

Manage VPS, Arianet Cloud, SSH keys, firewalls, and your account from the terminal.

Get started:
  arianet configure            Configure your API token
  arianet vps list             List your VPS
  arianet region list          List available regions
  arianet cloud servers list   List your Arianet Cloud servers
  arianet mcp                  Serve every Arianet API to AI tools (MCP)

Environment:
  ARIANET_TOKEN                 API token
  ARIANET_API_URL               Override the API base URL
  ARIANET_NO_UPDATE_NOTIFIER    Set to any value to stop new-release notices

Documentation: https://docs.ariaservice.net/cli`,
	SilenceUsage:  true,
	SilenceErrors: true,
}

// Execute is the entry point called from main.
func Execute() {
	update.CleanupOld(update.ExecutablePath(), runtime.GOOS)
	err := rootCmd.Execute()
	code := 0
	if err != nil {
		code = 1
		var ee *exitError
		if errors.As(err, &ee) {
			code = ee.code
		}
		if hint := upgradeHintFor(err, version.Version, defaultChecker()); hint != "" {
			// A command this version lacks while a newer release exists: ask to upgrade
			// first instead of only "unknown command" (and skip the generic notice).
			fmt.Fprint(os.Stderr, hint)
			os.Exit(code)
		}
		if err.Error() != "" {
			printer.Error(err.Error())
		}
	}
	printUpdateNotice()
	if code != 0 {
		os.Exit(code)
	}
}

// startUpdateCheck begins the background release lookup when the notifier
// is allowed for this run (see internal/update).
func startUpdateCheck() {
	commandPath := ""
	if c, _, err := rootCmd.Find(os.Args[1:]); err == nil {
		commandPath = c.CommandPath()
	}
	if !update.Enabled(update.Conditions{
		CurrentVersion: version.Version,
		Output:         cfg.Output,
		CommandPath:    commandPath,
		StderrIsTTY:    update.IsTerminal(os.Stderr),
	}) {
		return
	}
	dir, err := config.Dir()
	if err != nil {
		return
	}
	updateCheck = update.Start(&update.Checker{CacheFile: update.CacheFile(dir)}, version.Version)
}

// printUpdateNotice prints the new-release notice to stderr if the lookup
// already finished; it never waits for it.
func printUpdateNotice() {
	rel := updateCheck.Ready()
	if rel == nil {
		return
	}
	fmt.Fprint(os.Stderr, update.Notice(version.Version, rel.Version))
}

func init() {
	rootCmd.PersistentFlags().StringVarP(&outputFormat, "output", "o", "", "output format: table|json (default: table)")
	rootCmd.PersistentFlags().StringVar(&tokenOverride, "token", "", "API token (overrides config and $ARIANET_TOKEN)")
	rootCmd.PersistentFlags().StringVar(&apiURLOverride, "api-url", "", "API base URL (overrides config)")
	rootCmd.PersistentFlags().BoolVar(&verbose, "verbose", false, "print each API request and answer, and how progress is followed, to stderr")

	cobra.OnInitialize(initConfig, initVerbose)

	// Register all sub-commands
	rootCmd.AddCommand(
		newConfigureCmd(),
		newAuthCmd(),
		newServerCmd(),
		newBalanceCmd(),
		newSSHCmd(),
		newFirewallCmd(),
		newRegionCmd(),
		newOSCmd(),
		newPlanCmd(),
		newCloudCmd(),
		newHostingCmd(),
		newBaremetalCmd(),
		newSMSCmd(),
		newBaaSCmd(),
		newPaaSCmd(),
		newGitCmd(),
		newMCPCmd(),
		newVersionCmd(),
		newUpgradeCmd(),
		newDocsCmd(),
	)
}

// initConfig loads the configuration once per run.
// verbose is --verbose: every API request and answer, and notes such as
// a stream that fell back to reading again, go to stderr.
var verbose bool

func initVerbose() {
	if verbose {
		api.Trace = os.Stderr
	}
}

// verbosef writes a note to stderr with --verbose.
func verbosef(format string, a ...any) {
	if verbose {
		w := verboseOut
		if w == nil {
			w = os.Stderr
		}
		fmt.Fprintf(w, "* "+format+"\n", a...)
	}
}

// verboseOut is where verbosef writes (nil: stderr; tests set it).
var verboseOut io.Writer

func initConfig() {
	var err error
	cfg, err = config.Load(tokenOverride)
	cfgErr = err
	if err != nil {
		// Commands that need the config report cfgErr from requireAuth.
		cfg = &config.Config{
			APIURL: config.DefaultAPIURL,
			Output: "table",
		}
	}
	// Flag overrides config file
	if outputFormat != "" {
		cfg.Output = outputFormat
	}
	if apiURLOverride != "" {
		cfg.APIURL = apiURLOverride
		cfg.APIURLSource = "--api-url"
	}
	startUpdateCheck()
}

// requireAuth checks that a token is configured and returns an API client.
// Commands that need authentication call this helper.
func requireAuth() (*api.Client, error) {
	if cfgErr != nil {
		return nil, cfgErr
	}
	if err := config.ValidateAPIURL(cfg.APIURL); err != nil {
		return nil, err
	}
	if cfg.Token == "" {
		return nil, fmt.Errorf(
			"no API token configured\n\n" +
				"Run:  arianet configure\n" +
				"Or set the ARIANET_TOKEN environment variable.\n\n" +
				"Generate tokens at: https://cloud.ariaservice.net/users/api-tokens",
		)
	}
	if cfg.APIURL != config.DefaultAPIURL {
		source := cfg.APIURLSource
		if source == "" {
			source = "unknown source"
		}
		fmt.Fprintf(os.Stderr, "Warning: sending your token to %s (from %s), not %s\n", cfg.APIURL, source, config.DefaultAPIURL)
	}
	return api.New(cfg.APIURL, cfg.Token), nil
}

// handleAPIError prints an API error in a user-friendly way and exits.
func handleAPIError(err error) {
	msg, hints := describeError(err)
	if cfg != nil && cfg.Output == printer.FormatJSON {
		out := map[string]any{"success": false, "error": map[string]any{"message": msg}}
		if apiErr, ok := err.(*api.APIError); ok {
			out["error"] = map[string]any{"code": apiErr.Code, "message": apiErr.Message, "status": apiErr.Status}
		}
		b, _ := json.Marshal(out)
		fmt.Fprintln(os.Stderr, string(b))
		os.Exit(1)
	}
	printer.Error(msg)
	for _, h := range hints {
		printer.Hint(h)
	}
	if len(hints) > 0 {
		fmt.Println()
	}
	os.Exit(1)
}

// describeError turns an API error into a message and follow-up hints.
func describeError(err error) (string, []string) {
	apiErr, ok := err.(*api.APIError)
	if !ok {
		return err.Error(), nil
	}

	switch strings.ToUpper(apiErr.Code) {
	case "UNAUTHORIZED":
		return "Authentication failed: " + apiErr.Message, []string{
			"Check your token with: arianet configure show",
			"Create a new one at https://cloud.ariaservice.net/users/api-tokens",
		}
	case "INSUFFICIENT_SCOPE", "FORBIDDEN":
		// The scopes of this command, changing the same token's access instead of making a new
		// one, and upgrading an old CLI first (one that still called /baas/v1/apps after the App
		// Platform moved to /paas/v1 was refused with «You do not have permission to do this.»).
		return apiErr.Message, refusedHints()
	case "IDENTITY_NEEDED":
		return apiErr.Message, []string{"Verify your identity in the Arianet panel at https://panel.ariaservice.net/users/identify, then try again."}
	case "IP_NOT_ALLOWED":
		return apiErr.Message, []string{"Your token is restricted to an IP allowlist; add this machine's address to the token."}
	case "RATE_LIMIT_EXCEEDED":
		msg := "Rate limit exceeded."
		if apiErr.RetryAfter > 0 {
			msg += " " + retryAfterText(apiErr.RetryAfter)
		}
		return msg, nil
	case "INSUFFICIENT_BALANCE":
		return apiErr.Message, []string{"Check your wallets with: arianet balance"}
	case "NO_DEFAULT_WALLET":
		return apiErr.Message, []string{"Pass --currency <id> (see: arianet balance)"}
	case "SERVER_RUNTIME_UNAVAILABLE":
		// BaaS site servers (server-side rendering, #5796): off in the region,
		// not in the project's plan, or the plan's node sites all used.
		return "Site servers (server-side rendering) are not available for this project: its plan does not include them, " +
				"they are not offered in this region, or the project already runs as many site servers as its plan allows.",
			[]string{
				"See the plan's site servers with: arianet baas sites list",
				"Deploy the site as static files instead (a static export or SPA build), or move the project to a plan with site servers.",
			}
	case "UPSTREAM_ERROR", "UPSTREAM_UNAVAILABLE", "WRITES_UNAVAILABLE", "INTERNAL_ERROR", "BAD_GATEWAY_RESPONSE":
		return "Service temporarily unavailable. Please try again later or contact support at https://ariaservice.net", nil
	}

	if apiErr.Status == 429 {
		msg := "Too many requests."
		if apiErr.RetryAfter > 0 {
			msg += " " + retryAfterText(apiErr.RetryAfter)
		}
		return msg, nil
	}
	return apiErr.Message, nil
}

func retryAfterText(seconds int) string {
	if seconds >= 120 {
		return fmt.Sprintf("Try again in about %d minutes.", (seconds+59)/60)
	}
	return fmt.Sprintf("Try again in %d seconds.", seconds)
}
