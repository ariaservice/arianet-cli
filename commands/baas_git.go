package commands

import (
	"bufio"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"os"
	"sort"
	"strconv"
	"strings"
	"time"

	"github.com/ariaservice/arianet-cli/internal/api"
	"github.com/ariaservice/arianet-cli/internal/printer"
	"github.com/ariaservice/arianet-cli/internal/sitebundle"
	"github.com/spf13/cobra"
	"golang.org/x/term"
)

// git: deploy a project from its GitHub or GitLab repository
// (arianet-infra-tasks#1373 phases 2 and 3). The project connects one
// repository; a push to the production branch builds the site and applies
// arianet/migrations, arianet/config.toml and arianet/functions; other
// branches and pull/merge requests get previews. These commands connect,
// follow, cancel and promote those deployments.

var baasGitDeploymentCols = cols("ID", "id", "Kind", "kind", "Status", "status", "Stage", "stage", "Branch", "branch",
	"Commit", "commit.sha", "Trigger", "trigger", "PR", "pr_number", "Build s", "build_seconds", "Preview", "preview_url",
	"Created", "created_at", "Error", "error_code")

var baasGitPreviewCols = cols("Alias", "alias", "Site", "site", "URL", "url", "Branch", "branch", "PR", "pr_number",
	"Deployment", "git_deployment_id", "Updated", "updated_at")

// gitLogPoll is the pause between two reads of a running deployment's log.
var gitLogPoll = 2 * time.Second

func gitPath(id string) string { return "/projects/" + id + "/git" }

func gitDeploymentPath(id, dep string) string { return gitPath(id) + "/deployments/" + dep }

func gitDeploymentID(arg string) (string, error) {
	arg = strings.TrimSpace(arg)
	if !digitsOnly.MatchString(arg) {
		return "", fmt.Errorf("invalid deployment ID %q: expected a number (arianet baas git deployments)", arg)
	}
	return arg, nil
}

// ─── the repository token ────────────────────────────────────────────────────

// readRepoToken is the repository token from --token-file (a file, or - for
// stdin), --token (kept in the shell's history: discouraged) or, on a
// terminal, a hidden prompt. "" with required false: no new token.
func readRepoToken(cmd *cobra.Command, token, tokenFile string, required bool) (string, error) {
	given := cmd.Flags().Changed("token")
	if given && tokenFile != "" {
		return "", fmt.Errorf("use either --token or --token-file, not both")
	}
	var raw string
	switch {
	case tokenFile == "-":
		b, err := io.ReadAll(io.LimitReader(os.Stdin, 64<<10))
		if err != nil {
			return "", fmt.Errorf("cannot read the token from stdin: %w", err)
		}
		raw = string(b)
	case tokenFile != "":
		b, err := os.ReadFile(tokenFile)
		if err != nil {
			return "", err
		}
		raw = string(b)
	case given:
		fmt.Fprintln(os.Stderr, "Warning: --token stays in your shell's history; prefer --token-file <file> or --token-file - (stdin).")
		raw = token
	case !required:
		return "", nil
	case term.IsTerminal(int(os.Stdin.Fd())):
		fmt.Fprint(os.Stderr, "Repository token (not shown): ")
		raw = readSecret(bufio.NewReader(os.Stdin))
	default:
		return "", fmt.Errorf("the repository token is required: --token-file <file>, or --token-file - to read it from stdin")
	}
	raw = strings.TrimSpace(raw)
	if raw == "" {
		return "", fmt.Errorf("the repository token is empty")
	}
	if strings.ContainsAny(raw, " \t\r\n") {
		return "", fmt.Errorf("the repository token must be one line without spaces")
	}
	return raw, nil
}

// ─── connect and update ──────────────────────────────────────────────────────

// gitConnFlags are the settings of connect and update.
type gitConnFlags struct {
	provider, baseURL, repo, token, tokenFile         string
	gitConnection                                     string
	productionBranch, rootDir                         string
	site, installCommand, buildCommand, outputDir, pm string
	serverPreset, startEntry                          string
	env                                               []string
	noSite, previews                                  bool
	functionsDir, migrationsDir, configPath           string
}

