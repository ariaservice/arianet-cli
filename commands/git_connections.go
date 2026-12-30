package commands

import (
	"encoding/json"
	"errors"
	"fmt"
	"net/url"
	"os"
	"os/exec"
	"runtime"
	"strconv"
	"strings"
	"time"

	"github.com/ariaservice/arianet-cli/internal/api"
	"github.com/ariaservice/arianet-cli/internal/printer"
	"github.com/spf13/cobra"
	"golang.org/x/term"
)

// The git command group: account-wide GitHub and GitLab connections
// (arianet-infra-tasks#5898). Like SSH keys, an identity is linked once per
// account and every service picks it: BaaS git deploys (arianet baas git
// connect --git-connection), App Platform repositories (arianet paas
// repository connect --git-connection) and, through core, other services.
// baas-service owns them: /v1/git/connections... of the BaaS API (the
// panel's /api/baas/git/connections).

const gitConnectionsPath = "/git/connections"

// gitConnectReturnTo is the panel page the browser lands on after the link.
const gitConnectReturnTo = "/users/git-connections"

// gitConnectPoll is the pause between two reads while connect waits for
// the new connection; tests shorten it.
var gitConnectPoll = 3 * time.Second

// openBrowser opens a URL in the default browser; tests replace it.
var openBrowser = func(u string) error {
	var c *exec.Cmd
	switch runtime.GOOS {
	case "darwin":
		c = exec.Command("open", u)
	case "windows":
		c = exec.Command("rundll32", "url.dll,FileProtocolHandler", u)
	default:
		c = exec.Command("xdg-open", u)
	}
	return c.Start()
}

// browserUsable is false where no one can use a browser: not a terminal,
// or a CI job (connect then only prints the address); tests replace it.
var browserUsable = func() bool {
	if os.Getenv("CI") != "" {
		return false
	}
	return term.IsTerminal(int(os.Stdin.Fd())) && term.IsTerminal(int(os.Stderr.Fd()))
}

// gitConnection is one connection as the API shows it.
type gitConnection struct {
	ID            int64        `json:"id"`
	Provider      string       `json:"provider"`
	Login         string       `json:"login"`
	Name          string       `json:"name"`
	Host          string       `json:"host"`
	Status        string       `json:"status"`
	Shared        bool         `json:"shared"`
	Mine          bool         `json:"mine"`
	CanManage     bool         `json:"can_manage"`
	Installations *int         `json:"installations"`
	CreatedAt     string       `json:"created_at"`
	UsedBy        []gitUsedFor `json:"used_by"`
}

// gitUsedFor is one thing that deploys with a connection.
type gitUsedFor struct {
	Kind      string `json:"kind"`
	ProjectID int64  `json:"project_id"`
	Name      string `json:"name"`
	App       string `json:"app"`
	Service   string `json:"service"`
}

func (u gitUsedFor) String() string {
	switch u.Kind {
	case "baas_project":
		s := "BaaS project #" + strconv.FormatInt(u.ProjectID, 10)
		if u.Name != "" {
			s += " (" + u.Name + ")"
		}
		return printer.CleanLine(s)
	case "app_service":
		return printer.CleanLine("app " + u.App + "/" + u.Service)
	}
	name := u.Name
	if name == "" {
		name = u.App
	}
	return printer.CleanLine(strings.TrimSpace(u.Kind + " " + name))
}

func usedByText(list []gitUsedFor) string {
	parts := make([]string, 0, len(list))
	for _, u := range list {
		parts = append(parts, u.String())
	}
	return strings.Join(parts, ", ")
}

func yesNo(b bool) string {
	if b {
		return "yes"
	}
	return "no"
}

// gitProvider checks a github|gitlab argument.
func gitProvider(v string) (string, error) {
	p := strings.ToLower(strings.TrimSpace(v))
	if p != "github" && p != "gitlab" {
		return "", fmt.Errorf("the provider is github or gitlab, not %q", v)
	}
	return p, nil
}

// gitConnectionID checks a connection ID (arianet git connections list).
func gitConnectionID(v string) (int64, error) {
	v = strings.TrimSpace(v)
	id, err := strconv.ParseInt(v, 10, 64)
	if !digitsOnly.MatchString(v) || err != nil || id <= 0 {
		return 0, fmt.Errorf("invalid git connection ID %q: expected a number (arianet git connections list)", v)
	}
	return id, nil
}

func gitConnectionPath(id int64) string {
	return gitConnectionsPath + "/" + strconv.FormatInt(id, 10)
}

