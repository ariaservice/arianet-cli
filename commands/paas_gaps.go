package commands

import (
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/url"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"time"

	"github.com/ariaservice/arianet-cli/internal/printer"
	"github.com/spf13/cobra"
)

// The App Platform's shared variable groups and resolved variables
// (arianet-infra-tasks#5975), private registry credentials (#5976), log
// drains and log downloads (#5981). A token or a header value is written,
// never read back or printed.

// appAndRest splits optional leading app argument from the n arguments that
// follow it: with more than n arguments the first is the app, else the app is
// --app or the directory's link.
func (s *paas) appAndRest(args []string, n int) (string, []string, error) {
	if len(args) > n {
		app, err := s.resolveApp(args[:1])
		return app, args[1:], err
	}
	app, err := s.resolveApp(nil)
	return app, args, err
}

// envPairs reads NAME=value arguments.
func envPairs(args []string) ([]envPair, error) {
	pairs := make([]envPair, 0, len(args))
	for _, a := range args {
		k, v, ok := strings.Cut(a, "=")
		if !ok || strings.TrimSpace(k) == "" {
			return nil, fmt.Errorf("%q is not NAME=value", a)
		}
		pairs = append(pairs, envPair{strings.TrimSpace(k), v})
	}
	return pairs, nil
}

// envRows is the variables' table rows (a secret's value never, a plain one's
// only with show).
func envRows(vars []paasEnvVar, show bool) [][]string {
	rows := make([][]string, 0, len(vars))
	for _, v := range vars {
		kind, value := "secret", "•••"
		if !v.secret() {
			kind = "plain"
			if show && v.Value != nil {
				value = *v.Value
			}
		}
		rows = append(rows, []string{v.Name, kind, v.envScope(), value, v.UpdatedAt})
	}
	return rows
}

var envVarHeaders = []string{"Name", "Type", "Scope", "Value", "Updated"}

// ─── env resolved ────────────────────────────────────────────────────────────

type paasResolvedVar struct {
	Name   string  `json:"name"`
	Source string  `json:"source"`
	Scope  string  `json:"scope"`
	Secret bool    `json:"secret"`
	Value  *string `json:"value"`
	Refs   []struct {
		Service *string `json:"service"`
		Name    string  `json:"name"`
	} `json:"refs"`
}

func (s *paas) envResolvedCmd(service *string) *cobra.Command {
	return &cobra.Command{
		Use:   "resolved [app] [service]",
		Short: "Every variable a service gets: where it comes from, its scope and its value with references resolved",
		Long: `Shows every variable the service gets, after the variable groups, the app's, the service's own and the
platform's values are layered (in that order, the later wins): its source, its scope, and a plain variable's
value with its ${{service.NAME}} references resolved. A secret's value (or one reached through a secret)
is never shown. The service is the second argument, --service, or web.`,
		Example: "  arianet paas env resolved\n  arianet paas env resolved shop worker\n  arianet paas env resolved --service worker -o json",
		Args:    cobra.RangeArgs(0, 2),
		RunE: func(cmd *cobra.Command, args []string) error {
			app, err := s.resolveApp(args)
			if err != nil {
				return err
			}
			svc := *service
			if len(args) == 2 {
				svc = args[1]
			}
			if svc == "" {
				svc = "web"
			}
			cc, err := s.client()
			if err != nil {
				return nil
			}
			var vars []paasResolvedVar
			raw, err := paasGet(cc, servicePath(app, svc)+"/env/resolved", nil, &vars)
			if err != nil {
				return paasAPIError(err)
			}
			if jsonMode() {
				printRawJSON(raw)
				return nil
			}
			if len(vars) == 0 {
				printer.Info("No variables.")
				return nil
			}
			rows := make([][]string, 0, len(vars))
			for _, v := range vars {
				value := "•••"
				if !v.Secret && v.Value != nil {
					value = printer.CleanLine(*v.Value)
				}
				refs := make([]string, 0, len(v.Refs))
				for _, r := range v.Refs {
					if r.Service != nil && *r.Service != "" {
						refs = append(refs, *r.Service+"."+r.Name)
					} else {
						refs = append(refs, r.Name)
					}
				}
				ref := "-"
				if len(refs) > 0 {
					ref = strings.Join(refs, ", ")
				}
				scope := v.Scope
				if scope == "" {
					scope = "run"
				}
				rows = append(rows, []string{v.Name, v.Source, scope, value, ref})
			}
			printer.New(cfg.Output).Table([]string{"Name", "Source", "Scope", "Value", "References"}, rows)
			return nil
		},
	}
}