func (f *gitConnFlags) add(cmd *cobra.Command, connect bool) {
	fl := cmd.Flags()
	providerUsage := "github or gitlab"
	if connect {
		providerUsage += " (required)"
	}
	fl.StringVar(&f.provider, "provider", "", providerUsage)
	fl.StringVar(&f.baseURL, "base-url", "", "the git host's API (empty: https://api.github.com or https://gitlab.com; GitHub Enterprise .../api/v3 or a self-hosted GitLab)")
	fl.StringVar(&f.repo, "repo", "", "owner/name (GitHub) or group[/subgroup]/name (GitLab)")
	fl.StringVar(&f.tokenFile, "token-file", "", "read the repository token from this file (- for stdin)")
	fl.StringVar(&f.token, "token", "", "the repository token as a value (stays in your shell's history: prefer --token-file)")
	fl.StringVar(&f.gitConnection, "git-connection", "", "deploy with this account git connection instead of a token (arianet git connections list)")
	fl.StringVar(&f.productionBranch, "production-branch", "", "pushes to this branch deploy production (empty: the repository's default branch)")
	fl.StringVar(&f.rootDir, "root-dir", "", "the app's directory in the repository (a monorepo); every path below is relative to it")
	fl.StringVar(&f.site, "site", "", "build a site and deploy it to this site (made when missing)")
	fl.StringVar(&f.installCommand, "install-command", "", "the site's install command (empty: from the lock file, e.g. npm ci)")
	fl.StringVar(&f.buildCommand, "build-command", "", "the site's build command (empty: <package manager> run build when package.json has one)")
	fl.StringVar(&f.outputDir, "output-dir", "", "the build's output directory (empty: the first of dist, build, out, public)")
	fl.StringVar(&f.pm, "package-manager", "", "auto, npm, pnpm or yarn (auto: from the lock file)")
	fl.StringVar(&f.serverPreset, "server-preset", "", "the site's server (server-side rendering; the site runs as runtime node): next-server, nuxt-server, sveltekit-node, astro-node or node; static for files only")
	fl.StringVar(&f.startEntry, "start-entry", "", "the file node starts with --server-preset node, relative to --root-dir (e.g. server.mjs)")
	fl.StringArrayVar(&f.env, "env", nil, "a build environment variable NAME=VALUE, not secret (repeatable; replaces the list)")
	fl.BoolVar(&f.noSite, "no-site", false, "build no site: deploy the backend only")
	fl.StringVar(&f.functionsDir, "functions-dir", "", "the functions directory (default arianet/functions)")
	fl.StringVar(&f.migrationsDir, "migrations-dir", "", "the migrations directory (default arianet/migrations)")
	fl.StringVar(&f.configPath, "config-path", "", "the config file (default arianet/config.toml)")
	fl.BoolVar(&f.previews, "previews", true, "other branches and pull/merge requests get preview deployments")
}

var gitSiteFlags = []string{"install-command", "build-command", "output-dir", "package-manager", "env", "server-preset", "start-entry"}

// body is the PUT /git body of the flags given; current is the connection
// (nil when connecting), for the site settings a change keeps.
func (f *gitConnFlags) body(cmd *cobra.Command, current map[string]any) (map[string]any, error) {
	changed := cmd.Flags().Changed
	body := map[string]any{}
	if changed("provider") {
		p := strings.ToLower(strings.TrimSpace(f.provider))
		if p != "github" && p != "gitlab" {
			return nil, fmt.Errorf("--provider is github or gitlab, not %q", f.provider)
		}
		body["provider"] = p
	}
	if changed("repo") {
		r := strings.Trim(strings.TrimSpace(f.repo), "/")
		if !strings.Contains(r, "/") || strings.ContainsAny(r, " \\?#") {
			return nil, fmt.Errorf("--repo %q: expected owner/name (GitHub) or group/name (GitLab)", f.repo)
		}
		body["repo"] = r
	}
	for flag, field := range map[string]string{"base-url": "base_url", "production-branch": "production_branch", "root-dir": "root_dir",
		"functions-dir": "functions_dir", "migrations-dir": "migrations_dir", "config-path": "config_path"} {
		if !changed(flag) {
			continue
		}
		v, _ := cmd.Flags().GetString(flag)
		v = strings.TrimSpace(v)
		if flag != "base-url" && (strings.HasPrefix(v, "/") || strings.Contains("/"+v+"/", "/../")) {
			return nil, fmt.Errorf("--%s %q: a path inside the repository (no leading / and no ..)", flag, v)
		}
		body[field] = v
	}
	if changed("previews") {
		body["previews"] = f.previews
	}
	if changed("git-connection") {
		if changed("token") || f.tokenFile != "" {
			return nil, fmt.Errorf("use either --git-connection or a token (--token-file), not both")
		}
		id, err := gitConnectionID(f.gitConnection)
		if err != nil {
			return nil, err
		}
		body["git_account_id"] = id
	}

	siteChanged := changed("site")
	for _, fl := range gitSiteFlags {
		siteChanged = siteChanged || changed(fl)
	}
	if f.noSite && siteChanged {
		return nil, fmt.Errorf("--no-site cannot be combined with --site or the site's build flags")
	}
	if f.noSite {
		body["no_site"] = true
	}
	if siteChanged {
		site := map[string]any{}
		if cur, ok := current["site"].(map[string]any); ok {
			for _, k := range []string{"name", "install_command", "build_command", "output_dir", "package_manager", "env", "server_preset", "start_entry"} {
				if v, ok := cur[k]; ok && v != nil {
					site[k] = v
				}
			}
		}
		if changed("site") {
			name, err := checkSiteName(f.site)
			if err != nil {
				return nil, err
			}
			site["name"] = name
		}
		if site["name"] == nil || site["name"] == "" {
			return nil, fmt.Errorf("--site is required with the site's build flags: the connection builds no site yet")
		}
		if changed("install-command") {
			site["install_command"] = f.installCommand
		}
		if changed("build-command") {
			site["build_command"] = f.buildCommand
		}
		if changed("output-dir") {
			site["output_dir"] = strings.TrimSpace(f.outputDir)
		}
		if changed("package-manager") {
			pm := strings.ToLower(strings.TrimSpace(f.pm))
			switch pm {
			case "", "auto", "npm", "pnpm", "yarn":
			default:
				return nil, fmt.Errorf("--package-manager is auto, npm, pnpm or yarn, not %q", f.pm)
			}
			if pm == "" {
				pm = "auto"
			}
			site["package_manager"] = pm
		}
		if changed("server-preset") {
			preset := strings.ToLower(strings.TrimSpace(f.serverPreset))
			if preset != "" && preset != "static" && !sitebundle.ValidPreset(preset) {
				return nil, fmt.Errorf("--server-preset is static or one of %s, not %q", strings.Join(sitebundle.Presets, ", "), f.serverPreset)
			}
			if preset == "" {
				preset = "static"
			}
			site["server_preset"] = preset
			if preset != "node" && !changed("start-entry") {
				delete(site, "start_entry")
			}
		}
		if changed("start-entry") {
			entry := strings.TrimSpace(f.startEntry)
			if entry != "" {
				if err := sitebundle.ValidEntry(entry); err != nil {
					return nil, fmt.Errorf("--start-entry: %w", err)
				}
			}
			site["start_entry"] = entry
		}
		if site["server_preset"] == "node" && (site["start_entry"] == nil || site["start_entry"] == "") {
			return nil, fmt.Errorf("--server-preset node needs --start-entry: the file node starts (e.g. server.mjs)")
		}
		if changed("env") {
			env := map[string]string{}
			for _, kv := range f.env {
				k, v, ok := strings.Cut(kv, "=")
				k = strings.TrimSpace(k)
				if !ok || k == "" {
					return nil, fmt.Errorf("--env %q: expected NAME=VALUE", kv)
				}
				env[k] = v
			}
			site["env"] = env
		}
		body["site"] = site
	}
	return body, nil
}