// listGitConnections is GET /git/connections: the caller's own identities
// and the ones other members of the account share.
func listGitConnections(cc *api.CloudClient) ([]gitConnection, json.RawMessage, error) {
	var raw json.RawMessage
	if err := cc.Get(gitConnectionsPath, nil, &raw); err != nil {
		return nil, nil, err
	}
	var out struct {
		Connections []gitConnection `json:"connections"`
	}
	if err := json.Unmarshal(raw, &out); err != nil {
		return nil, raw, fmt.Errorf("unexpected answer: %w", err)
	}
	return out.Connections, raw, nil
}

// findGitConnection is the connection id among the ones the caller may use.
func findGitConnection(cc *api.CloudClient, id int64) (*gitConnection, error) {
	list, _, err := listGitConnections(cc)
	if err != nil {
		return nil, err
	}
	for i := range list {
		if list[i].ID == id {
			return &list[i], nil
		}
	}
	return nil, fmt.Errorf("no git connection #%d among the ones you may use (arianet git connections list)", id)
}

// usableGitConnections are the active connections of a provider.
func usableGitConnections(list []gitConnection, provider string) []gitConnection {
	var out []gitConnection
	for _, c := range list {
		if c.Provider == provider && c.Status == "active" {
			out = append(out, c)
		}
	}
	return out
}

func gitConnectionRows(list []gitConnection) [][]string {
	rows := make([][]string, 0, len(list))
	for _, c := range list {
		rows = append(rows, []string{strconv.FormatInt(c.ID, 10), c.Provider, printer.CleanLine(c.Login), printer.CleanLine(c.Host),
			c.Status, yesNo(c.Shared), yesNo(c.Mine), usedByText(c.UsedBy)})
	}
	return rows
}

var gitConnectionHeaders = []string{"ID", "Provider", "Login", "Host", "Status", "Shared", "Mine", "Used by"}

func printGitConnection(c gitConnection) {
	p := printer.New(cfg.Output)
	rows := [][]string{
		{"ID", strconv.FormatInt(c.ID, 10)}, {"Provider", c.Provider}, {"Login", printer.CleanLine(c.Login)},
		{"Name", printer.CleanLine(c.Name)}, {"Host", printer.CleanLine(c.Host)}, {"Status", c.Status},
		{"Shared", yesNo(c.Shared)}, {"Mine", yesNo(c.Mine)}, {"Used by", usedByText(c.UsedBy)}, {"Linked", c.CreatedAt},
	}
	if c.Installations != nil && c.Provider == "github" {
		rows = append(rows, []string{"App installations", strconv.Itoa(*c.Installations)})
	}
	p.Table([]string{"Field", "Value"}, rows)
	if c.Status == "needs_reauth" {
		printer.Info("This connection must be linked again: arianet git connections connect " + c.Provider)
	}
	if c.Provider == "github" && c.Installations != nil && *c.Installations == 0 {
		printer.Info("The Arianet GitHub app is not installed where this identity reaches: arianet git connections connect github --install")
	}
}

// ─── the command group ───────────────────────────────────────────────────────

func newGitCmd() *cobra.Command {
	p := &product{name: "arianet git", prefix: api.BaaSPrefix,
		scopes: "git:connections:use (connections list, repos, branches), git:connections:manage (connections connect, disconnect, share); " +
			"baas:git:manage counts as both",
		base: func() string { return os.Getenv(EnvBaaSAPIBase) }}
	cmd := p.group("git", "Your account's GitHub and GitLab connections, used by every service",
		`Link a GitHub or GitLab identity once, like an SSH key, and every service of the account uses
it: BaaS git deploys (arianet baas git connect --git-connection <id>), App Platform
repositories (arianet paas repository connect --git-connection <id>) and the rest. You see
your own connections and the ones other members of the account share; a shared connection can
be picked by them but only unlinked or unshared by you (or the account owner).

  arianet git connections connect github     # opens the browser; sign in to the panel there
  arianet git connections list
  arianet git connections repos 17 --query shop
  arianet paas repository connect --git-connection 17 --repo acme/shop --branch main`)
	conns := subgroup("connections", "Link, list, share and unlink GitHub and GitLab identities", []string{"connection", "conn"},
		gitConnectionsListCmd(p),
		gitConnectionsConnectCmd(p),
		gitConnectionsDisconnectCmd(p),
		gitConnectionsShareCmd(p),
		gitConnectionsReposCmd(p),
		gitConnectionsBranchesCmd(p),
	)
	cmd.AddCommand(conns, p.apiCmd())
	return cmd
}

