package commands

import (
	"encoding/json"
	"fmt"
	"strings"

	"github.com/spf13/cobra"

	"github.com/ariaservice/arianet-cli/internal/printer"
)

// paasRequirements is the answer of /apps/analyze and of a service's
// /requirements: what a repository needs, with its evidence.
type paasRequirements struct {
	Source struct {
		Repo    *string `json:"repo"`
		Branch  *string `json:"branch"`
		Commit  *string `json:"commit"`
		RootDir string  `json:"root_dir"`
	} `json:"source"`
	Report struct {
		Builder string `json:"builder"`
		Port    *struct {
			Value int64 `json:"value"`
		} `json:"port"`
		Components []struct {
			Addon      string        `json:"addon"`
			Confidence string        `json:"confidence"`
			Why        paasReqLabel  `json:"why"`
			Wire       []paasReqWire `json:"wire"`
		} `json:"components"`
		Env []struct {
			Name       string `json:"name"`
			Value      string `json:"value"`
			Secret     bool   `json:"secret"`
			Required   bool   `json:"required"`
			Generate   string `json:"generate"`
			Source     string `json:"source"`
			WiredBy    string `json:"wired_by"`
			ConsumedBy string `json:"consumed_by"`
			Platform   bool   `json:"platform"`
		} `json:"env"`
		Migrations []struct {
			Path           string `json:"path"`
			Tool           string `json:"tool"`
			ReleaseCommand string `json:"release_command"`
		} `json:"migrations"`
		Notes []paasReqLabel `json:"notes"`
	} `json:"report"`
	Offers []struct {
		Addon   string          `json:"addon"`
		Name    paasReqLabel    `json:"name"`
		Monthly *float64        `json:"monthly"`
		Present *string         `json:"present"`
		Missing bool            `json:"missing"`
		Fix     json.RawMessage `json:"fix"`
	} `json:"offers"`
	AnalysisError *string `json:"analysis_error"`
	Service       string  `json:"service"`
	Status        string  `json:"status"`
	Crash         *struct {
		Code    string       `json:"code"`
		Addon   string       `json:"addon"`
		Line    string       `json:"line"`
		Title   paasReqLabel `json:"title"`
		Message paasReqLabel `json:"message"`
	} `json:"crash"`
}

type paasReqLabel struct {
	FA string `json:"fa"`
	EN string `json:"en"`
}

type paasReqWire struct {
	Name string `json:"name"`
}

func (s *paas) analyzeCmd() *cobra.Command {
	var conn int64
	var repo, repoURL, token, branch, root string
	cmd := &cobra.Command{
		Use:   "analyze",
		Short: "Read a repository and show what it needs to run: database, cache, variables, port, migrations",
		Long: `Read a repository (nothing is created or changed) and show what the program needs: the databases and
caches it uses, each with its evidence (docker-compose, dependencies, code, .env.example), the variables
that are set for you and those you fill in, the port it listens on and its migrations. Read a private
repository through a git connection (--git-connection, see arianet paas repository) or a public one by
its URL (--repo-url, with --token for a private one).`,
		Example: `  arianet paas analyze --git-connection 17 --repo acme/shop --branch main
  arianet paas analyze --repo-url https://github.com/acme/shop`,
		Args: cobra.NoArgs,
		RunE: func(cmd *cobra.Command, args []string) error {
			if (conn == 0) == (repoURL == "") {
				return fmt.Errorf("give --git-connection with --repo, or --repo-url")
			}
			if conn != 0 && repo == "" {
				return fmt.Errorf("--repo is required with --git-connection (owner/name)")
			}
			cc, err := s.client()
			if err != nil {
				return nil
			}
			body := map[string]any{"branch": branch, "root_dir": root}
			if conn != 0 {
				body["git_account_id"], body["repo"] = conn, repo
			} else {
				body["repo_url"], body["token"] = repoURL, token
			}
			var rq paasRequirements
			raw, err := paasSend(cc, "POST", "/apps/analyze", body, &rq)
			if err != nil {
				return paasAPIError(err)
			}
			if jsonMode() {
				printRawJSON(raw)
				return nil
			}
			printRequirements(rq)
			return nil
		},
	}
	f := cmd.Flags()
	f.Int64Var(&conn, "git-connection", 0, "the git connection that reads the repository")
	f.StringVar(&repo, "repo", "", "the repository of the git connection (owner/name)")
	f.StringVar(&repoURL, "repo-url", "", "a GitHub or GitLab repository URL (instead of a git connection)")
	f.StringVar(&token, "token", "", "an access token for a private --repo-url")
	f.StringVar(&branch, "branch", "", "the branch (default: the repository's default branch)")
	f.StringVar(&root, "root-dir", "", "the program's directory in the repository (default: the root)")
	return cmd
}