func (p *product) baasGitConnectCmd() *cobra.Command {
	var f gitConnFlags
	cmd := &cobra.Command{
		Use:   "connect [project-id] --repo <owner/name> (--git-connection <id> | --provider github|gitlab --token-file <file>)",
		Short: "Connect a GitHub or GitLab repository: pushes deploy the project",
		Long: `Connect the project to one repository. With --git-connection <id> the project deploys through a
GitHub or GitLab identity linked to the account once (arianet git connections list; yours or a
shared one; the provider comes from it) and no token is needed. Otherwise a repository token is
checked against the repository and the production branch, a webhook (push and pull/merge request events) is registered on the
repository, and from then on every push to the production branch deploys production and every
other branch and pull/merge request a preview. The token is stored sealed and never shown again
(only its last characters).

The repository token:
  GitHub   a fine-grained personal access token for this repository only, with
           Contents: read, Webhooks: read and write, Commit statuses: read and write.
  GitLab   a project access token with the scopes api and read_repository, role Maintainer.

Give it with --token-file <file> or --token-file - (stdin); on a terminal without either you are
asked for it. --token <value> works too but stays in your shell's history. When the account has
exactly one usable connection for the provider it is named, never picked without --git-connection.

Without --site, a repository that is empty or has web content (index.html, package.json, public/,
dist/) gets the project's only site, else one named after the repository; --no-site builds none
(the backend only: migrations, config, functions). index.html without package.json is a static
site: its output directory is the root (--output-dir .). --server-preset builds the site's own
Node.js server (server-side rendering: next-server for Next.js output: "standalone", nuxt-server,
sveltekit-node, astro-node, or node with --start-entry) on plans that include site servers.
Deploys act with your permissions on the project at the time you connect.
Needs the baas:git:manage scope (and git:connections:use with --git-connection).`,
		Example: `  arianet baas git connect --git-connection 17 --repo acme/shop --site shop
  arianet baas git connect --provider github --repo acme/shop --token-file ~/.secrets/shop-token --site shop
  pass show shop/gitlab | arianet baas git connect 12 --provider gitlab --repo acme/web/shop --token-file - \
      --production-branch main --site shop --build-command "pnpm build" --output-dir dist
  arianet baas git connect --provider github --repo acme/api --token-file token.txt --previews=false
  arianet baas git connect --provider gitlab --repo acme/web --token-file token.txt --site web --server-preset next-server`,
		Args: projectArgsRange(0, 0),
		RunE: func(cmd *cobra.Command, args []string) error {
			args, err := withProject(args, 0, 0)
			if err != nil {
				return err
			}
			changed := cmd.Flags().Changed
			if !changed("repo") || (!changed("provider") && !changed("git-connection")) {
				return fmt.Errorf("--repo is required, with --provider (a token) or --git-connection (an account git connection)")
			}
			body, err := f.body(cmd, nil)
			if err != nil {
				return err
			}
			if id, ok := body["git_account_id"].(int64); ok {
				cc := p.client()
				if cc == nil {
					return nil
				}
				conn, err := findGitConnection(cc, id)
				if err != nil {
					return paasAPIError(err)
				}
				if prov, ok := body["provider"].(string); ok && prov != conn.Provider {
					return fmt.Errorf("git connection #%d is a %s connection, not %s", id, conn.Provider, prov)
				}
				body["provider"] = conn.Provider
				if conn.Status != "active" {
					printer.Warn(fmt.Sprintf("Git connection #%d is %s: link it again first (arianet git connections connect %s).", id, conn.Status, conn.Provider))
				}
				return p.putGit(args[0], body, "Connected")
			}
			if !changed("token") && f.tokenFile == "" {
				p.suggestGitConnection(body["provider"].(string))
			}
			token, err := readRepoToken(cmd, f.token, f.tokenFile, true)
			if err != nil {
				return err
			}
			body["token"] = token
			return p.putGit(args[0], body, "Connected")
		},
	}
	f.add(cmd, true)
	return cmd
}