func gitConnectionsListCmd(p *product) *cobra.Command {
	return &cobra.Command{
		Use: "list", Aliases: []string{"ls"},
		Short:   "List the connections you may use: yours and the shared ones",
		Example: "  arianet git connections list\n  arianet git connections list -o json",
		Args:    cobra.NoArgs,
		RunE: func(cmd *cobra.Command, args []string) error {
			cc := p.client()
			if cc == nil {
				return nil
			}
			list, raw, err := listGitConnections(cc)
			if err != nil {
				return paasAPIError(err)
			}
			if jsonMode() {
				printRawJSON(raw)
				return nil
			}
			if len(list) == 0 {
				printer.EmptyState("No git connections yet.", "arianet git connections connect github (or gitlab)")
				return nil
			}
			printer.New(cfg.Output).Table(gitConnectionHeaders, gitConnectionRows(list))
			return nil
		},
	}
}

func gitConnectionsConnectCmd(p *product) *cobra.Command {
	var install, addAccount, noBrowser, noWait bool
	cmd := &cobra.Command{
		Use:       "connect <github|gitlab>",
		Aliases:   []string{"link", "add"},
		Short:     "Link a GitHub or GitLab identity to the account (in the browser)",
		ValidArgs: []string{"github", "gitlab"},
		Long: `Open the provider's authorization page in the browser. After you approve, the provider sends
you to the panel, which completes the link: be signed in to the panel in that browser. The
command then waits (as long as the authorization stays valid, about 10 minutes) until the new
connection appears and prints it.

--install (GitHub) installs the Arianet GitHub app first, on the accounts and repositories it
may read; --add-account (GitHub) shows GitHub's account picker to link another identity than the
one signed in. --no-browser only prints the address (implied without a terminal or in CI) (open it on any device); --no-wait prints it
and returns at once. Needs the git:connections:manage scope.`,
		Example: `  arianet git connections connect github
  arianet git connections connect github --install
  arianet git connections connect gitlab --no-browser`,
		Args: cobra.ExactArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			provider, err := gitProvider(args[0])
			if err != nil {
				return err
			}
			if install && addAccount {
				return errors.New("use either --install or --add-account, not both")
			}
			intent := "authorize"
			switch {
			case install:
				intent = "install"
			case addAccount:
				intent = "add_account"
			}
			cc := p.client()
			if cc == nil {
				return nil
			}
			before := map[int64]string{}
			if !noWait {
				list, _, err := listGitConnections(cc)
				if err != nil {
					return paasAPIError(err)
				}
				for _, c := range list {
					before[c.ID] = c.Status
				}
			}
			var started struct {
				AuthorizeURL string `json:"authorize_url"`
				State        string `json:"state"`
				ExpiresIn    int    `json:"expires_in"`
			}
			if err := cc.Post(gitConnectionsPath+"/oauth/start", map[string]any{"provider": provider, "intent": intent,
				"return_to": gitConnectReturnTo}, &started); err != nil {
				return paasAPIError(err)
			}
			u, err := url.Parse(started.AuthorizeURL)
			if err != nil || (u.Scheme != "https" && u.Scheme != "http") || u.Host == "" {
				return fmt.Errorf("unexpected authorization address %q", printer.CleanLine(started.AuthorizeURL))
			}
			fmt.Fprintln(os.Stderr, "Open this address to link your "+provider+" identity (sign in to the panel in the same browser):")
			fmt.Fprintln(os.Stderr, "  "+u.String())
			if !noBrowser && browserUsable() {
				if err := openBrowser(u.String()); err != nil {
					fmt.Fprintln(os.Stderr, "Could not open a browser: open the address above yourself.")
				}
			}
			if noWait {
				if jsonMode() {
					b, _ := json.Marshal(started)
					printRawJSON(b)
				}
				return nil
			}
			wait := time.Duration(started.ExpiresIn) * time.Second
			if wait <= 0 {
				wait = 10 * time.Minute
			}
			fmt.Fprintf(os.Stderr, "Waiting for the link (up to %s; Ctrl+C stops waiting, the link still completes in the browser)...\n", wait.Round(time.Second))
			deadline := time.Now().Add(wait)
			for {
				time.Sleep(gitConnectPoll)
				list, _, err := listGitConnections(cc)
				if err != nil {
					return paasAPIError(err)
				}
				for _, c := range list {
					prev, known := before[c.ID]
					if c.Provider != provider || (known && (prev == c.Status || c.Status != "active")) {
						continue
					}
					if jsonMode() {
						b, _ := json.Marshal(map[string]any{"connection": c})
						printRawJSON(b)
						return nil
					}
					verb := "Linked"
					if known {
						verb = "Linked again"
					}
					printer.Success(fmt.Sprintf("%s %s identity %s (connection #%d).", verb, provider, printer.CleanLine(c.Login), c.ID))
					printGitConnection(c)
					return nil
				}
				if time.Now().After(deadline) {
					return errors.New("no new connection appeared before the authorization expired; if you linked an identity that was already connected it was refreshed (arianet git connections list), else run connect again")
				}
			}
		},
	}
	cmd.Flags().BoolVar(&install, "install", false, "GitHub: install the Arianet GitHub app first (choose the repositories it may read)")
	cmd.Flags().BoolVar(&addAccount, "add-account", false, "GitHub: show the account picker to link another identity")
	cmd.Flags().BoolVar(&noBrowser, "no-browser", false, "do not open a browser: only print the address")
	cmd.Flags().BoolVar(&noWait, "no-wait", false, "print the address and return without waiting for the link")
	return cmd
}