// ─── variable groups ─────────────────────────────────────────────────────────

type paasEnvGroup struct {
	ID        int64        `json:"id"`
	Name      string       `json:"name"`
	Vars      []paasEnvVar `json:"vars"`
	Apps      []string     `json:"apps"`
	CreatedAt string       `json:"created_at"`
	UpdatedAt string       `json:"updated_at"`
}

func groupPath(group string) string { return "/app-env-groups/" + url.PathEscape(group) }

func printEnvGroups(list []paasEnvGroup) {
	if len(list) == 0 {
		printer.Info("No variable groups.")
		return
	}
	rows := make([][]string, 0, len(list))
	for _, g := range list {
		apps := "-"
		if len(g.Apps) > 0 {
			apps = strings.Join(g.Apps, ", ")
		}
		rows = append(rows, []string{g.Name, strconv.Itoa(len(g.Vars)), apps, g.UpdatedAt})
	}
	printer.New(cfg.Output).Table([]string{"Name", "Variables", "Apps", "Updated"}, rows)
}

func (s *paas) envGroupsCmd() *cobra.Command {
	// listOf prints the groups at path.
	listOf := func(path string) error {
		cc, err := s.client()
		if err != nil {
			return nil
		}
		var list []paasEnvGroup
		raw, err := paasGet(cc, path, nil, &list)
		if err != nil {
			return paasAPIError(err)
		}
		if jsonMode() {
			printRawJSON(raw)
			return nil
		}
		printEnvGroups(list)
		return nil
	}
	list := &cobra.Command{
		Use: "list", Aliases: []string{"ls"}, Short: "Your account's variable groups, their variable count and the apps they are linked to",
		Example: "  arianet paas env-groups list", Args: cobra.NoArgs,
		RunE: func(cmd *cobra.Command, args []string) error { return listOf("/app-env-groups") },
	}
	linked := &cobra.Command{
		Use: "linked [app]", Short: "The variable groups linked to an app",
		Example: "  arianet paas env-groups linked shop", Args: cobra.RangeArgs(0, 1),
		RunE: func(cmd *cobra.Command, args []string) error {
			app, err := s.resolveApp(args)
			if err != nil {
				return err
			}
			return listOf(appPath(app) + "/env-groups")
		},
	}
	create := &cobra.Command{
		Use: "create <group>", Short: "Add a variable group (link it to apps; its variables are their lowest layer)",
		Example: "  arianet paas env-groups create shared\n  arianet paas env-groups set shared SENTRY_DSN=https://...",
		Args:    cobra.ExactArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			cc, err := s.client()
			if err != nil {
				return nil
			}
			var g paasEnvGroup
			raw, err := paasSend(cc, "POST", "/app-env-groups", map[string]any{"name": args[0]}, &g)
			if err != nil {
				return paasAPIError(err)
			}
			if jsonMode() {
				printRawJSON(raw)
				return nil
			}
			printer.Success("Variable group " + g.Name + " created; link it with arianet paas env-groups link <app> " + g.Name + ".")
			return nil
		},
	}
	var show bool
	showCmd := &cobra.Command{
		Use: "show <group>", Aliases: []string{"get"}, Short: "A variable group's variables and the apps it is linked to",
		Example: "  arianet paas env-groups show shared\n  arianet paas env-groups show shared --show", Args: cobra.ExactArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			cc, err := s.client()
			if err != nil {
				return nil
			}
			var g paasEnvGroup
			raw, err := paasGet(cc, groupPath(args[0]), nil, &g)
			if err != nil {
				return paasAPIError(err)
			}
			if jsonMode() {
				printRawJSON(raw)
				return nil
			}
			apps := "none"
			if len(g.Apps) > 0 {
				apps = strings.Join(g.Apps, ", ")
			}
			fmt.Printf("Group %s, linked to: %s\n", g.Name, apps)
			if len(g.Vars) == 0 {
				printer.Info("No variables.")
				return nil
			}
			printer.New(cfg.Output).Table(envVarHeaders, envRows(g.Vars, show))
			return nil
		},
	}
	showCmd.Flags().BoolVar(&show, "show", false, "print plain variables' values (a secret's value is never shown)")
	var yes bool
	del := &cobra.Command{
		Use: "delete <group>", Aliases: []string{"rm"}, Short: "Delete a variable group; its apps are applied again without it",
		Example: "  arianet paas env-groups delete shared --yes", Args: cobra.ExactArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			if !yes && !confirm("Delete variable group "+args[0]+"? Its apps restart without its variables.") {
				printer.Info("Cancelled.")
				return nil
			}
			cc, err := s.client()
			if err != nil {
				return nil
			}
			if _, err := paasSend(cc, "DELETE", groupPath(args[0]), nil, nil); err != nil {
				return paasAPIError(err)
			}
			printer.Success("Variable group " + args[0] + " deleted.")
			return nil
		},
	}
	del.Flags().BoolVarP(&yes, "yes", "y", false, "skip the confirmation prompt")
	var plain bool
	var scope string
	set := &cobra.Command{
		Use: "set <group> NAME=value...", Short: "Set variables of a group (the others are kept); secret unless --plain",
		Long: "Sets variables of a group; the others are kept. Every linked app's services that use them restart.\n" +
			"Values are secrets unless --plain; --scope is run (default), build or both. A value may refer to a\n" +
			"service's variable as ${{service.NAME}}.",
		Example: "  arianet paas env-groups set shared SENTRY_DSN=https://...\n  arianet paas env-groups set shared LOG_LEVEL=info --plain\n" +
			"  arianet paas env-groups set shared NPM_TOKEN=... --scope build",
		Args: cobra.MinimumNArgs(2),
		RunE: func(cmd *cobra.Command, args []string) error {
			if err := checkEnvScope(scope); err != nil {
				return err
			}
			pairs, err := envPairs(args[1:])
			if err != nil {
				return err
			}
			vars := make([]map[string]any, 0, len(pairs))
			for _, p := range pairs {
				v := map[string]any{"name": p.name, "value": p.value, "secret": !plain}
				if scope != "" {
					v["scope"] = scope
				}
				vars = append(vars, v)
			}
			cc, err := s.client()
			if err != nil {
				return nil
			}
			raw, err := paasSend(cc, "PUT", groupPath(args[0])+"/vars", map[string]any{"vars": vars}, nil)
			if err != nil {
				return paasAPIError(err)
			}
			if jsonMode() {
				printRawJSON(raw)
				return nil
			}
			printer.Success(fmt.Sprintf("%d variable(s) set in %s; the linked apps' services restart with them.", len(pairs), args[0]))
			return nil
		},
	}
	set.Flags().BoolVar(&plain, "plain", false, "store the values as plain variables")
	set.Flags().StringVar(&scope, "scope", "", "where the values reach: run (the running service, default), build or both")
	unset := &cobra.Command{
		Use: "unset <group> NAME...", Short: "Remove variables of a group",
		Example: "  arianet paas env-groups unset shared LOG_LEVEL", Args: cobra.MinimumNArgs(2),
		RunE: func(cmd *cobra.Command, args []string) error {
			cc, err := s.client()
			if err != nil {
				return nil
			}
			for _, n := range args[1:] {
				if _, err := paasSend(cc, "DELETE", groupPath(args[0])+"/vars/"+url.PathEscape(n), nil, nil); err != nil {
					return paasAPIError(err)
				}
			}
			printer.Success(fmt.Sprintf("%d variable(s) removed from %s.", len(args)-1, args[0]))
			return nil
		},
	}
	linkCmd := func(link bool) *cobra.Command {
		use, short, method, done := "link [app] <group>", "Link a variable group to an app (its services restart with it)", "PUT", "linked to"
		if !link {
			use, short, method, done = "unlink [app] <group>", "Unlink a variable group from an app", "DELETE", "unlinked from"
		}
		return &cobra.Command{
			Use: use, Short: short, Example: "  arianet paas env-groups " + strings.Fields(use)[0] + " shop shared",
			Args: cobra.RangeArgs(1, 2),
			RunE: func(cmd *cobra.Command, args []string) error {
				app, rest, err := s.appAndRest(args, 1)
				if err != nil {
					return err
				}
				cc, err := s.client()
				if err != nil {
					return nil
				}
				raw, err := paasSend(cc, method, appPath(app)+"/env-groups/"+url.PathEscape(rest[0]), nil, nil)
				if err != nil {
					return paasAPIError(err)
				}
				if jsonMode() && len(raw) > 0 {
					printRawJSON(raw)
					return nil
				}
				printer.Success(fmt.Sprintf("Variable group %s %s %s.", rest[0], done, app))
				return nil
			},
		}
	}
	return subgroup("env-groups", "Variable groups shared by apps: their variables are the lowest layer of every linked app's",
		[]string{"env-group"}, list, create, showCmd, del, set, unset, linkCmd(true), linkCmd(false), linked)
}