func (p *product) baasGitUpdateCmd() *cobra.Command {
	var f gitConnFlags
	cmd := &cobra.Command{
		Use:   "update [project-id]",
		Short: "Change the connection: branch, paths, site build settings, previews or the token",
		Long: `Change only the settings given; the rest stays. A new repository or host needs a new token
(--token-file) or --git-connection and moves the webhook; a new token alone keeps it, and
--git-connection <id> switches to deploying with that account connection. The site's build flags change
the connected site's settings (--env replaces the whole list); --no-site stops building a site.
Needs the baas:git:manage scope.`,
		Example: `  arianet baas git update --production-branch release
  arianet baas git update 12 --build-command "npm run build:prod" --env API_BASE=https://api.example.com
  arianet baas git update --token-file new-token.txt
  arianet baas git update --git-connection 17
  arianet baas git update --previews=false
  arianet baas git update --server-preset nuxt-server        # build and run the site's own server (runtime node)
  arianet baas git update --server-preset node --start-entry server.mjs`,
		Args: projectArgsRange(0, 0),
		RunE: func(cmd *cobra.Command, args []string) error {
			args, err := withProject(args, 0, 0)
			if err != nil {
				return err
			}
			var current map[string]any
			siteFlag := false
			for _, fl := range gitSiteFlags {
				siteFlag = siteFlag || cmd.Flags().Changed(fl)
			}
			if siteFlag && !cmd.Flags().Changed("site") {
				data, ok := p.fetchData(gitPath(args[0]), nil)
				if !ok {
					return nil
				}
				current, _ = data.(map[string]any)
				if current == nil {
					return fmt.Errorf("project #%s has no connected repository: arianet baas git connect", args[0])
				}
			}
			body, err := f.body(cmd, current)
			if err != nil {
				return err
			}
			token, err := readRepoToken(cmd, f.token, f.tokenFile, false)
			if err != nil {
				return err
			}
			if token != "" {
				body["token"] = token
			}
			if len(body) == 0 {
				return fmt.Errorf("nothing to change: give at least one setting (arianet baas git update --help)")
			}
			return p.putGit(args[0], body, "Updated")
		},
	}
	f.add(cmd, false)
	return cmd
}

// suggestGitConnection names the account's only usable connection of the
// provider when a token is about to be asked for: it is never picked
// without --git-connection.
func (p *product) suggestGitConnection(provider string) {
	cc := p.client()
	if cc == nil {
		return
	}
	list, _, err := listGitConnections(cc)
	if err != nil {
		return
	}
	if usable := usableGitConnections(list, provider); len(usable) == 1 {
		c := usable[0]
		fmt.Fprintf(os.Stderr, "Your account has a %s connection, #%d (%s): add --git-connection %d to deploy with it instead of a token.\n",
			provider, c.ID, printer.CleanLine(c.Login), c.ID)
	}
}

func (p *product) putGit(id string, body map[string]any, verb string) error {
	cc := p.client()
	if cc == nil {
		return nil
	}
	var raw json.RawMessage
	if err := cc.Put(gitPath(id), body, &raw); err != nil {
		handleAPIError(err)
		return nil
	}
	if jsonMode() {
		printRawJSON(raw)
		return nil
	}
	obj, err := decodeObject(raw)
	if err != nil {
		return err
	}
	data, _ := obj["data"].(map[string]any)
	printer.Success(fmt.Sprintf("%s %s (%s).", verb, str(data["repo"]), str(data["provider"])))
	renderGitConnection(printer.New(cfg.Output), data)
	return nil
}

// ─── status ──────────────────────────────────────────────────────────────────

func renderGitConnection(p *printer.Printer, data map[string]any) {
	printFields(p, data, cols("Provider", "provider", "Repository", "repo", "Auth", "auth", "Git connection", "git_account.id",
		"Git login", "git_account.login", "API", "base_url", "Production branch", "production_branch",
		"Root directory", "root_dir", "Site", "site.name", "Site URL", "site.url", "Install command", "site.install_command",
		"Build command", "site.build_command", "Output directory", "site.output_dir", "Package manager", "site.package_manager",
		"Server preset", "site.server_preset", "Start entry", "site.start_entry", "Build env", "site.env", "Functions", "functions_dir", "Migrations", "migrations_dir", "Config", "config_path",
		"Previews", "previews", "Status", "status", "Last error", "last_error", "Token", "token_hint",
		"Webhook", "webhook.url", "Webhook registered", "webhook.registered", "Deploys may", "permissions", "Connected", "created_at",
		"Updated", "updated_at"))
	if data["status"] == "unlinked" {
		printer.Info("The git connection this repository deployed with was removed: pick another one, arianet baas git update --git-connection <id> (arianet git connections list)")
	}
	if wh, _ := data["webhook"].(map[string]any); wh != nil && wh["registered"] == false {
		printer.Info("The webhook is not registered: pushes do not deploy. Check the token's webhook permission, then: arianet baas git update --token-file <file>")
	}
}

func renderGitStatus(p *printer.Printer, obj map[string]any) {
	if enabled, ok := obj["enabled"].(bool); ok && !enabled {
		printer.Info("Git deployments are not available in this region yet.")
		return
	}
	data, _ := obj["data"].(map[string]any)
	if data == nil {
		printer.Info("No repository connected: arianet baas git connect --git-connection <id> --repo owner/name (arianet git connections list)")
	} else {
		renderGitConnection(p, data)
	}
	if builds, ok := obj["builds"].(bool); ok && !builds {
		printer.Info("Site builds do not run in this region yet: deployments apply the backend only.")
	}
	limits, _ := obj["limits"].(map[string]any)
	usage, _ := obj["usage"].(map[string]any)
	if limits == nil {
		return
	}
	n := func(m map[string]any, k string) int64 { v, _ := strconv.ParseInt(cell(m[k]), 10, 64); return v }
	minutes := n(limits, "build_minutes_month")
	used := float64(n(usage, "build_seconds_month")) / 60
	over := "overage is metered"
	if limits["hard"] == true {
		over = "builds stop when they are used up"
	}
	printer.Info(fmt.Sprintf("Build minutes this month %.1f of %d (%s); %d build(s) at once, %d min each, %.1f vCPU / %d MiB; %d preview(s) per site",
		used, minutes, over, n(limits, "max_concurrent"), n(limits, "timeout_seconds")/60, float64(n(limits, "cpu_millis"))/1000,
		n(limits, "memory_mb"), n(limits, "max_previews")))
}