func gitConnectionsDisconnectCmd(p *product) *cobra.Command {
	var yes bool
	cmd := &cobra.Command{
		Use:     "disconnect <id>",
		Aliases: []string{"unlink", "rm", "delete"},
		Short:   "Unlink a connection; what deploys with it stops deploying until it gets another one",
		Long: `Unlink a connection (yours, or any as the account owner). When a BaaS project or an app service
deploys with it you are shown which and asked to confirm (--yes confirms): their git deploys
then fail with git_account_unlinked until another connection or token is set. Needs the
git:connections:manage scope.`,
		Example: "  arianet git connections disconnect 17\n  arianet git connections disconnect 17 --yes",
		Args:    cobra.ExactArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			id, err := gitConnectionID(args[0])
			if err != nil {
				return err
			}
			cc := p.client()
			if cc == nil {
				return nil
			}
			var q url.Values
			if yes {
				q = url.Values{"confirm": {"true"}}
			}
			err = cc.Delete(gitConnectionPath(id), q, nil, nil)
			var apiErr *api.APIError
			if q == nil && errors.As(err, &apiErr) && apiErr.Status == 409 && apiErr.Code == "git_account_in_use" {
				var body struct {
					UsedBy []gitUsedFor `json:"used_by"`
				}
				_ = json.Unmarshal(apiErr.Body, &body)
				fmt.Fprintf(os.Stderr, "Connection #%d is in use by: %s\n", id, usedByText(body.UsedBy))
				if !confirm("Unlink it anyway? Their git deploys fail until they get another connection or token") {
					printer.Info("Cancelled.")
					return nil
				}
				err = cc.Delete(gitConnectionPath(id), url.Values{"confirm": {"true"}}, nil, nil)
			}
			if err != nil {
				return paasAPIError(err)
			}
			if jsonMode() {
				printRawJSON([]byte(fmt.Sprintf(`{"success":true,"id":%d}`, id)))
				return nil
			}
			printer.Success(fmt.Sprintf("Git connection #%d unlinked.", id))
			return nil
		},
	}
	cmd.Flags().BoolVarP(&yes, "yes", "y", false, "unlink even when something deploys with it, without asking")
	return cmd
}

func gitConnectionsShareCmd(p *product) *cobra.Command {
	var on, off bool
	cmd := &cobra.Command{
		Use:   "share <id> --on|--off",
		Short: "Let the account's other members use a connection of yours (--on), or stop it (--off)",
		Long: `A shared connection is listed to every member of the account who may use git connections and
can be picked in every service; only you (or the account owner) can unlink or unshare it.
Needs the git:connections:manage scope.`,
		Example: "  arianet git connections share 17 --on\n  arianet git connections share 17 --off",
		Args:    cobra.ExactArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			id, err := gitConnectionID(args[0])
			if err != nil {
				return err
			}
			if on == off {
				return errors.New("give --on or --off")
			}
			cc := p.client()
			if cc == nil {
				return nil
			}
			var raw json.RawMessage
			if err := cc.Patch(gitConnectionPath(id), map[string]any{"shared": on}, &raw); err != nil {
				return paasAPIError(err)
			}
			if jsonMode() {
				printRawJSON(raw)
				return nil
			}
			var out struct {
				Connection gitConnection `json:"connection"`
			}
			_ = json.Unmarshal(raw, &out)
			if on {
				printer.Success(fmt.Sprintf("Git connection #%d is shared with the account's members.", id))
			} else {
				printer.Success(fmt.Sprintf("Git connection #%d is yours only again.", id))
			}
			if out.Connection.ID != 0 {
				printGitConnection(out.Connection)
			}
			return nil
		},
	}
	cmd.Flags().BoolVar(&on, "on", false, "share it")
	cmd.Flags().BoolVar(&off, "off", false, "stop sharing it")
	return cmd
}