// ─── private registries ──────────────────────────────────────────────────────

func registryPath(name string) string { return "/app-registries/" + url.PathEscape(name) }

func (s *paas) registryCmd() *cobra.Command {
	list := &cobra.Command{
		Use: "list", Aliases: []string{"ls"}, Short: "Your private registry credentials (never their tokens) and the services that pull with them",
		Example: "  arianet paas registry list", Args: cobra.NoArgs,
		RunE: func(cmd *cobra.Command, args []string) error {
			cc, err := s.client()
			if err != nil {
				return nil
			}
			var raw json.RawMessage
			if err := cc.Get("/app-registries", nil, &raw); err != nil {
				return paasAPIError(err)
			}
			printAnswer(raw, []col{{header: "Name", key: "name"}, {header: "Host", key: "host"}, {header: "Username", key: "username"},
				{header: "Token", key: "token_hint"}, {header: "Used by", key: "used_by"}, {header: "Updated", key: "updated_at"}})
			return nil
		},
	}
	var host, username, token string
	var tokenStdin bool
	add := &cobra.Command{
		Use:   "add <name> --host <registry> --username <user> (--token-stdin | --token <token>)",
		Short: "Save a private registry credential (a new token replaces the old one)",
		Long: `Saves the credential an image service pulls with (arianet paas services create --image ... --registry-credential
<name>); the registry's host must match the image's. The token (a password or an access token with read
access) is sealed and never shown again, only its last four characters. Prefer --token-stdin: a token
given as --token stays in your shell's history.`,
		Example: `  printf '%s' "$GHCR_TOKEN" | arianet paas registry add ghcr --host ghcr.io --username acme --token-stdin
  arianet paas registry add hub --host docker.io --username acme --token-stdin < token.txt`,
		Args: cobra.ExactArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			if cmd.Flags().Changed("token") && tokenStdin {
				return errors.New("use either --token or --token-stdin, not both")
			}
			if host == "" || username == "" {
				return errors.New("--host and --username are required")
			}
			secret := token
			switch {
			case tokenStdin:
				b, err := io.ReadAll(io.LimitReader(cmd.InOrStdin(), 64<<10))
				if err != nil {
					return fmt.Errorf("cannot read the token from stdin: %w", err)
				}
				secret = string(b)
			case cmd.Flags().Changed("token"):
				fmt.Fprintln(os.Stderr, "Warning: --token stays in your shell's history; prefer --token-stdin.")
			default:
				return errors.New("the token is required: --token-stdin (read from standard input) or --token")
			}
			secret = strings.TrimSpace(secret)
			if secret == "" {
				return errors.New("the token is empty")
			}
			cc, err := s.client()
			if err != nil {
				return nil
			}
			var c struct {
				Name      string `json:"name"`
				Host      string `json:"host"`
				TokenHint string `json:"token_hint"`
			}
			raw, err := paasSend(cc, "PUT", registryPath(args[0]), map[string]any{"host": host, "username": username, "token": secret}, &c)
			if err != nil {
				return paasAPIError(err)
			}
			if jsonMode() {
				printRawJSON(raw)
				return nil
			}
			printer.Success(fmt.Sprintf("Registry credential %s for %s saved (token …%s).", c.Name, c.Host, c.TokenHint))
			return nil
		},
	}
	add.Flags().StringVar(&host, "host", "", "the registry: ghcr.io, registry.gitlab.com, docker.io, ...")
	add.Flags().StringVar(&username, "username", "", "the registry user name")
	add.Flags().BoolVar(&tokenStdin, "token-stdin", false, "read the token from standard input (keeps it out of the process list and shell history)")
	add.Flags().StringVar(&token, "token", "", "the token (stays in your shell's history: prefer --token-stdin)")
	var yes bool
	rm := &cobra.Command{
		Use: "rm <name>", Aliases: []string{"delete", "remove"}, Short: "Delete a registry credential no service pulls with",
		Example: "  arianet paas registry rm ghcr --yes", Args: cobra.ExactArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			if !yes && !confirm("Delete registry credential "+args[0]+"?") {
				printer.Info("Cancelled.")
				return nil
			}
			cc, err := s.client()
			if err != nil {
				return nil
			}
			if _, err := paasSend(cc, "DELETE", registryPath(args[0]), nil, nil); err != nil {
				return paasAPIError(err)
			}
			printer.Success("Registry credential " + args[0] + " deleted.")
			return nil
		},
	}
	rm.Flags().BoolVarP(&yes, "yes", "y", false, "skip the confirmation prompt")
	return subgroup("registry", "Private container registry credentials image services pull with", []string{"registries"}, list, add, rm)
}