// ─── deployments ─────────────────────────────────────────────────────────────

func renderGitDeployment(p *printer.Printer, obj map[string]any) {
	d, _ := obj["data"].(map[string]any)
	if d == nil {
		d = obj
	}
	printFields(p, d, cols("ID", "id", "Kind", "kind", "Status", "status", "Stage", "stage", "Branch", "branch", "Commit", "commit.sha",
		"Message", "commit.message", "Author", "commit.author", "PR", "pr_number", "Trigger", "trigger", "Site", "site",
		"Site deployment", "site_deployment_id", "Preview", "preview_url", "Build seconds", "build_seconds", "Cancel requested", "cancel_requested",
		"Created", "created_at", "Started", "started_at", "Finished", "finished_at", "Error code", "error_code", "Error", "error",
		"Console", "console_url"))
	steps, _ := d["steps"].(map[string]any)
	if len(steps) == 0 {
		return
	}
	names := make([]string, 0, len(steps))
	for k := range steps {
		names = append(names, k)
	}
	order := map[string]int{"source": 0, "check": 1, "build": 2, "migrations": 3, "config": 4, "functions": 5, "site": 6, "rolled_back": 7}
	sort.Slice(names, func(i, j int) bool {
		oi, iok := order[names[i]]
		oj, jok := order[names[j]]
		if iok != jok {
			return iok
		}
		if oi != oj {
			return oi < oj
		}
		return names[i] < names[j]
	})
	rows := make([][]string, 0, len(names))
	for _, k := range names {
		v := steps[k]
		text := cell(v)
		if _, isMap := v.(map[string]any); isMap {
			b, _ := json.Marshal(v)
			text = string(b)
		}
		rows = append(rows, []string{k, printer.CleanLine(text)})
	}
	p.TableAdvanced("Steps", []string{"Step", "Result"}, rows)
}

// gitDeploymentState is what follow needs of a deployment.
type gitDeploymentState struct {
	ID        int64   `json:"id"`
	Kind      string  `json:"kind"`
	Status    string  `json:"status"`
	Branch    string  `json:"branch"`
	Preview   *string `json:"preview_url"`
	ErrorCode *string `json:"error_code"`
	Error     *string `json:"error"`
	// Warnings: what a ready deployment did not do (no_site: no site was
	// built), never a plain success (#1497).
	Warnings []struct {
		Code    string `json:"code"`
		Message string `json:"message"`
	} `json:"warnings"`
}

func gitFinished(status string) bool {
	switch status {
	case "ready", "failed", "canceled", "superseded":
		return true
	}
	return false
}

// gitLogChunk is GET .../logs.
type gitLogChunk struct {
	Text       string `json:"text"`
	Offset     int64  `json:"offset"`
	NextOffset int64  `json:"next_offset"`
	Reset      bool   `json:"reset"`
	Truncated  bool   `json:"truncated"`
	Done       bool   `json:"done"`
}

// streamGitLogs writes the deployment's log to w from offset 0: with follow
// it reads again from next_offset until the log is done; without, until a
// read brings nothing new. A reset (the stored log was cut) starts over
// from the beginning the answer carries.
func streamGitLogs(cc *api.CloudClient, id, dep string, follow bool, w io.Writer) error {
	var offset int64
	for {
		var out struct {
			Data gitLogChunk `json:"data"`
		}
		q := url.Values{"offset": {strconv.FormatInt(offset, 10)}}
		if err := cc.Get(gitDeploymentPath(id, dep)+"/logs", q, &out); err != nil {
			return err
		}
		c := out.Data
		if c.Reset && offset > 0 {
			fmt.Fprintln(os.Stderr, "-- the log was cut; reading it again from its start --")
		}
		if c.Text != "" {
			_, _ = io.WriteString(w, c.Text)
		}
		advanced := c.NextOffset != offset
		offset = c.NextOffset
		if c.Done {
			if c.Truncated {
				fmt.Fprintln(os.Stderr, "-- the log was cut in the middle (its beginning and end are kept) --")
			}
			return nil
		}
		if !follow && (!advanced || c.Text == "") {
			return nil
		}
		if c.Text == "" {
			time.Sleep(gitLogPoll)
		}
	}
}

