package commands

import (
	"errors"
	"fmt"
	"net/url"
	"strconv"
	"strings"

	"github.com/ariaservice/arianet-cli/internal/api"
	"github.com/ariaservice/arianet-cli/internal/printer"
	"github.com/spf13/cobra"
)

// paas repository: a service built from a GitHub or GitLab repository
// (/apps/{app}/services/{service}/repository). With an account git
// connection (arianet git connections, arianet-infra-tasks#5898) the
// service reads the repository through it and registers the push webhook
// itself; with a repository URL (and a token for a private one) the
// webhook is added by hand.

// paasRepository is a service's repository as the API shows it.
type paasRepository struct {
	RepoURL    string  `json:"repo_url"`
	Branch     string  `json:"branch"`
	AutoDeploy bool    `json:"auto_deploy"`
	Private    bool    `json:"private"`
	TokenHint  *string `json:"token_hint"`
	Webhook    *struct {
		URL    string `json:"url"`
		Secret string `json:"secret"`
	} `json:"webhook"`
	WebhookRegistered bool  `json:"webhook_registered"`
	CommitStatus      *bool `json:"commit_status"`
	GitAccount        *struct {
		ID       int64  `json:"id"`
		Provider string `json:"provider"`
		Login    string `json:"login"`
		Status   string `json:"status"`
	} `json:"git_account"`
	UpdatedAt string `json:"updated_at"`
}

func printPaaSRepository(r paasRepository) {
	rows := [][]string{{"Repository", printer.CleanLine(r.RepoURL)}, {"Branch", printer.CleanLine(r.Branch)},
		{"Deploy on push", yesNo(r.AutoDeploy)}}
	if r.CommitStatus != nil {
		rows = append(rows, []string{"Commit statuses", yesNo(*r.CommitStatus)})
	}
	if r.GitAccount != nil {
		rows = append(rows, []string{"Git connection", fmt.Sprintf("#%d %s %s (%s)", r.GitAccount.ID, r.GitAccount.Provider,
			printer.CleanLine(r.GitAccount.Login), r.GitAccount.Status)})
	} else {
		token := "none (public repository)"
		if r.Private {
			token = "set"
			if r.TokenHint != nil && *r.TokenHint != "" {
				token = "…" + printer.CleanLine(*r.TokenHint)
			}
		}
		rows = append(rows, []string{"Token", token})
	}
	if r.WebhookRegistered {
		rows = append(rows, []string{"Webhook", "registered on the repository by Arianet"})
	} else if r.Webhook != nil && r.Webhook.URL != "" {
		rows = append(rows, []string{"Webhook URL", printer.CleanLine(r.Webhook.URL)})
	}
	rows = append(rows, []string{"Updated", r.UpdatedAt})
	printer.New(cfg.Output).Table([]string{"Field", "Value"}, rows)
	if r.GitAccount != nil && r.GitAccount.Status != "" && r.GitAccount.Status != "active" {
		printer.Warn(fmt.Sprintf("Git connection #%d is %s: builds from git fail until it is linked again (arianet git connections connect %s) or another is set.",
			r.GitAccount.ID, r.GitAccount.Status, r.GitAccount.Provider))
	}
	if !r.WebhookRegistered && r.AutoDeploy && r.Webhook != nil && r.Webhook.URL != "" {
		printer.Info("To build on every push, add a webhook to the repository (push events):")
		printer.Info("  URL:    " + printer.CleanLine(r.Webhook.URL))
		printer.Info("  Secret: " + printer.CleanLine(r.Webhook.Secret) + "  (GitHub: content type application/json; GitLab: the secret token)")
	}
}