// ─── log drains ──────────────────────────────────────────────────────────────

var paasDrainKinds = map[string]bool{"http": true, "loki": true, "syslog": true}

// paasDrainFlags are a drain's settings as flags; only those given are sent.
type paasDrainFlags struct {
	kind, url   string
	headers     []string
	services    []string
	allServices bool
	enabled     bool
}

func (d *paasDrainFlags) register(cmd *cobra.Command, create bool) {
	f := cmd.Flags()
	f.StringVar(&d.kind, "kind", "", "http (JSON lines POSTed to --url), loki (a Loki push) or syslog (RFC 5424 over TLS, --url syslog+tls://host:port)")
	f.StringVar(&d.url, "url", "", "the destination: https://... (http, loki) or syslog+tls://host:port, on a public address")
	f.StringArrayVar(&d.headers, "header", nil, "a header sent with every request, K=V (repeat; at most 10); written, never shown again")
	f.StringSliceVar(&d.services, "service", nil, "only these services' lines (repeat or comma-separate; default every service's)")
	if !create {
		f.BoolVar(&d.allServices, "all-services", false, "forward every service's lines again")
		f.BoolVar(&d.enabled, "enabled", true, "--enabled=false pauses the drain; --enabled forwards from then on")
	}
}

// body is the API's drain body for the flags given.
func (d *paasDrainFlags) body(cmd *cobra.Command) (map[string]any, error) {
	f := cmd.Flags()
	out := map[string]any{}
	if f.Changed("kind") {
		if !paasDrainKinds[d.kind] {
			return nil, fmt.Errorf("--kind is http, loki or syslog, not %q", d.kind)
		}
		out["kind"] = d.kind
	}
	if f.Changed("url") {
		out["url"] = d.url
	}
	if f.Changed("header") {
		h := map[string]string{}
		for _, kv := range d.headers {
			k, v, ok := strings.Cut(kv, "=")
			if !ok || strings.TrimSpace(k) == "" {
				return nil, fmt.Errorf("--header %q is not K=V", kv)
			}
			h[strings.TrimSpace(k)] = v
		}
		out["headers"] = h
	}
	if d.allServices && f.Changed("service") {
		return nil, errors.New("give --service or --all-services, not both")
	}
	if f.Changed("service") {
		svc := []string{}
		for _, v := range d.services {
			if v = strings.TrimSpace(v); v != "" {
				svc = append(svc, v)
			}
		}
		out["services"] = svc
	}
	if d.allServices {
		out["services"] = []string{}
	}
	if f.Lookup("enabled") != nil && f.Changed("enabled") {
		out["enabled"] = d.enabled
	}
	return out, nil
}