// followGitDeployment streams the log, then reports how the deployment
// ended; a failed or canceled one is an error (a non-zero exit for CI).
func followGitDeployment(cc *api.CloudClient, id, dep string) error {
	if err := streamGitLogs(cc, id, dep, true, os.Stdout); err != nil {
		return err
	}
	var st struct {
		Data gitDeploymentState `json:"data"`
	}
	for {
		if err := cc.Get(gitDeploymentPath(id, dep), nil, &st); err != nil {
			return err
		}
		if gitFinished(st.Data.Status) {
			break
		}
		time.Sleep(gitLogPoll)
	}
	d := st.Data
	switch d.Status {
	case "ready":
		msg := fmt.Sprintf("Deployment #%d (%s of %s) is ready.", d.ID, d.Kind, d.Branch)
		if len(d.Warnings) > 0 {
			printer.Warn(msg + " With a warning:")
			for _, w := range d.Warnings {
				printer.Warn(printer.CleanLine(w.Message))
			}
			return nil
		}
		printer.Success(msg)
		if d.Preview != nil && *d.Preview != "" {
			fmt.Println(printer.CleanLine(*d.Preview))
		}
		return nil
	case "superseded":
		printer.Info(fmt.Sprintf("Deployment #%d was superseded by a newer commit of %s.", d.ID, d.Branch))
		return nil
	}
	reason := d.Status
	if d.ErrorCode != nil && *d.ErrorCode != "" {
		reason += ": " + *d.ErrorCode
	}
	if d.Error != nil && *d.Error != "" {
		reason += ": " + *d.Error
	}
	return fmt.Errorf("deployment #%d %s", d.ID, printer.CleanLine(reason))
}

func (p *product) baasGitDeployCmd() *cobra.Command {
	var branch string
	var follow bool
	cmd := &cobra.Command{
		Use:   "deploy [project-id] [--branch <name>]",
		Short: "Deploy a branch's head now (default: the production branch)",
		Long: `Queue a deployment of a branch's latest commit: the production branch deploys production, any
other branch a preview (previews on). --follow prints the log as it is written and exits non-zero
when the deployment fails. Needs the baas:git:manage scope.`,
		Example: `  arianet baas git deploy
  arianet baas git deploy --branch feature/checkout --follow
  arianet baas git deploy 12 -o json`,
		Args: projectArgsRange(0, 0),
		RunE: func(cmd *cobra.Command, args []string) error {
			args, err := withProject(args, 0, 0)
			if err != nil {
				return err
			}
			cc := p.client()
			if cc == nil {
				return nil
			}
			var body any
			if b := strings.TrimSpace(branch); b != "" {
				body = map[string]string{"branch": b}
			}
			return p.startGitDeployment(cc, args[0], gitPath(args[0])+"/deployments", body, follow, "Queued")
		},
	}
	cmd.Flags().StringVar(&branch, "branch", "", "the branch to deploy (default: the production branch)")
	cmd.Flags().BoolVarP(&follow, "follow", "f", false, "print the log until the deployment ends")
	return cmd
}

// startGitDeployment POSTs path (a new deployment answers 202) and prints
// it, or follows it.
func (p *product) startGitDeployment(cc *api.CloudClient, id, path string, body any, follow bool, verb string) error {
	var raw json.RawMessage
	if err := cc.Post(path, body, &raw); err != nil {
		handleAPIError(err)
		return nil
	}
	if jsonMode() && !follow {
		printRawJSON(raw)
		return nil
	}
	var out struct {
		Data gitDeploymentState `json:"data"`
	}
	if err := json.Unmarshal(raw, &out); err != nil {
		return fmt.Errorf("decode response: %w", err)
	}
	d := out.Data
	dep := strconv.FormatInt(d.ID, 10)
	printer.Success(fmt.Sprintf("%s deployment #%d (%s of %s).", verb, d.ID, d.Kind, d.Branch))
	if !follow {
		printer.Info(fmt.Sprintf("Follow it: arianet baas git logs %s %s --follow", id, dep))
		return nil
	}
	if err := followGitDeployment(cc, id, dep); err != nil {
		return siteErr(err)
	}
	return nil
}

func (p *product) baasGitDeploymentCmd() *cobra.Command {
	return &cobra.Command{
		Use:     "deployment [project-id] <deployment-id>",
		Aliases: []string{"get-deployment"},
		Short:   "Show one deployment with what each step did",
		Example: "  arianet baas git deployment 31\n  arianet baas git deployment 12 31 -o json",
		Args:    projectArgsRange(1, 1),
		RunE: func(cmd *cobra.Command, args []string) error {
			args, err := withProject(args, 1, 1)
			if err != nil {
				return err
			}
			dep, err := gitDeploymentID(args[1])
			if err != nil {
				return err
			}
			cc := p.client()
			if cc == nil {
				return nil
			}
			var raw json.RawMessage
			if err := cc.Get(gitDeploymentPath(args[0], dep), nil, &raw); err != nil {
				handleAPIError(err)
				return nil
			}
			if jsonMode() {
				printRawJSON(raw)
				return nil
			}
			obj, err := decodeObject(raw)
			if err != nil {
				return err
			}
			renderGitDeployment(printer.New(cfg.Output), obj)
			return nil
		},
	}
}

func (p *product) baasGitLogsCmd() *cobra.Command {
	var follow bool
	cmd := &cobra.Command{
		Use:   "logs [project-id] <deployment-id>",
		Short: "Print a deployment's log: the pipeline's steps and the build's output",
		Long: `Print the deployment's log (credentials are removed by the service). --follow keeps reading
until the deployment ends and exits non-zero when it failed.`,
		Example: "  arianet baas git logs 31\n  arianet baas git logs 12 31 --follow",
		Args:    projectArgsRange(1, 1),
		RunE: func(cmd *cobra.Command, args []string) error {
			args, err := withProject(args, 1, 1)
			if err != nil {
				return err
			}
			dep, err := gitDeploymentID(args[1])
			if err != nil {
				return err
			}
			cc := p.client()
			if cc == nil {
				return nil
			}
			if follow {
				return siteErr(followGitDeployment(cc, args[0], dep))
			}
			return siteErr(streamGitLogs(cc, args[0], dep, false, os.Stdout))
		},
	}
	cmd.Flags().BoolVarP(&follow, "follow", "f", false, "keep printing until the deployment ends")
	return cmd
}