func (s *paas) repositoryCmd() *cobra.Command {
	var service string

	show := &cobra.Command{
		Use: "show", Aliases: []string{"get", "status"}, Short: "Show the service's repository, branch, git connection and webhook",
		Example: "  arianet paas repository show\n  arianet paas repository show --service worker -o json",
		Args:    cobra.NoArgs,
		RunE: func(cmd *cobra.Command, args []string) error {
			app, err := s.resolveApp(nil)
			if err != nil {
				return err
			}
			cc, err := s.client()
			if err != nil {
				return nil
			}
			var r *paasRepository
			raw, err := paasGet(cc, servicePath(app, service)+"/repository", nil, &r)
			if err != nil {
				return paasAPIError(err)
			}
			if jsonMode() {
				printRawJSON(raw)
				return nil
			}
			if r == nil {
				printer.EmptyState("Service "+service+" of "+app+" has no repository.",
					"arianet paas repository connect --service "+service+" --git-connection <id> --repo owner/name")
				return nil
			}
			printPaaSRepository(*r)
			return nil
		},
	}

	var (
		gitConn                          string
		repo, repoURL, branch            string
		token, tokenFile                 string
		autoDeploy, deploy, deployNoWait bool
		commitStatus                     bool
	)
	connect := &cobra.Command{
		Use:   "connect (--git-connection <id> --repo <owner/name> | --url <repository-url>) [--branch <name>]",
		Short: "Build the service from a GitHub or GitLab repository",
		Long: `Connect the service to a repository. With --git-connection (arianet git connections list) and
--repo, the service reads the repository through that account connection (yours or a shared
one) and registers the push webhook on the host itself: no token, no manual step. With --url,
a private repository needs a read token (--token-file) and the webhook printed afterwards is
added to the repository by hand. --deploy builds the branch's head now and waits until the
service runs. Needs the baas:apps:manage scope (and git:connections:use for --git-connection).`,
		Example: `  arianet paas repository connect --git-connection 17 --repo acme/shop --branch main --deploy
  arianet paas repository connect --service worker --git-connection 17 --repo acme/web/jobs
  arianet paas repository connect --url https://github.com/acme/site --branch main
  arianet paas repository connect --url https://gitlab.com/acme/api --token-file token.txt`,
		Args: cobra.NoArgs,
		RunE: func(cmd *cobra.Command, args []string) error {
			changed := cmd.Flags().Changed
			body := map[string]any{}
			switch {
			case changed("git-connection") && changed("url"):
				return errors.New("use either --git-connection with --repo, or --url, not both")
			case changed("git-connection"):
				id, err := gitConnectionID(gitConn)
				if err != nil {
					return err
				}
				if changed("token") || tokenFile != "" {
					return errors.New("--git-connection needs no token: drop --token/--token-file")
				}
				r, err := gitRepoName(repo)
				if err != nil {
					return err
				}
				body["git_account_id"] = id
				body["repo"] = r
			case changed("url"):
				if changed("repo") {
					return errors.New("--repo goes with --git-connection; with --url the URL names the repository")
				}
				u, err := url.Parse(strings.TrimSpace(repoURL))
				if err != nil || u.Scheme != "https" || u.Host == "" || u.User != nil {
					return fmt.Errorf("--url %q: expected https://<host>/<owner>/<name> without credentials", repoURL)
				}
				body["repo_url"] = u.String()
				t, err := readRepoToken(cmd, token, tokenFile, false)
				if err != nil {
					return err
				}
				if t != "" {
					body["token"] = t
				}
			default:
				return errors.New("give --git-connection <id> with --repo <owner/name> (arianet git connections list), or --url <repository-url>")
			}
			if b := strings.TrimSpace(branch); b != "" {
				body["branch"] = b
			}
			if changed("auto-deploy") {
				body["auto_deploy"] = autoDeploy
			}
			if changed("commit-status") {
				body["commit_status"] = commitStatus
			}
			app, err := s.resolveApp(nil)
			if err != nil {
				return err
			}
			cc, err := s.client()
			if err != nil {
				return err
			}
			if err := s.ensureSourceService(cc, app, service); err != nil {
				return err
			}
			var r paasRepository
			raw, err := paasSend(cc, "PUT", servicePath(app, service)+"/repository", body, &r)
			if err != nil {
				return paasAPIError(err)
			}
			if jsonMode() && !deploy {
				printRawJSON(raw)
				return nil
			}
			if !jsonMode() {
				printer.Success(fmt.Sprintf("Service %s of %s builds from %s (%s).", service, app, printer.CleanLine(r.RepoURL), printer.CleanLine(r.Branch)))
				printPaaSRepository(r)
			}
			if !deploy {
				if !jsonMode() {
					printer.Info("Build it now: arianet paas repository build --service " + service)
				}
				return nil
			}
			return s.buildFromGit(app, service, "", deployNoWait)
		},
	}
	connect.Flags().StringVar(&gitConn, "git-connection", "", "the account git connection to read the repository with (arianet git connections list)")
	connect.Flags().StringVar(&repo, "repo", "", "with --git-connection: owner/name (GitHub) or group[/subgroup]/name (GitLab)")
	connect.Flags().StringVar(&repoURL, "url", "", "the repository's https URL (without a git connection)")
	connect.Flags().StringVar(&branch, "branch", "", "the branch to build (default: the repository's default branch)")
	connect.Flags().StringVar(&tokenFile, "token-file", "", "with --url: read a token for a private repository from this file (- for stdin)")
	connect.Flags().StringVar(&token, "token", "", "with --url: the token as a value (stays in your shell's history: prefer --token-file)")
	connect.Flags().BoolVar(&autoDeploy, "auto-deploy", true, "build on every push to the branch")
	connect.Flags().BoolVar(&commitStatus, "commit-status", true, "report each build's state on its commit (arianet/<app>/<service>); --commit-status=false turns it off")
	connect.Flags().BoolVar(&deploy, "deploy", false, "build the branch's head now and wait until the service runs")
	connect.Flags().BoolVar(&deployNoWait, "no-wait", false, "with --deploy: start the build and return")

	var (
		upBranch               string
		upAutoDeploy, upStatus bool
	)
	update := &cobra.Command{
		Use:   "update [--branch <name>] [--auto-deploy=false] [--commit-status=false]",
		Short: "Change the connected repository's branch, deploy on push or commit statuses (only the flags given)",
		Long: `Change settings of the service's connected repository without connecting it again. --commit-status
(on by default) reports each git build's state on its commit with the context arianet/<app>/<service>:
pending while it builds, success once the release is live (or "Skipped" when no watched path changed),
failure when it fails or is canceled, linked to the app's deployments in the panel.`,
		Example: `  arianet paas repository update --commit-status=false
  arianet paas repository update --service api --branch release --auto-deploy=false`,
		Args: cobra.NoArgs,
		RunE: func(cmd *cobra.Command, args []string) error {
			changed := cmd.Flags().Changed
			body := map[string]any{}
			if changed("branch") {
				b := strings.TrimSpace(upBranch)
				if b == "" {
					return errors.New("--branch needs a branch name")
				}
				body["branch"] = b
			}
			if changed("auto-deploy") {
				body["auto_deploy"] = upAutoDeploy
			}
			if changed("commit-status") {
				body["commit_status"] = upStatus
			}
			if len(body) == 0 {
				return errors.New("nothing to change: give --branch, --auto-deploy or --commit-status")
			}
			app, err := s.resolveApp(nil)
			if err != nil {
				return err
			}
			cc, err := s.client()
			if err != nil {
				return nil
			}
			var r paasRepository
			raw, err := paasSend(cc, "PUT", servicePath(app, service)+"/repository", body, &r)
			if err != nil {
				return paasAPIError(err)
			}
			if jsonMode() {
				printRawJSON(raw)
				return nil
			}
			printer.Success(fmt.Sprintf("Repository of service %s of %s changed.", service, app))
			printPaaSRepository(r)
			return nil
		},
	}
	update.Flags().StringVar(&upBranch, "branch", "", "the branch to build")
	update.Flags().BoolVar(&upAutoDeploy, "auto-deploy", true, "build on every push to the branch")
	update.Flags().BoolVar(&upStatus, "commit-status", true, "report each build's state on its commit")

	var buildRef string
	var buildNoWait bool
	build := &cobra.Command{
		Use: "build [--ref <branch>]", Short: "Build the service from its repository's branch head now",
		Example: "  arianet paas repository build\n  arianet paas repository build --service web --ref feature/x --no-wait",
		Args:    cobra.NoArgs,
		RunE: func(cmd *cobra.Command, args []string) error {
			app, err := s.resolveApp(nil)
			if err != nil {
				return err
			}
			return s.buildFromGit(app, service, strings.TrimSpace(buildRef), buildNoWait)
		},
	}
	build.Flags().StringVar(&buildRef, "ref", "", "the branch to build (default: the connected branch)")
	build.Flags().BoolVar(&buildNoWait, "no-wait", false, "start the build and return")

	var yes bool
	disconnect := &cobra.Command{
		Use: "disconnect", Aliases: []string{"remove", "rm"}, Short: "Stop building the service from its repository (its releases stay)",
		Example: "  arianet paas repository disconnect --service web\n  arianet paas repository disconnect --yes",
		Args:    cobra.NoArgs,
		RunE: func(cmd *cobra.Command, args []string) error {
			app, err := s.resolveApp(nil)
			if err != nil {
				return err
			}
			if !yes && !confirm(fmt.Sprintf("Disconnect the repository of service %s of %s?", service, app)) {
				printer.Info("Cancelled.")
				return nil
			}
			cc, err := s.client()
			if err != nil {
				return nil
			}
			if _, err := paasSend(cc, "DELETE", servicePath(app, service)+"/repository", nil, nil); err != nil {
				return paasAPIError(err)
			}
			printer.Success(fmt.Sprintf("Repository of service %s of %s disconnected.", service, app))
			return nil
		},
	}
	disconnect.Flags().BoolVarP(&yes, "yes", "y", false, "skip the confirmation prompt")

	rotate := &cobra.Command{
		Use: "rotate-hook", Short: "Issue a new webhook secret (a webhook added by hand must be updated)",
		Example: "  arianet paas repository rotate-hook --service web",
		Args:    cobra.NoArgs,
		RunE: func(cmd *cobra.Command, args []string) error {
			app, err := s.resolveApp(nil)
			if err != nil {
				return err
			}
			cc, err := s.client()
			if err != nil {
				return nil
			}
			var r paasRepository
			raw, err := paasSend(cc, "POST", servicePath(app, service)+"/repository/rotate-hook", nil, &r)
			if err != nil {
				return paasAPIError(err)
			}
			if jsonMode() {
				printRawJSON(raw)
				return nil
			}
			printer.Success("New webhook secret issued.")
			printPaaSRepository(r)
			return nil
		},
	}

	g := subgroup("repository", "Build a service from a GitHub or GitLab repository (with an account git connection or a URL)",
		[]string{"repo", "git"}, show, connect, update, build, disconnect, rotate)
	g.PersistentFlags().StringVar(&service, "service", "web", "the service")
	return g
}