type paasDrain struct {
	Name      string   `json:"name"`
	Kind      string   `json:"kind"`
	URL       string   `json:"url"`
	Headers   []string `json:"headers"`
	Services  []string `json:"services"`
	Enabled   bool     `json:"enabled"`
	SentLines int64    `json:"sent_lines"`
	LastOKAt  *string  `json:"last_ok_at"`
	LastError *string  `json:"last_error"`
}

func drainPath(app, drain string) string {
	return appPath(app) + "/log-drains/" + url.PathEscape(drain)
}

func (s *paas) drainsCmd() *cobra.Command {
	list := &cobra.Command{
		Use: "list [app]", Aliases: []string{"ls"}, Short: "The app's log drains: destination, services, lines sent and the last error",
		Example: "  arianet paas drains list\n  arianet paas drains list shop -o json", Args: cobra.RangeArgs(0, 1),
		RunE: func(cmd *cobra.Command, args []string) error {
			app, err := s.resolveApp(args)
			if err != nil {
				return err
			}
			cc, err := s.client()
			if err != nil {
				return nil
			}
			var drains []paasDrain
			raw, err := paasGet(cc, appPath(app)+"/log-drains", nil, &drains)
			if err != nil {
				return paasAPIError(err)
			}
			if jsonMode() {
				printRawJSON(raw)
				return nil
			}
			if len(drains) == 0 {
				printer.Info("No log drains.")
				return nil
			}
			rows := make([][]string, 0, len(drains))
			for _, d := range drains {
				svc := "all"
				if len(d.Services) > 0 {
					svc = strings.Join(d.Services, ",")
				}
				state := "on"
				if !d.Enabled {
					state = "paused"
				}
				lastErr := "-"
				if d.LastError != nil && *d.LastError != "" {
					lastErr = printer.CleanLine(*d.LastError)
				}
				rows = append(rows, []string{d.Name, d.Kind, printer.CleanLine(d.URL), svc, state, strconv.FormatInt(d.SentLines, 10),
					derefStr(d.LastOKAt), lastErr})
			}
			printer.New(cfg.Output).Table([]string{"Name", "Kind", "URL", "Services", "State", "Sent", "Last OK", "Last error"}, rows)
			return nil
		},
	}
	var af paasDrainFlags
	var name string
	add := &cobra.Command{
		Use:   "add [app] --name <drain> --kind http|loki|syslog --url <url>",
		Short: "Forward the app's log lines to your endpoint (HTTP, Loki or syslog over TLS) within seconds",
		Long: `Adds a log drain (at most 5 per app): from now on every service's lines (or --service's) are sent to
--url within seconds. http POSTs a JSON array of lines, loki pushes to a Loki server, syslog sends RFC 5424
over TLS (--url syslog+tls://host:port). --header values (e.g. an Authorization token) are sealed and
never shown again; the answer names them.`,
		Example: `  arianet paas drains add --name datadog --kind http --url https://http-intake.logs.datadoghq.eu/api/v2/logs --header DD-API-KEY=...
  arianet paas drains add shop --name loki --kind loki --url https://loki.example.com --service web,worker
  arianet paas drains add --name papertrail --kind syslog --url syslog+tls://logs.papertrailapp.com:12345`,
		Args: cobra.RangeArgs(0, 1),
		RunE: func(cmd *cobra.Command, args []string) error {
			if name == "" || af.kind == "" || af.url == "" {
				return errors.New("--name, --kind and --url are required")
			}
			body, err := af.body(cmd)
			if err != nil {
				return err
			}
			body["name"] = name
			app, err := s.resolveApp(args)
			if err != nil {
				return err
			}
			cc, err := s.client()
			if err != nil {
				return nil
			}
			var d paasDrain
			raw, err := paasSend(cc, "POST", appPath(app)+"/log-drains", body, &d)
			if err != nil {
				return paasAPIError(err)
			}
			if jsonMode() {
				printRawJSON(raw)
				return nil
			}
			printer.Success(fmt.Sprintf("Log drain %s (%s) added to %s; check it with arianet paas drains test %s.", d.Name, d.Kind, app, d.Name))
			return nil
		},
	}
	add.Flags().StringVar(&name, "name", "", "the drain's name (lowercase letters, digits and dashes)")
	af.register(add, true)
	var uf paasDrainFlags
	update := &cobra.Command{
		Use: "update [app] <drain>", Short: "Change a log drain (--header given replaces every header)",
		Example: "  arianet paas drains update datadog --enabled=false\n  arianet paas drains update shop loki --service web --header Authorization=Bearer...",
		Args:    cobra.RangeArgs(1, 2),
		RunE: func(cmd *cobra.Command, args []string) error {
			body, err := uf.body(cmd)
			if err != nil {
				return err
			}
			if len(body) == 0 {
				return errors.New("nothing to change: give --kind, --url, --header, --service, --all-services or --enabled")
			}
			app, rest, err := s.appAndRest(args, 1)
			if err != nil {
				return err
			}
			cc, err := s.client()
			if err != nil {
				return nil
			}
			raw, err := paasSend(cc, "PATCH", drainPath(app, rest[0]), body, nil)
			if err != nil {
				return paasAPIError(err)
			}
			if jsonMode() {
				printRawJSON(raw)
				return nil
			}
			printer.Success("Log drain " + rest[0] + " changed.")
			return nil
		},
	}
	uf.register(update, false)
	var yes bool
	rm := &cobra.Command{
		Use: "rm [app] <drain>", Aliases: []string{"delete", "remove"}, Short: "Delete a log drain",
		Example: "  arianet paas drains rm datadog --yes", Args: cobra.RangeArgs(1, 2),
		RunE: func(cmd *cobra.Command, args []string) error {
			app, rest, err := s.appAndRest(args, 1)
			if err != nil {
				return err
			}
			if !yes && !confirm("Delete log drain "+rest[0]+" of "+app+"?") {
				printer.Info("Cancelled.")
				return nil
			}
			cc, err := s.client()
			if err != nil {
				return nil
			}
			if _, err := paasSend(cc, "DELETE", drainPath(app, rest[0]), nil, nil); err != nil {
				return paasAPIError(err)
			}
			printer.Success("Log drain " + rest[0] + " deleted.")
			return nil
		},
	}
	rm.Flags().BoolVarP(&yes, "yes", "y", false, "skip the confirmation prompt")
	test := &cobra.Command{
		Use: "test [app] <drain>", Short: "Send one test line to the drain's destination now",
		Example: "  arianet paas drains test datadog", Args: cobra.RangeArgs(1, 2),
		RunE: func(cmd *cobra.Command, args []string) error {
			app, rest, err := s.appAndRest(args, 1)
			if err != nil {
				return err
			}
			cc, err := s.client()
			if err != nil {
				return nil
			}
			raw, err := paasSend(cc, "POST", drainPath(app, rest[0])+"/test", nil, nil)
			if err != nil {
				return paasAPIError(err)
			}
			if jsonMode() {
				printRawJSON(raw)
				return nil
			}
			printer.Success("Test line delivered to " + rest[0] + ".")
			return nil
		},
	}
	return subgroup("drains", "Forward the app's logs to your own endpoint: HTTP, Loki or syslog over TLS", []string{"log-drains", "drain"},
		list, add, update, rm, test)
}