// gitDeploymentAction is redeploy, cancel or promote of one deployment.
func (p *product) gitDeploymentAction(use, short, long, example, action, confirmText, verb string, starts bool) *cobra.Command {
	var yes, follow bool
	cmd := &cobra.Command{
		Use:     use,
		Short:   short,
		Long:    long,
		Example: example,
		Args:    projectArgsRange(1, 1),
		RunE: func(cmd *cobra.Command, args []string) error {
			args, err := withProject(args, 1, 1)
			if err != nil {
				return err
			}
			dep, err := gitDeploymentID(args[1])
			if err != nil {
				return err
			}
			if confirmText != "" && !yes && !confirm(fmt.Sprintf(confirmText, dep, args[0])) {
				printer.Info("Cancelled.")
				return nil
			}
			cc := p.client()
			if cc == nil {
				return nil
			}
			path := gitDeploymentPath(args[0], dep) + "/" + action
			if starts {
				return p.startGitDeployment(cc, args[0], path, nil, follow, verb)
			}
			var raw json.RawMessage
			if err := cc.Post(path, nil, &raw); err != nil {
				handleAPIError(err)
				return nil
			}
			if jsonMode() {
				printRawJSON(raw)
				return nil
			}
			var out struct {
				Data struct {
					gitDeploymentState
					CancelRequested bool `json:"cancel_requested"`
				} `json:"data"`
			}
			_ = json.Unmarshal(raw, &out)
			if out.Data.Status == "canceled" {
				printer.Success(fmt.Sprintf("Deployment #%s canceled.", dep))
			} else {
				printer.Success(fmt.Sprintf("Deployment #%s is being canceled: it stops at its next step; the project keeps what it had.", dep))
			}
			return nil
		},
	}
	if confirmText != "" {
		cmd.Flags().BoolVarP(&yes, "yes", "y", false, "skip the confirmation prompt")
	}
	if starts {
		cmd.Flags().BoolVarP(&follow, "follow", "f", false, "print the new deployment's log until it ends")
	}
	return cmd
}

func (p *product) baasGitPreviewsCmd() *cobra.Command {
	list := p.command(endpoint{use: "previews <project-id>", aliases: []string{"preview"}, short: "List the previews: one hostname per branch or pull/merge request (rm is a subcommand)",
		method: http.MethodGet, path: "/projects/{0}/git/previews", nargs: 1, cols: baasGitPreviewCols,
		example: "  arianet baas git previews\n  arianet baas git previews 12 -o json"})
	list.Args = projectArgsRange(0, 0)
	list.AddCommand(p.command(endpoint{use: "rm <project-id> <alias>", aliases: []string{"delete"},
		short:  "Remove a preview (the branch's next push makes it again)",
		method: http.MethodDelete, path: "/projects/{0}/git/previews/{1}", nargs: 2,
		confirm: "Remove preview {1} of project #{0}?", done: "Preview {1} removed.",
		example: "  arianet baas git previews rm feature-checkout\n  arianet baas git previews rm 12 feature-checkout --yes"}))
	return list
}

func (p *product) baasGitTemplateCmd() *cobra.Command {
	var apply, yes bool
	cmd := &cobra.Command{
		Use:   "template [project-id] [--apply]",
		Short: "Show (or add with --apply) the Arianet template files the connected repository lacks",
		Long: `The Arianet template is the layout a deploy reads: arianet/README.md, arianet/config.toml, an example
migration in arianet/migrations/, arianet/functions/hello/index.ts, and index.html when the app has no
site. Without --apply this lists what it would add. --apply commits the missing files straight onto
the production branch in one commit (that push deploys); files that exist are never touched. It needs
write access to the repository (GitHub: the Arianet app's Contents read and write). Needs the
baas:git:manage scope (--apply).`,
		Example: "  arianet baas git template\n  arianet baas git template 12 --apply --yes",
		Args:    projectArgsRange(0, 0),
		RunE: func(cmd *cobra.Command, args []string) error {
			args, err := withProject(args, 0, 0)
			if err != nil {
				return err
			}
			cc := p.client()
			if cc == nil {
				return nil
			}
			var out struct {
				Template struct {
					Needed bool     `json:"needed"`
					Branch string   `json:"branch"`
					Add    []string `json:"add"`
					Keep   []string `json:"keep"`
					Commit *string  `json:"commit"`
				} `json:"template"`
			}
			var raw json.RawMessage
			if err := cc.Get(gitPath(args[0])+"/template", nil, &raw); err != nil {
				handleAPIError(err)
				return nil
			}
			_ = json.Unmarshal(raw, &out)
			t := out.Template
			if !apply {
				if jsonMode() {
					printRawJSON(raw)
					return nil
				}
				if len(t.Add) == 0 {
					printer.Success("The repository has every template file.")
					return nil
				}
				fmt.Printf("The template would add to %s:\n", t.Branch)
				for _, f := range t.Add {
					fmt.Println("  " + f)
				}
				if len(t.Keep) > 0 {
					fmt.Println("Kept as they are: " + strings.Join(t.Keep, ", "))
				}
				printer.Info("Add them: arianet baas git template " + args[0] + " --apply")
				return nil
			}
			if len(t.Add) == 0 {
				printer.Success("Nothing to add: the repository has every template file.")
				return nil
			}
			if !yes && !confirm(fmt.Sprintf("Commit %d file(s) (%s) onto %s of the connected repository?", len(t.Add), strings.Join(t.Add, ", "), t.Branch)) {
				printer.Info("Cancelled.")
				return nil
			}
			if err := cc.Post(gitPath(args[0])+"/template", map[string]any{}, &raw); err != nil {
				handleAPIError(err)
				return nil
			}
			if jsonMode() {
				printRawJSON(raw)
				return nil
			}
			_ = json.Unmarshal(raw, &out)
			commit := ""
			if out.Template.Commit != nil {
				commit = " (commit " + printer.CleanLine(*out.Template.Commit) + ")"
			}
			printer.Success(fmt.Sprintf("Added %d file(s) to %s%s: %s", len(out.Template.Add), out.Template.Branch, commit, strings.Join(out.Template.Add, ", ")))
			return nil
		},
	}
	cmd.Flags().BoolVar(&apply, "apply", false, "commit the missing files onto the production branch")
	cmd.Flags().BoolVarP(&yes, "yes", "y", false, "skip the confirmation prompt")
	return cmd
}