func gitConnectionsReposCmd(p *product) *cobra.Command {
	var query string
	var page int
	cmd := &cobra.Command{
		Use:     "repos <id> [--query text]",
		Aliases: []string{"repositories"},
		Short:   "List the repositories a connection reaches",
		Example: "  arianet git connections repos 17\n  arianet git connections repos 17 --query shop -o json",
		Args:    cobra.ExactArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			id, err := gitConnectionID(args[0])
			if err != nil {
				return err
			}
			cc := p.client()
			if cc == nil {
				return nil
			}
			q := url.Values{}
			if s := strings.TrimSpace(query); s != "" {
				q.Set("q", s)
			}
			if page > 1 {
				q.Set("page", strconv.Itoa(page))
			}
			var raw json.RawMessage
			if err := cc.Get(gitConnectionPath(id)+"/repos", q, &raw); err != nil {
				return paasAPIError(err)
			}
			if jsonMode() {
				printRawJSON(raw)
				return nil
			}
			var out struct {
				Repos []struct {
					Repo          string `json:"repo"`
					Private       bool   `json:"private"`
					DefaultBranch string `json:"default_branch"`
					UpdatedAt     string `json:"updated_at"`
					CanConnect    *bool  `json:"can_connect"`
				} `json:"repos"`
				NextPage *int `json:"next_page"`
			}
			if err := json.Unmarshal(raw, &out); err != nil {
				return fmt.Errorf("unexpected answer: %w", err)
			}
			if len(out.Repos) == 0 {
				printer.EmptyState("No repositories.", "")
				return nil
			}
			rows := make([][]string, 0, len(out.Repos))
			for _, r := range out.Repos {
				can := "yes"
				if r.CanConnect != nil && !*r.CanConnect {
					can = "no"
				}
				rows = append(rows, []string{printer.CleanLine(r.Repo), yesNo(r.Private), printer.CleanLine(r.DefaultBranch), can, r.UpdatedAt})
			}
			printer.New(cfg.Output).Table([]string{"Repository", "Private", "Default branch", "Can connect", "Updated"}, rows)
			if out.NextPage != nil {
				printer.Info(fmt.Sprintf("More: arianet git connections repos %d --page %d", id, *out.NextPage))
			}
			return nil
		},
	}
	cmd.Flags().StringVarP(&query, "query", "q", "", "only repositories whose name contains this")
	cmd.Flags().IntVar(&page, "page", 1, "the page")
	return cmd
}

func gitConnectionsBranchesCmd(p *product) *cobra.Command {
	var repo string
	cmd := &cobra.Command{
		Use:     "branches <id> --repo <owner/name>",
		Short:   "List a repository's branches through a connection",
		Example: "  arianet git connections branches 17 --repo acme/shop\n  arianet git connections branches 17 --repo acme/web/shop -o json",
		Args:    cobra.ExactArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			id, err := gitConnectionID(args[0])
			if err != nil {
				return err
			}
			r, err := gitRepoName(repo)
			if err != nil {
				return err
			}
			cc := p.client()
			if cc == nil {
				return nil
			}
			var raw json.RawMessage
			if err := cc.Get(gitConnectionPath(id)+"/branches", url.Values{"repo": {r}}, &raw); err != nil {
				return paasAPIError(err)
			}
			if jsonMode() {
				printRawJSON(raw)
				return nil
			}
			var out struct {
				Branches []struct {
					Name    string `json:"name"`
					Default bool   `json:"default"`
				} `json:"branches"`
			}
			if err := json.Unmarshal(raw, &out); err != nil {
				return fmt.Errorf("unexpected answer: %w", err)
			}
			rows := make([][]string, 0, len(out.Branches))
			for _, b := range out.Branches {
				def := ""
				if b.Default {
					def = "default"
				}
				rows = append(rows, []string{printer.CleanLine(b.Name), def})
			}
			printer.New(cfg.Output).Table([]string{"Branch", ""}, rows)
			return nil
		},
	}
	cmd.Flags().StringVar(&repo, "repo", "", "owner/name (GitHub) or group[/subgroup]/name (GitLab) (required)")
	return cmd
}

// gitRepoName checks owner/name or group/sub/name.
func gitRepoName(v string) (string, error) {
	r := strings.Trim(strings.TrimSpace(v), "/")
	if r == "" {
		return "", errors.New("--repo is required: owner/name (GitHub) or group/name (GitLab)")
	}
	if !strings.Contains(r, "/") || strings.ContainsAny(r, " \\?#") || strings.Contains("/"+r+"/", "/../") {
		return "", fmt.Errorf("--repo %q: expected owner/name (GitHub) or group/name (GitLab)", v)
	}
	return r, nil
}