// ─── logs download ───────────────────────────────────────────────────────────

func (s *paas) logsDownloadCmd() *cobra.Command {
	var service, since, until, out string
	cmd := &cobra.Command{
		Use:   "download [app]",
		Short: "Save the app's (or a service's) log lines as a text file (at most 7 days, 100000 lines)",
		Long: `Downloads the log lines between --since and --until (default the last 24 hours; at most 7 days apart and
100000 lines) as a text file named <app>[-<service>]-<UTC time>.log, or --out <file> (- for standard output).`,
		Example: "  arianet paas logs download\n  arianet paas logs download shop --service web --since 2d --until 1d\n" +
			"  arianet paas logs download --since 2026-12-30T00:00:00Z --out - | grep error",
		Args: cobra.RangeArgs(0, 1),
		RunE: func(cmd *cobra.Command, args []string) error {
			now := time.Now()
			q := url.Values{}
			for _, t := range []struct{ flag, v string }{{"since", since}, {"until", until}} {
				if t.v == "" {
					continue
				}
				at, err := paasTime(t.v, now)
				if err != nil {
					return fmt.Errorf("--%s: %w", t.flag, err)
				}
				q.Set(t.flag, at.UTC().Format(time.RFC3339))
			}
			if service != "" {
				q.Set("service", service)
			}
			app, err := s.resolveApp(args)
			if err != nil {
				return err
			}
			local := out
			if local == "" {
				local = app
				if service != "" {
					local += "-" + service
				}
				local += "-" + now.UTC().Format("20060102-1504") + ".log"
			}
			cc, err := s.client()
			if err != nil {
				return nil
			}
			var w io.Writer = os.Stdout
			var tmp *os.File
			if local != "-" {
				// Written next to the target and renamed: a failed download
				// never leaves a half file under the real name.
				if tmp, err = os.CreateTemp(filepath.Dir(local), ".arianet-logs-*"); err != nil {
					return err
				}
				defer func() { _ = os.Remove(tmp.Name()) }()
				w = tmp
			}
			n, err := cc.Download(appPath(app)+"/logs/download", q, w)
			if tmp != nil {
				if cerr := tmp.Close(); err == nil && cerr != nil {
					err = cerr
				}
			}
			if err != nil {
				return paasAPIError(err)
			}
			if tmp == nil {
				return nil
			}
			if err := os.Rename(tmp.Name(), local); err != nil {
				return err
			}
			fmt.Fprintf(os.Stderr, "Saved %s's logs to %s (%d bytes).\n", app, local, n)
			return nil
		},
	}
	f := cmd.Flags()
	f.StringVar(&service, "service", "", "only this service's lines")
	f.StringVar(&since, "since", "", "from: a duration back (30m, 6h, 2d) or an RFC 3339 time (default 24 hours before --until)")
	f.StringVar(&until, "until", "", "until: a duration back or an RFC 3339 time (default now)")
	f.StringVar(&out, "out", "", "the file to write (- for standard output; default <app>[-<service>]-<UTC time>.log)")
	return cmd
}