func (s *paas) requirementsCmd() *cobra.Command {
	var fix, yes bool
	cmd := &cobra.Command{
		Use:   "requirements [service]",
		Short: "Show why a service fails and what its repository needs that the app lacks; --fix adds it",
		Long: `Read the repository of a service (default web) and its latest logs: when it fails, the reason (e.g. the
database it connects to does not exist), and the databases or caches its code needs that the app does not
have, each with its monthly price in rial. --fix adds each missing one, sets its variables on the service
(e.g. DATABASE_URL) and deploys the service again; the plan is shown first and --yes adds without asking.`,
		Example: `  arianet paas requirements --app shop
  arianet paas requirements web --app shop --fix`,
		Args: cobra.MaximumNArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			app, err := s.resolveApp(nil)
			if err != nil {
				return err
			}
			service := "web"
			if len(args) == 1 {
				service = args[0]
			}
			cc, err := s.client()
			if err != nil {
				return nil
			}
			var rq paasRequirements
			raw, err := paasGet(cc, servicePath(app, service)+"/requirements", nil, &rq)
			if err != nil {
				return paasAPIError(err)
			}
			if jsonMode() && !fix {
				printRawJSON(raw)
				return nil
			}
			printRequirements(rq)
			if !fix {
				return nil
			}
			missing := 0
			for _, o := range rq.Offers {
				if !o.Missing {
					continue
				}
				missing++
				if !yes && !confirm(fmt.Sprintf("Add %s (%s rial/month), set its variables on %s and deploy it again?", o.Name.EN, paasMoney(o.Monthly), service)) {
					continue
				}
				var fixBody map[string]any
				if err := json.Unmarshal(o.Fix, &fixBody); err != nil {
					return fmt.Errorf("unexpected fix for %s: %w", o.Addon, err)
				}
				if _, err := paasSend(cc, "POST", appPath(app)+"/components", fixBody, nil); err != nil {
					return paasAPIError(err)
				}
				printer.Info(fmt.Sprintf("%s added; %s is being deployed again (arianet paas status --app %s)", o.Name.EN, service, app))
			}
			if missing == 0 {
				printer.Info("Nothing to add: the app has everything its repository needs.")
			}
			return nil
		},
	}
	cmd.Flags().BoolVar(&fix, "fix", false, "add each missing database or cache and deploy the service again")
	cmd.Flags().BoolVarP(&yes, "yes", "y", false, "with --fix: add without asking")
	return cmd
}

func printRequirements(rq paasRequirements) {
	if rq.Crash != nil {
		printer.Warn(fmt.Sprintf("%s: %s", rq.Crash.Title.EN, rq.Crash.Message.EN))
		if rq.Crash.Line != "" {
			fmt.Println("  log: " + rq.Crash.Line)
		}
	}
	if rq.AnalysisError != nil {
		printer.Warn("The repository could not be read: " + *rq.AnalysisError)
	}
	if rq.Source.Repo != nil {
		src := *rq.Source.Repo
		if rq.Source.Branch != nil {
			src += " @ " + *rq.Source.Branch
		}
		if rq.Source.Commit != nil && len(*rq.Source.Commit) >= 8 {
			src += " (" + (*rq.Source.Commit)[:8] + ")"
		}
		fmt.Println("Repository: " + src)
	}
	r := rq.Report
	if r.Builder != "" {
		fmt.Println("Builder:    " + r.Builder)
	}
	if r.Port != nil {
		fmt.Printf("Port:       %d\n", r.Port.Value)
	}
	if len(rq.Offers) > 0 {
		fmt.Println()
		rows := [][]string{}
		for _, o := range rq.Offers {
			state := "missing"
			if o.Present != nil {
				state = "present (" + *o.Present + ")"
			} else if !o.Missing {
				state = "-"
			}
			why := ""
			for _, c := range r.Components {
				if c.Addon == o.Addon {
					why = c.Why.EN
				}
			}
			rows = append(rows, []string{o.Name.EN, state, paasMoney(o.Monthly), why})
		}
		printer.New(cfg.Output).Table([]string{"Needs", "In the app", "Monthly (rial)", "Why"}, rows)
	}
	if len(r.Env) > 0 {
		fmt.Println()
		rows := [][]string{}
		for _, e := range r.Env {
			how := "you set it"
			switch {
			case e.WiredBy != "":
				how = "set by " + e.WiredBy
			case e.ConsumedBy != "":
				how = "used by " + e.ConsumedBy
			case e.Platform:
				how = "set by the platform"
			case e.Generate != "":
				how = "generated (" + e.Generate + ")"
			case !e.Required:
				how = "optional"
			}
			val := e.Value
			if e.Secret && val != "" {
				val = "(secret)"
			}
			rows = append(rows, []string{e.Name, how, val, e.Source})
		}
		printer.New(cfg.Output).Table([]string{"Variable", "How", "Value", "Found in"}, rows)
	}
	for _, m := range r.Migrations {
		line := fmt.Sprintf("Migrations: %s (%s)", m.Path, m.Tool)
		if m.ReleaseCommand != "" {
			line += ", release command: " + m.ReleaseCommand
		}
		fmt.Println(line)
	}
	for _, n := range r.Notes {
		fmt.Println("Note: " + strings.TrimSpace(n.EN))
	}
}