// buildFromGit starts a build of the service's repository and follows it.
func (s *paas) buildFromGit(app, service, ref string, noWait bool) error {
	cc, err := s.client()
	if err != nil {
		return nil
	}
	body := map[string]any{"source": "git"}
	if ref != "" {
		body["ref"] = ref
	}
	var b paasBuild
	raw, err := paasSend(cc, "POST", servicePath(app, service)+"/builds", body, &b)
	if err != nil {
		return paasAPIError(err)
	}
	if jsonMode() {
		printRawJSON(raw)
		return nil
	}
	printer.Info("Build #" + strconv.FormatInt(b.ID, 10) + " of " + service + " started from git.")
	return s.finish(cc, app, map[string]paasBuild{service: b}, noWait)
}

// ensureSourceService creates the service a repository is connected to when
// the app has none by that name (a new, empty app: connect answered "Not
// found"): a web service built from source, or a worker when the app already
// has a web service, as deploy does.
func (s *paas) ensureSourceService(cc *api.CloudClient, app, service string) error {
	var a paasApp
	if _, err := paasGet(cc, appPath(app), nil, &a); err != nil {
		return paasAPIError(err)
	}
	kind := "web"
	for _, sv := range a.Services {
		if sv.Name == service {
			return nil
		}
		if sv.Kind == "web" {
			kind = "worker"
		}
	}
	var sv paasService
	if _, err := paasSend(cc, "POST", appPath(app)+"/services", map[string]any{"name": service, "kind": kind, "build": map[string]any{"builder": "auto"}}, &sv); err != nil {
		return paasAPIError(err)
	}
	if !jsonMode() {
		printer.Success(fmt.Sprintf("Service %s (%s) created: %s, %s.", sv.Name, sv.Kind, paasCPU(sv.CPUMillis), paasMem(sv.MemoryMB)))
	}
	return nil
}