func (p *product) baasGitCmd() *cobra.Command {
	cmd := subgroup("git", "Deploy from a GitHub or GitLab repository: connect, deployments, logs, previews, promote", nil,
		p.baasGitConnectCmd(),
		p.command(endpoint{use: "status <project-id>", aliases: []string{"get", "show"}, short: "Show the connected repository, its webhook and this month's build minutes",
			method: http.MethodGet, path: "/projects/{0}/git", nargs: 1, render: renderGitStatus,
			example: "  arianet baas git status\n  arianet baas git status 12 -o json"}),
		p.baasGitUpdateCmd(),
		p.baasGitTemplateCmd(),
		p.command(endpoint{use: "disconnect <project-id>", short: "Disconnect the repository: its webhook is removed, queued deployments canceled, previews removed",
			method: http.MethodDelete, path: "/projects/{0}/git", nargs: 1,
			confirm: "Disconnect the repository of project #{0}? Its webhook is removed, queued deployments are canceled and its previews removed (the history stays).",
			done:    "Repository of project #{0} disconnected.",
			example: "  arianet baas git disconnect\n  arianet baas git disconnect 12 --yes"}),
		p.baasGitDeployCmd(),
		p.command(endpoint{use: "deployments <project-id>", aliases: []string{"deploys"}, short: "List deployments from git, newest first",
			method: http.MethodGet, path: "/projects/{0}/git/deployments", nargs: 1, cols: baasGitDeploymentCols,
			query: []queryFlag{{"kind", "kind", "only production or preview"}, {"branch", "branch", "only this branch"},
				{"status", "status", "only queued, building, deploying, ready, failed, canceled or superseded"},
				{"before", "before", "the next page: deployments older than this ID"}, {"limit", "limit", "at most this many (1-100)"}},
			example: "  arianet baas git deployments\n  arianet baas git deployments 12 --kind preview --status failed --limit 20"}),
		p.baasGitDeploymentCmd(),
		p.baasGitLogsCmd(),
		p.gitDeploymentAction("redeploy [project-id] <deployment-id>", "Deploy the same commit again (a new deployment)",
			"Deploy a deployment's commit again as a new deployment of the same kind. Needs the baas:git:manage scope.",
			"  arianet baas git redeploy 31\n  arianet baas git redeploy 12 31 --follow", "redeploy", "", "Queued", true),
		p.gitDeploymentAction("cancel [project-id] <deployment-id>", "Cancel a queued or running deployment",
			"A queued deployment stops at once, a running one at its next step (its build is stopped); the project keeps what it had.\nNeeds the baas:git:manage scope.",
			"  arianet baas git cancel 31\n  arianet baas git cancel 12 31 --yes", "cancel",
			"Cancel deployment #%s of project #%s?", "", false),
		p.gitDeploymentAction("promote [project-id] <deployment-id>", "Make a ready preview production (reuses its build, applies its backend)",
			`Deploy a ready preview's commit to production: its site build is reused and its backend (migrations,
config, functions) applied to the project. Needs the baas:git:manage scope.`,
			"  arianet baas git promote 34\n  arianet baas git promote 12 34 --yes --follow", "promote",
			"Make preview deployment #%s production for project #%s? Its migrations, config and functions are applied.", "Queued", true),
		p.baasGitPreviewsCmd(),
	)
	cmd.Long = `Connect the project to a GitHub or GitLab repository and it deploys itself: every push to the
production branch builds the site and applies the backend kept in the repository, and every
other branch and pull/merge request gets a preview at its own hostname that never touches
production. Commit statuses go back to the repository.

  <root>/package.json ...           the site (built when the connection has one)
  <root>/arianet/config.toml        auth settings, storage buckets, Cron jobs, function settings
  <root>/arianet/migrations/*.sql   applied in name order (the same history as db push)
  <root>/arianet/functions/<name>/  one directory per function, _shared/ for common code

  arianet baas git connect --git-connection 17 --repo acme/shop --site shop   # arianet git connections
  git push                                   # production deploys
  arianet baas git deployments
  arianet baas git logs <id> --follow

To apply the same backend from your machine without git, run arianet baas push.
Scopes: reads need baas:projects:read; connect, update, disconnect, deploy, redeploy, cancel,
promote and previews rm need baas:git:manage.`
	return cmd
}
