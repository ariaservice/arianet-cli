package commands

import (
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"math"
	"net/url"
	"os"
	"path/filepath"
	"regexp"
	"sort"
	"strconv"
	"strings"
	"time"

	"github.com/ariaservice/arianet-cli/internal/api"
	"github.com/ariaservice/arianet-cli/internal/printer"
	"github.com/spf13/cobra"
)

// The paas command group (alias apps): Arianet App Platform (PaaS), served by
// its own service paas-service (arianet-infra-tasks#5968; inside baas-service
// until 2026-12-30, #5797). An app is web, worker and cron services built from
// your source, a git repository or an image, served at <app>.paas.arianet.app.
// Every panel action has a command here; the API is /paas/v1/apps/....

// paasLinkFile links a directory to an app (arianet paas deploy writes it).
const paasLinkFile = ".arianet/app.json"

// paasLink is what .arianet/app.json holds: no secret, safe to commit.
type paasLink struct {
	App    string `json:"app"`
	Region string `json:"region,omitempty"`
	URL    string `json:"url,omitempty"`
}

var paasAppName = regexp.MustCompile(`^[a-z][a-z0-9]*(-[a-z0-9]+)*$`)

// paasApp is an app as the API shows it.
type paasApp struct {
	ID        int64         `json:"id"`
	Name      string        `json:"name"`
	Region    string        `json:"region"`
	Status    string        `json:"status"`
	URL       string        `json:"url"`
	Hostname  string        `json:"hostname"`
	ProjectID *int64        `json:"project_id"`
	CreatedAt string        `json:"created_at"`
	Services  []paasService `json:"services"`
}

// paasService is one service of an app.
type paasService struct {
	ID           int64   `json:"id"`
	Name         string  `json:"name"`
	Kind         string  `json:"kind"`
	Status       string  `json:"status"`
	Image        *string `json:"image"`
	Port         *int64  `json:"port"`
	Schedule     *string `json:"schedule"`
	CPUMillis    int64   `json:"cpu_millis"`
	MemoryMB     int64   `json:"memory_mb"`
	InstancesMin int64   `json:"instances_min"`
	InstancesMax int64   `json:"instances_max"`
	AlwaysOn     bool    `json:"always_on"`
	VolumeGB     int64   `json:"volume_gb"`
	VolumeMount  *string `json:"volume_mount"`
	LiveRelease  *int64  `json:"live_release_id"`
	Build        struct {
		Builder string `json:"builder"`
	} `json:"build"`
}

// paasEstimate is the price of services (estimate, templates, project plans).
type paasEstimate struct {
	Lines []struct {
		Service  string   `json:"service"`
		Resource string   `json:"resource"`
		Quantity float64  `json:"quantity"`
		Unit     string   `json:"unit"`
		Hourly   *float64 `json:"hourly"`
		Monthly  *float64 `json:"monthly"`
	} `json:"lines"`
	Priced     bool     `json:"priced"`
	Currency   *string  `json:"currency"`
	MinHourly  *float64 `json:"min_hourly"`
	MaxHourly  *float64 `json:"max_hourly"`
	MinMonthly *float64 `json:"min_monthly"`
	MaxMonthly *float64 `json:"max_monthly"`
	Hours      int      `json:"hours_per_month"`
}

// paasBuild is one build.
type paasBuild struct {
	ID        int64   `json:"id"`
	ServiceID int64   `json:"service_id"`
	Status    string  `json:"status"`
	Source    string  `json:"source"`
	Builder   *string `json:"builder"`
	ErrorCode *string `json:"error_code"`
	Error     *string `json:"error"`
	CreatedAt string  `json:"created_at"`
}

// paas is the commands' shared state: the BaaS product and the --app flag.
type paas struct {
	p   *product
	app string
}

// paasAPIError ends a command on an API refusal (printed, exit 1); other
// errors go back to cobra.
func paasAPIError(err error) error {
	var apiErr *api.APIError
	if errors.As(err, &apiErr) {
		handleAPIError(err)
	}
	return err
}

func (s *paas) client() (*api.CloudClient, error) {
	cc := s.p.client()
	if cc == nil {
		return nil, errors.New("not signed in")
	}
	return cc, nil
}

// get reads path's {"data": ...} into out and returns the whole answer.
func paasGet(cc *api.CloudClient, path string, q url.Values, out any) (json.RawMessage, error) {
	var raw json.RawMessage
	if err := cc.Get(path, q, &raw); err != nil {
		return nil, err
	}
	return raw, paasData(raw, out)
}

func paasSend(cc *api.CloudClient, method, path string, body, out any) (json.RawMessage, error) {
	var raw json.RawMessage
	var err error
	switch method {
	case "POST":
		err = cc.Post(path, body, &raw)
	case "PUT":
		err = cc.Put(path, body, &raw)
	case "PATCH":
		err = cc.Patch(path, body, &raw)
	case "DELETE":
		err = cc.Delete(path, nil, body, &raw)
	}
	if err != nil {
		return nil, err
	}
	return raw, paasData(raw, out)
}

func paasData(raw json.RawMessage, out any) error {
	if out == nil || len(strings.TrimSpace(string(raw))) == 0 {
		return nil
	}
	var env struct {
		Data json.RawMessage `json:"data"`
	}
	if err := json.Unmarshal(raw, &env); err != nil {
		return fmt.Errorf("unexpected answer: %w", err)
	}
	if len(env.Data) == 0 || string(env.Data) == "null" {
		return nil
	}
	return json.Unmarshal(env.Data, out)
}

func appPath(app string) string { return "/apps/" + url.PathEscape(app) }

func servicePath(app, service string) string {
	return appPath(app) + "/services/" + url.PathEscape(service)
}

// readPaaSLink reads dir's .arianet/app.json (nil: none).
func readPaaSLink(dir string) (*paasLink, error) {
	b, err := os.ReadFile(filepath.Join(dir, filepath.FromSlash(paasLinkFile)))
	if errors.Is(err, os.ErrNotExist) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	var l paasLink
	if err := json.Unmarshal(b, &l); err != nil || l.App == "" {
		return nil, fmt.Errorf("%s is not an app link (want {\"app\": \"<name>\"})", paasLinkFile)
	}
	return &l, nil
}

func writePaaSLink(dir string, l paasLink) error {
	p := filepath.Join(dir, filepath.FromSlash(paasLinkFile))
	if err := os.MkdirAll(filepath.Dir(p), 0o755); err != nil {
		return err
	}
	b, _ := json.MarshalIndent(l, "", "  ")
	return os.WriteFile(p, append(b, '\n'), 0o644)
}

// resolveApp is the app a command works on: the argument, --app, then the
// directory's link.
func (s *paas) resolveApp(args []string) (string, error) {
	name := ""
	if len(args) > 0 {
		name = args[0]
	}
	if name == "" {
		name = s.app
	}
	if name == "" {
		l, err := readPaaSLink(".")
		if err != nil {
			return "", err
		}
		if l != nil {
			name = l.App
		}
	}
	name = strings.TrimSpace(name)
	if name == "" {
		return "", errors.New("which app? give --app <name>, or run the command in a directory linked by arianet paas deploy (.arianet/app.json)")
	}
	if !paasAppName.MatchString(name) || len(name) > 40 {
		return "", fmt.Errorf("invalid app name %q: 3-40 lowercase letters, digits and single dashes, starting with a letter", name)
	}
	return name, nil
}

// slugAppName turns a folder name into an app name.
func slugAppName(folder string) string {
	var b strings.Builder
	dash := false
	for _, r := range strings.ToLower(folder) {
		switch {
		case r >= 'a' && r <= 'z', r >= '0' && r <= '9':
			b.WriteRune(r)
			dash = false
		case !dash && b.Len() > 0:
			b.WriteByte('-')
			dash = true
		}
	}
	s := strings.Trim(b.String(), "-")
	for s != "" && (s[0] < 'a' || s[0] > 'z') {
		s = strings.TrimLeft(s[1:], "-")
	}
	if len(s) > 40 {
		s = strings.TrimRight(s[:40], "-")
	}
	for len(s) < 3 {
		if s == "" {
			s = "app"
			continue
		}
		s += "-app"
	}
	return s
}

// ─── money and sizes ─────────────────────────────────────────────────────────

func paasCurrency(c *string) string {
	if c == nil || *c == "" {
		return ""
	}
	if strings.EqualFold(*c, "IRR") || strings.EqualFold(*c, "rial") {
		return "rial"
	}
	return *c
}

// paasMoney is an amount with thousands separators ("-" when unpriced).
func paasMoney(v *float64) string {
	if v == nil {
		return "-"
	}
	f := *v
	neg := f < 0
	if neg {
		f = -f
	}
	whole := math.Floor(f)
	frac := f - whole
	s := strconv.FormatFloat(whole, 'f', 0, 64)
	var b strings.Builder
	for i, r := range s {
		if i > 0 && (len(s)-i)%3 == 0 {
			b.WriteByte(',')
		}
		b.WriteRune(r)
	}
	out := b.String()
	if frac >= 0.005 {
		out += strings.TrimPrefix(strconv.FormatFloat(frac, 'f', 2, 64), "0")
	}
	if neg {
		out = "-" + out
	}
	return out
}

func paasCPU(millis int64) string {
	return strconv.FormatFloat(float64(millis)/1000, 'f', -1, 64) + " vCPU"
}

func paasMem(mb int64) string {
	if mb >= 1024 && mb%1024 == 0 {
		return strconv.FormatInt(mb/1024, 10) + " GB"
	}
	return strconv.FormatInt(mb, 10) + " MB"
}

func paasQty(q float64) string { return strconv.FormatFloat(q, 'f', -1, 64) }

// printEstimate prints an estimate's lines per service and its total.
func printEstimate(e paasEstimate) {
	p := printer.New(cfg.Output)
	cur := paasCurrency(e.Currency)
	if !e.Priced {
		printer.Warn("Prices are not set yet for every resource: those lines are not billed.")
	}
	rows := make([][]string, 0, len(e.Lines))
	for _, l := range e.Lines {
		rows = append(rows, []string{l.Service, l.Resource, paasQty(l.Quantity) + " " + l.Unit, paasMoney(l.Hourly), paasMoney(l.Monthly)})
	}
	p.Table([]string{"Service", "Resource", "Quantity", "Hourly (" + cur + ")", "Monthly (" + cur + ")"}, rows)
	if e.MaxMonthly != nil {
		total := paasMoney(e.MaxMonthly)
		if e.MinMonthly != nil && *e.MinMonthly != *e.MaxMonthly {
			total = paasMoney(e.MinMonthly) + " to " + total
		}
		fmt.Printf("Total: %s %s a month (%d hours; hourly %s to %s)\n", total, cur, e.Hours, paasMoney(e.MinHourly), paasMoney(e.MaxHourly))
	}
}

// ─── the command group ───────────────────────────────────────────────────────

func newPaaSCmd() *cobra.Command {
	p := &product{name: "arianet paas", prefix: api.PaaSPrefix,
		scopes: "baas:projects:read (list, status, access, quota, estimate, builders, services list/show, instances, logs, metrics, logs download, env list/resolved, env-groups list/show/linked, registry list, drains list, domains list/dns-check, templates, addons list, project plan, costs, releases, builds, previews list, deploys, events, notifications, alerts, budget), " +
			"baas:apps:manage (deploy, create, delete, link-project, services create/update/delete, starter, project apply, addons add, env set/unset, env-groups create/delete/set/unset/link/unlink, registry add/rm, drains add/update/rm/test, scale, domains add/verify/auto-dns/remove, pause, resume, redeploy, rollback, repository connect/update/build/disconnect/rotate-hook, previews enable/disable/delete, notifications set/rotate-secret/test, budget set/remove; " +
			"repository connect --git-connection also needs git:connections:use)",
		base: func() string { return os.Getenv(EnvBaaSAPIBase) }}
	s := &paas{p: p}
	cmd := p.group("paas", "Arianet App Platform (PaaS): deploy and run apps from your source, git or an image",
		`Arianet App Platform runs your application: web, worker and cron services built from your
source (no Dockerfile needed: the language is detected on the platform; your own Dockerfile
wins), from a GitHub or GitLab repository, or from a container image. Each app answers at
https://<app>.paas.arianet.app and on your own domains. Services are billed per hour for the
CPU, memory and volume they reserve (a scale-to-zero web service only while it runs) plus
egress traffic, from the wallet; costs shows the same lines as the invoice.

Quick start, in your project's folder:

  arianet paas deploy

The first deploy creates the app (named after the folder) and links the folder to it in
.arianet/app.json; later commands run there use that app, or take --app <name>.
arianet.yaml (or docker-compose.yml) at the root describes several services at once.

From a repository, with a GitHub/GitLab identity linked to the account once (arianet git):

  arianet paas repository connect --git-connection 17 --repo acme/shop --branch main --deploy

arianet apps is the same command.`, "apps")
	cmd.PersistentFlags().StringVar(&s.app, "app", "", "the app (default: the directory's link, .arianet/app.json)")

	cmd.AddCommand(
		s.deployCmd(),
		s.appsCmd(),
		s.statusCmd(),
		s.logsCmd(),
		s.envCmd(),
		s.envGroupsCmd(),
		s.registryCmd(),
		s.drainsCmd(),
		s.scaleCmd(),
		s.domainsCmd(),
		s.templatesCmd(),
		s.costsCmd(),
		s.releasesCmd(),
		s.rollbackCmd(),
		s.buildsCmd(),
		s.deploysCmd(),
		s.eventsCmd(),
		s.notificationsCmd(),
		s.alertsCmd(),
		s.budgetCmd(),
		s.repositoryCmd(),
		s.previewsCmd(),
		s.accessCmd(),
		s.quotaCmd(),
		s.estimateCmd(),
		s.buildersCmd(),
		s.linkCmd(),
		s.servicesCmd(),
		s.instancesCmd(),
		s.starterCmd(),
		s.projectCmd(),
		s.metricsCmd(),
		s.addonsCmd(),
		s.analyzeCmd(),
		s.requirementsCmd(),
		s.serviceActionCmd("pause", "Stop a service (no instances); its volume and releases are kept, only the volume is billed", "/pause", "paused"),
		s.serviceActionCmd("resume", "Start a paused service again", "/resume", "resumed"),
		s.serviceActionCmd("redeploy", "Apply a service again with its live release (a restart)", "/redeploy", "being redeployed"),
		p.apiCmd(),
	)
	return cmd
}

// ─── apps ────────────────────────────────────────────────────────────────────

var paasAppCols = []col{{header: "Name", key: "name"}, {header: "Status", key: "status"}, {header: "URL", key: "url"},
	{header: "Region", key: "region"}, {header: "Created", key: "created_at"}}

func (s *paas) appsCmd() *cobra.Command {
	list := &cobra.Command{
		Use: "list", Aliases: []string{"ls"}, Short: "List your apps",
		Example: "  arianet paas apps list\n  arianet paas apps list -o json",
		Args:    cobra.NoArgs,
		RunE: func(cmd *cobra.Command, args []string) error {
			cc, err := s.client()
			if err != nil {
				return nil
			}
			var raw json.RawMessage
			if err := cc.Get("/apps", nil, &raw); err != nil {
				return paasAPIError(err)
			}
			printAnswer(raw, paasAppCols)
			return nil
		},
	}
	var project int64
	create := &cobra.Command{
		Use: "create <name>", Short: "Create an empty app (add services with deploy, a template or arianet.yaml)",
		Example: "  arianet paas apps create shop\n  arianet paas apps create shop --project 12",
		Args:    cobra.ExactArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			name, err := s.resolveApp(args)
			if err != nil {
				return err
			}
			cc, err := s.client()
			if err != nil {
				return nil
			}
			body := map[string]any{"name": name}
			if project > 0 {
				body["project_id"] = project
			}
			var a paasApp
			raw, err := paasSend(cc, "POST", "/apps", body, &a)
			if err != nil {
				return paasAPIError(err)
			}
			if jsonMode() {
				printRawJSON(raw)
				return nil
			}
			printer.Success(fmt.Sprintf("App %s created: %s", a.Name, a.URL))
			return nil
		},
	}
	create.Flags().Int64Var(&project, "project", 0, "link a BaaS project: its URL and anon key reach the services")
	var yes bool
	del := &cobra.Command{
		Use: "delete <name>", Aliases: []string{"rm"},
		Short:   "Delete an app with its services, volumes and domains (it stops serving and being billed at once)",
		Example: "  arianet paas apps delete shop\n  arianet paas apps delete shop --yes",
		Args:    cobra.ExactArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			name, err := s.resolveApp(args)
			if err != nil {
				return err
			}
			if !yes && !typedName(fmt.Sprintf("Delete app %s with every service, volume and domain? Type its name to confirm", name), name) {
				printer.Info("Cancelled.")
				return nil
			}
			cc, err := s.client()
			if err != nil {
				return nil
			}
			raw, err := paasSend(cc, "DELETE", appPath(name), nil, nil)
			if err != nil {
				return paasAPIError(err)
			}
			if jsonMode() && len(raw) > 0 {
				printRawJSON(raw)
				return nil
			}
			printer.Success(fmt.Sprintf("App %s is being deleted.", name))
			return nil
		},
	}
	del.Flags().BoolVarP(&yes, "yes", "y", false, "skip typing the name")
	return subgroup("apps", "List, create and delete apps", []string{"app"}, list, create, del)
}

// typedName asks for name to be typed (on stdin) and reports a match.
func typedName(prompt, name string) bool {
	fmt.Fprintf(os.Stderr, "%s: ", prompt)
	var got string
	_, _ = fmt.Fscanln(os.Stdin, &got)
	return strings.TrimSpace(got) == name
}

func (s *paas) statusCmd() *cobra.Command {
	return &cobra.Command{
		Use: "status [app]", Aliases: []string{"get", "show"},
		Short:   "An app's services: kind, status, resources, scaling and the URL",
		Example: "  arianet paas status\n  arianet paas status shop -o json",
		Args:    cobra.MaximumNArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			name, err := s.resolveApp(args)
			if err != nil {
				return err
			}
			cc, err := s.client()
			if err != nil {
				return nil
			}
			var a paasApp
			raw, err := paasGet(cc, appPath(name), nil, &a)
			if err != nil {
				return paasAPIError(err)
			}
			if jsonMode() {
				printRawJSON(raw)
				return nil
			}
			printAppStatus(a)
			return nil
		},
	}
}

func printAppStatus(a paasApp) {
	p := printer.New(cfg.Output)
	fmt.Printf("App %s (%s, %s): %s\n", a.Name, a.Region, a.Status, a.URL)
	if len(a.Services) == 0 {
		printer.Info("No services yet: arianet paas deploy, a template or arianet.yaml adds them.")
		return
	}
	rows := make([][]string, 0, len(a.Services))
	for _, sv := range a.Services {
		scale := fmt.Sprintf("%d-%d", sv.InstancesMin, sv.InstancesMax)
		if sv.AlwaysOn {
			scale += " always on"
		} else if sv.Kind == "web" && sv.InstancesMin == 0 {
			scale += " scale to zero"
		}
		vol := "-"
		if sv.VolumeGB > 0 {
			vol = fmt.Sprintf("%d GB", sv.VolumeGB)
			if sv.VolumeMount != nil {
				vol += " at " + *sv.VolumeMount
			}
		}
		src := sv.Build.Builder
		if sv.Image != nil && *sv.Image != "" {
			src = *sv.Image
		}
		release := "-"
		if sv.LiveRelease != nil {
			release = "#" + strconv.FormatInt(*sv.LiveRelease, 10)
		}
		rows = append(rows, []string{sv.Name, sv.Kind, sv.Status, paasCPU(sv.CPUMillis), paasMem(sv.MemoryMB), scale, vol, src, release})
	}
	p.Table([]string{"Service", "Kind", "Status", "CPU", "Memory", "Instances", "Volume", "Source", "Release"}, rows)
}

// ─── env ─────────────────────────────────────────────────────────────────────

// paasEnvVar is one variable as the API lists it: a secret's value never comes
// back; a plain variable's does (APIs before the flag list no "secret": all secret).
type paasEnvVar struct {
	Name      string  `json:"name"`
	SHA256    string  `json:"sha256"`
	Secret    *bool   `json:"secret"`
	Value     *string `json:"value"`
	Scope     string  `json:"scope"`
	UpdatedAt string  `json:"updated_at"`
}

// envScope is a variable's scope as listed (APIs before scopes list none: run).
func (v paasEnvVar) envScope() string {
	if v.Scope == "" {
		return "run"
	}
	return v.Scope
}

// paasEnvScopes are the scopes a variable can have: run (the running
// service only, the default), build (the build only) or both.
var paasEnvScopes = map[string]bool{"run": true, "build": true, "both": true}

func checkEnvScope(scope string) error {
	if scope != "" && !paasEnvScopes[scope] {
		return fmt.Errorf("--scope is run, build or both, not %q", scope)
	}
	return nil
}

func (v paasEnvVar) secret() bool { return v.Secret == nil || *v.Secret }

// envBody is the PUT body: the map form stores every value as a secret (every
// API version takes it); plain values and a scope need the per-variable form.
func envBody(pairs []envPair, plain bool, scope string) map[string]any {
	if !plain && scope == "" {
		env := make(map[string]string, len(pairs))
		for _, p := range pairs {
			env[p.name] = p.value
		}
		return map[string]any{"env": env}
	}
	vars := make([]map[string]any, 0, len(pairs))
	for _, p := range pairs {
		v := map[string]any{"name": p.name, "value": p.value, "secret": !plain}
		if scope != "" {
			v["scope"] = scope
		}
		vars = append(vars, v)
	}
	return map[string]any{"vars": vars}
}

type envPair struct{ name, value string }

// parseDotEnv reads NAME=value lines (# comments, blank lines and "export " are
// skipped; one pair of surrounding quotes is removed); the later of two equal
// names wins. bad holds the lines that are not a pair.
func parseDotEnv(text string) (pairs []envPair, bad []string) {
	at := map[string]int{}
	for _, raw := range strings.Split(strings.ReplaceAll(text, "\r\n", "\n"), "\n") {
		line := strings.TrimSpace(raw)
		if line == "" || strings.HasPrefix(line, "#") {
			continue
		}
		k, v, ok := strings.Cut(line, "=")
		k = strings.TrimSpace(strings.TrimPrefix(k, "export "))
		if !ok || !paasEnvName.MatchString(k) {
			bad = append(bad, line)
			continue
		}
		v = strings.TrimSpace(v)
		if len(v) >= 2 && (v[0] == '"' || v[0] == '\'') && v[len(v)-1] == v[0] {
			v = v[1 : len(v)-1]
		}
		if i, seen := at[k]; seen {
			pairs[i].value = v
			continue
		}
		at[k] = len(pairs)
		pairs = append(pairs, envPair{k, v})
	}
	return pairs, bad
}

var paasEnvName = regexp.MustCompile(`^[A-Za-z_][A-Za-z0-9_]*$`)

func (s *paas) envCmd() *cobra.Command {
	var service string
	path := func(app string) string {
		if service != "" {
			return servicePath(app, service) + "/env"
		}
		return appPath(app) + "/env"
	}
	var show bool
	list := &cobra.Command{
		Use: "list", Aliases: []string{"ls"}, Short: "The variables: name, secret or plain, digest; --show prints plain values",
		Long: "Lists the variables. A secret's value is never shown again (only its SHA-256); a plain variable's\n" +
			"value is masked unless --show is given.",
		Example: "  arianet paas env list\n  arianet paas env list --show\n  arianet paas env list --service worker",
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
			var vars []paasEnvVar
			raw, err := paasGet(cc, path(app), nil, &vars)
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
				kind, value := "secret", "•••"
				if !v.secret() {
					kind = "plain"
					if show && v.Value != nil {
						value = *v.Value
					}
				}
				rows = append(rows, []string{v.Name, kind, v.envScope(), value, v.SHA256, v.UpdatedAt})
			}
			printer.New(cfg.Output).Table([]string{"Name", "Type", "Scope", "Value", "SHA-256", "Updated"}, rows)
			return nil
		},
	}
	list.Flags().BoolVar(&show, "show", false, "print plain variables' values (a secret's value is never shown)")

	var secret, plain bool
	var scope string
	set := &cobra.Command{
		Use: "set NAME=value...", Short: "Set variables (the others are kept); secret unless --plain",
		Long: "Sets variables; the others are kept. Every value is a secret (never shown again) unless --plain is\n" +
			"given. Services get them at their next release (arianet paas redeploy).\n\n" +
			"--scope says where a variable reaches: run (the running service, the default), build (the build only,\n" +
			"as a build argument) or both.\n\n" +
			"A value may refer to another service's variable as ${{service.NAME}} (e.g. ${{db.PASSWORD}}) or to a\n" +
			"platform value as ${{ARIANET_APP_URL}}; references resolve at deploy time, and a change to a referenced\n" +
			"variable redeploys the services that use it. arianet paas env resolved shows the result.",
		Example: "  arianet paas env set DATABASE_URL=postgres://... --secret\n  arianet paas env set APP_ENV=production LOG_LEVEL=info --plain\n" +
			"  arianet paas env set --service worker QUEUE=high\n  arianet paas env set NPM_TOKEN=... --scope build\n" +
			"  arianet paas env set --service web 'DB_PASSWORD=${{db.PASSWORD}}'",
		Args: cobra.MinimumNArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			if secret && plain {
				return errors.New("give --secret or --plain, not both")
			}
			if err := checkEnvScope(scope); err != nil {
				return err
			}
			var pairs []envPair
			for _, a := range args {
				k, v, ok := strings.Cut(a, "=")
				if !ok || strings.TrimSpace(k) == "" {
					return fmt.Errorf("%q is not NAME=value", a)
				}
				pairs = append(pairs, envPair{strings.TrimSpace(k), v})
			}
			return s.putEnv(path, pairs, plain, scope)
		},
	}
	set.Flags().BoolVar(&secret, "secret", false, "store the values as secrets (the default)")
	set.Flags().BoolVar(&plain, "plain", false, "store the values as plain variables (shown in the panel and by env list --show)")
	set.Flags().StringVar(&scope, "scope", "", "where the values reach: run (the running service, default), build or both")

	var importPlain, importYes bool
	var importScope string
	imp := &cobra.Command{
		Use: "import FILE", Short: "Set the variables of a .env file after a preview",
		Long: "Reads NAME=value lines from FILE (- for standard input), prints what will be added or replaced, and\n" +
			"sets them in one change after you confirm (--yes skips the question). Values are secrets unless --plain.",
		Example: "  arianet paas env import .env\n  arianet paas env import .env.production --yes\n  cat .env | arianet paas env import - --yes",
		Args:    cobra.ExactArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			var b []byte
			var err error
			if args[0] == "-" {
				b, err = io.ReadAll(cmd.InOrStdin())
			} else {
				b, err = os.ReadFile(args[0])
			}
			if err != nil {
				return err
			}
			pairs, bad := parseDotEnv(string(b))
			for _, line := range bad {
				printer.Warn("Skipped, not NAME=value: " + line)
			}
			if len(pairs) == 0 {
				return errors.New("no NAME=value lines in " + args[0])
			}
			app, err := s.resolveApp(nil)
			if err != nil {
				return err
			}
			cc, err := s.client()
			if err != nil {
				return nil
			}
			var current []paasEnvVar
			if _, err := paasGet(cc, path(app), nil, &current); err != nil {
				return paasAPIError(err)
			}
			have := map[string]bool{}
			for _, v := range current {
				have[v.Name] = true
			}
			kind := "secret"
			if importPlain {
				kind = "plain"
			}
			rows := make([][]string, 0, len(pairs))
			for _, p := range pairs {
				action := "add"
				if have[p.name] {
					action = "replace"
				}
				value := "•••"
				if importPlain {
					value = p.value
				}
				rows = append(rows, []string{p.name, action, kind, value})
			}
			if !jsonMode() {
				printer.New(cfg.Output).Table([]string{"Name", "Action", "Type", "Value"}, rows)
			}
			if !importYes && !confirm(fmt.Sprintf("Set %d variable(s) on %s?", len(pairs), app)) {
				printer.Info("Cancelled.")
				return nil
			}
			if err := checkEnvScope(importScope); err != nil {
				return err
			}
			return s.putEnv(path, pairs, importPlain, importScope)
		},
	}
	imp.Flags().BoolVar(&importPlain, "plain", false, "store the values as plain variables")
	imp.Flags().BoolVarP(&importYes, "yes", "y", false, "skip the confirmation prompt")
	imp.Flags().StringVar(&importScope, "scope", "", "where the values reach: run (default), build or both")

	var all, yes bool
	unset := &cobra.Command{
		Use: "unset NAME... | --all", Short: "Remove variables",
		Example: "  arianet paas env unset LOG_LEVEL\n  arianet paas env unset --all --yes",
		RunE: func(cmd *cobra.Command, args []string) error {
			if all == (len(args) > 0) {
				return errors.New("give variable names or --all")
			}
			app, err := s.resolveApp(nil)
			if err != nil {
				return err
			}
			if all && !yes && !confirm("Remove every variable of "+app+"?") {
				printer.Info("Cancelled.")
				return nil
			}
			cc, err := s.client()
			if err != nil {
				return nil
			}
			if all {
				if _, err := paasSend(cc, "DELETE", path(app), nil, nil); err != nil {
					return paasAPIError(err)
				}
				printer.Success("Every variable removed.")
				return nil
			}
			for _, n := range args {
				if _, err := paasSend(cc, "DELETE", path(app)+"/"+url.PathEscape(n), nil, nil); err != nil {
					return paasAPIError(err)
				}
			}
			printer.Success(fmt.Sprintf("%d variable(s) removed.", len(args)))
			return nil
		},
	}
	unset.Flags().BoolVar(&all, "all", false, "remove every variable")
	unset.Flags().BoolVarP(&yes, "yes", "y", false, "skip the confirmation prompt")
	g := subgroup("env", "The app's (or a service's) environment variables and secrets", nil, list, set, imp, unset,
		s.envResolvedCmd(&service))
	g.PersistentFlags().StringVar(&service, "service", "", "a service's own variables (they win over the app's); default the app's")
	return g
}

// putEnv sets pairs in one change.
func (s *paas) putEnv(path func(string) string, pairs []envPair, plain bool, scope string) error {
	app, err := s.resolveApp(nil)
	if err != nil {
		return err
	}
	cc, err := s.client()
	if err != nil {
		return nil
	}
	raw, err := paasSend(cc, "PUT", path(app), envBody(pairs, plain, scope), nil)
	if err != nil {
		return paasAPIError(err)
	}
	if jsonMode() {
		printRawJSON(raw)
		return nil
	}
	kind := "secret"
	if plain {
		kind = "plain"
	}
	if scope != "" {
		kind += " " + scope
	}
	printer.Success(fmt.Sprintf("%d %s variable(s) set; services get them at their next release (arianet paas redeploy).", len(pairs), kind))
	return nil
}

// ─── scale ───────────────────────────────────────────────────────────────────

func (s *paas) scaleCmd() *cobra.Command {
	var service string
	var cpu, mem, minI, maxI, vol int64
	var alwaysOn, scaleToZero, dryRun bool
	cmd := &cobra.Command{
		Use:   "scale",
		Short: "Change a service's CPU, memory, instances, always-on and volume; prints the new price",
		Long: `Change a service's resources. Only the flags given change. A scale-to-zero web service stops when
idle and is billed only while it runs; --always-on keeps at least one instance. A volume grows,
never shrinks, and a service with a volume runs one instance. The new price is printed after the
change; --dry-run prints the price of the new settings and changes nothing.`,
		Example: `  arianet paas scale --cpu 1000 --memory 2048
  arianet paas scale --cpu 1000 --memory 2048 --dry-run
  arianet paas scale --service web --min 1 --max 3 --always-on
  arianet paas scale --service db --volume 20`,
		Args: cobra.NoArgs,
		RunE: func(cmd *cobra.Command, args []string) error {
			if alwaysOn && scaleToZero {
				return errors.New("--always-on and --scale-to-zero cannot be combined")
			}
			body := map[string]any{}
			f := cmd.Flags()
			if f.Changed("cpu") {
				body["cpu_millis"] = cpu
			}
			if f.Changed("memory") {
				body["memory_mb"] = mem
			}
			if f.Changed("min") {
				body["instances_min"] = minI
			}
			if f.Changed("max") {
				body["instances_max"] = maxI
			}
			if f.Changed("volume") {
				body["volume_gb"] = vol
			}
			if alwaysOn {
				body["always_on"] = true
			}
			if scaleToZero {
				body["always_on"] = false
				if !f.Changed("min") {
					body["instances_min"] = 0
				}
			}
			if len(body) == 0 {
				return errors.New("nothing to change: give --cpu, --memory, --min, --max, --always-on, --scale-to-zero or --volume")
			}
			app, err := s.resolveApp(nil)
			if err != nil {
				return err
			}
			cc, err := s.client()
			if err != nil {
				return nil
			}
			if dryRun {
				var cur paasService
				if _, err := paasGet(cc, servicePath(app, service), nil, &cur); err != nil {
					return paasAPIError(err)
				}
				next := map[string]any{"name": cur.Name, "kind": cur.Kind, "cpu_millis": cur.CPUMillis, "memory_mb": cur.MemoryMB,
					"instances_min": cur.InstancesMin, "instances_max": cur.InstancesMax, "always_on": cur.AlwaysOn, "volume_gb": cur.VolumeGB}
				for k, v := range body {
					next[k] = v
				}
				var est paasEstimate
				raw, err := paasSend(cc, "POST", "/apps/estimate", map[string]any{"services": []map[string]any{next}}, &est)
				if err != nil {
					return paasAPIError(err)
				}
				if jsonMode() {
					printRawJSON(raw)
					return nil
				}
				printer.Info(fmt.Sprintf("Service %s with the new settings (nothing changed):", service))
				printEstimate(est)
				return nil
			}
			var sv paasService
			raw, err := paasSend(cc, "PATCH", servicePath(app, service), body, &sv)
			if err != nil {
				return paasAPIError(err)
			}
			if jsonMode() {
				printRawJSON(raw)
				return nil
			}
			printer.Success(fmt.Sprintf("Service %s: %s, %s, %d-%d instances%s.", sv.Name, paasCPU(sv.CPUMillis), paasMem(sv.MemoryMB),
				sv.InstancesMin, sv.InstancesMax, map[bool]string{true: ", always on", false: ""}[sv.AlwaysOn]))
			var est paasEstimate
			if _, err := paasSend(cc, "POST", "/apps/estimate", map[string]any{"services": []map[string]any{{
				"name": sv.Name, "kind": sv.Kind, "cpu_millis": sv.CPUMillis, "memory_mb": sv.MemoryMB, "instances_min": sv.InstancesMin,
				"instances_max": sv.InstancesMax, "always_on": sv.AlwaysOn, "volume_gb": sv.VolumeGB}}}, &est); err == nil {
				printEstimate(est)
			}
			return nil
		},
	}
	f := cmd.Flags()
	f.StringVar(&service, "service", "web", "the service")
	f.Int64Var(&cpu, "cpu", 0, "one instance's CPU in millicores (100 or more, steps of 50; 1000 = 1 vCPU)")
	f.Int64Var(&mem, "memory", 0, "one instance's memory in MB")
	f.Int64Var(&minI, "min", 0, "instances at least (0: a web service scales to zero)")
	f.Int64Var(&maxI, "max", 0, "instances at most")
	f.BoolVar(&alwaysOn, "always-on", false, "keep at least one instance running (billed every hour)")
	f.BoolVar(&scaleToZero, "scale-to-zero", false, "stop when idle, billed only while running (web services)")
	f.Int64Var(&vol, "volume", 0, "the persistent volume's size in GB (grows, never shrinks)")
	f.BoolVar(&dryRun, "dry-run", false, "print the price of the new settings; change nothing")
	return cmd
}

// ─── domains ─────────────────────────────────────────────────────────────────

type paasDomain struct {
	Hostname string  `json:"hostname"`
	State    string  `json:"state"`
	Error    *string `json:"error"`
	Records  []struct {
		Type  string `json:"type"`
		Name  string `json:"name"`
		Value string `json:"value"`
	} `json:"records"`
}

func printDomain(d paasDomain) {
	fmt.Printf("%s: %s\n", d.Hostname, d.State)
	if d.Error != nil && *d.Error != "" {
		fmt.Printf("  %s\n", *d.Error)
	}
	wildcard := strings.HasPrefix(d.Hostname, "*.")
	if wildcard {
		fmt.Printf("  A wildcard: it serves every name one level under %s (not deeper, not %s itself).\n", d.Hostname[2:], d.Hostname[2:])
	}
	if d.State != "active" && len(d.Records) > 0 {
		if wildcard {
			fmt.Println("Add these records at the domain's DNS by hand (the wildcard CNAME routes the names to the app, the TXT proves the domain is yours, the _acme-challenge CNAME lets its certificate be issued):")
		} else {
			fmt.Println("Add these records at the domain's DNS (the CNAME routes it to the app, the TXT proves it is yours):")
		}
		rows := make([][]string, 0, len(d.Records))
		for _, r := range d.Records {
			rows = append(rows, []string{r.Type, r.Name, r.Value})
		}
		printer.New(cfg.Output).Table([]string{"Type", "Name", "Value"}, rows)
		verify := d.Hostname
		if wildcard {
			verify = "'" + verify + "'"
		}
		fmt.Printf("Then: arianet paas domains verify %s (they are also checked every few minutes).\n", verify)
	}
}

func (s *paas) domainsCmd() *cobra.Command {
	one := func(use, short, example, method, suffix, done string) *cobra.Command {
		return &cobra.Command{
			Use: use, Short: short, Example: example, Args: cobra.ExactArgs(1),
			RunE: func(cmd *cobra.Command, args []string) error {
				app, err := s.resolveApp(nil)
				if err != nil {
					return err
				}
				host := strings.ToLower(strings.TrimSpace(args[0]))
				if host == "" || strings.ContainsAny(host, "/ ") || strings.Contains(strings.TrimPrefix(host, "*."), "*") {
					return fmt.Errorf("invalid hostname %q (a wildcard is *.<host>, e.g. *.shop.example.com)", args[0])
				}
				cc, err := s.client()
				if err != nil {
					return nil
				}
				path := appPath(app) + "/domains"
				var body any
				if method == "POST" && suffix == "" {
					body = map[string]any{"hostname": host}
				} else {
					path += "/" + url.PathEscape(host) + suffix
				}
				var d paasDomain
				raw, err := paasSend(cc, method, path, body, &d)
				if err != nil {
					return paasAPIError(err)
				}
				if jsonMode() && len(raw) > 0 {
					printRawJSON(raw)
					return nil
				}
				if method == "DELETE" {
					printer.Success(fmt.Sprintf(done, host))
					return nil
				}
				printDomain(d)
				return nil
			},
		}
	}
	list := &cobra.Command{
		Use: "list", Aliases: []string{"ls"}, Short: "The app's custom domains, their state and DNS records",
		Example: "  arianet paas domains list", Args: cobra.NoArgs,
		RunE: func(cmd *cobra.Command, args []string) error {
			app, err := s.resolveApp(nil)
			if err != nil {
				return err
			}
			cc, err := s.client()
			if err != nil {
				return nil
			}
			var ds []paasDomain
			raw, err := paasGet(cc, appPath(app)+"/domains", nil, &ds)
			if err != nil {
				return paasAPIError(err)
			}
			if jsonMode() {
				printRawJSON(raw)
				return nil
			}
			if len(ds) == 0 {
				printer.Info("No custom domain: arianet paas domains add www.example.com")
				return nil
			}
			for _, d := range ds {
				printDomain(d)
			}
			return nil
		},
	}
	var yes bool
	remove := one("remove <hostname>", "Disconnect a custom domain", "  arianet paas domains remove www.example.com --yes", "DELETE", "", "Domain %s disconnected.")
	inner := remove.RunE
	remove.Aliases = []string{"rm"}
	remove.RunE = func(cmd *cobra.Command, args []string) error {
		if !yes && !confirm("Disconnect "+args[0]+"?") {
			printer.Info("Cancelled.")
			return nil
		}
		return inner(cmd, args)
	}
	remove.Flags().BoolVarP(&yes, "yes", "y", false, "skip the confirmation prompt")
	dns := s.domainDNSCmds()
	return subgroup("domains", "Custom domains (also wildcards *.<host>): add, verify (CNAME + TXT), automatic DNS, remove", []string{"domain"},
		list,
		one("add <hostname>", "Connect a custom domain (or a wildcard *.<host>) and print the DNS records to add",
			"  arianet paas domains add www.example.com\n  arianet paas domains add '*.shop.example.com'", "POST", "", ""),
		one("verify <hostname>", "Check the domain's records now", "  arianet paas domains verify www.example.com", "POST", "/verify", ""),
		dns[0], dns[1],
		remove)
}

// ─── templates ───────────────────────────────────────────────────────────────

type paasTemplate struct {
	Slug     string `json:"slug"`
	Name     string `json:"name"`
	Category string `json:"category"`
	Summary  string `json:"summary"`
	Services []struct {
		paasService
		Env        []string `json:"env"`
		FromSource bool     `json:"from_source"`
	} `json:"services"`
	Estimate paasEstimate `json:"estimate"`
	Warnings []string     `json:"warnings"`
}

func printTemplate(t paasTemplate) {
	fmt.Printf("%s (%s, %s): %s\n", t.Name, t.Slug, t.Category, t.Summary)
	monthly := map[string]float64{}
	priced := map[string]bool{}
	for _, l := range t.Estimate.Lines {
		if l.Monthly != nil {
			monthly[l.Service] += *l.Monthly
			priced[l.Service] = true
		}
	}
	cur := paasCurrency(t.Estimate.Currency)
	rows := make([][]string, 0, len(t.Services))
	for _, sv := range t.Services {
		src := "image"
		if sv.FromSource {
			src = "your code"
		}
		vol := "-"
		if sv.VolumeGB > 0 {
			vol = fmt.Sprintf("%d GB", sv.VolumeGB)
		}
		m := "-"
		if priced[sv.Name] {
			v := monthly[sv.Name]
			m = paasMoney(&v)
		}
		rows = append(rows, []string{sv.Name, sv.Kind, paasCPU(sv.CPUMillis), paasMem(sv.MemoryMB), fmt.Sprintf("%d-%d", sv.InstancesMin, sv.InstancesMax), vol, src, m})
	}
	printer.New(cfg.Output).Table([]string{"Service", "Kind", "CPU", "Memory", "Instances", "Volume", "Source", "Monthly (" + cur + ")"}, rows)
	printEstimate(t.Estimate)
	for _, w := range t.Warnings {
		printer.Warn(w)
	}
}

func (s *paas) templatesCmd() *cobra.Command {
	list := &cobra.Command{
		Use: "list", Aliases: []string{"ls"}, Short: "The one-click templates: CMSs, tools, frameworks and databases",
		Example: "  arianet paas templates list", Args: cobra.NoArgs,
		RunE: func(cmd *cobra.Command, args []string) error {
			cc, err := s.client()
			if err != nil {
				return nil
			}
			var raw json.RawMessage
			if err := cc.Get("/app-templates", nil, &raw); err != nil {
				return paasAPIError(err)
			}
			printAnswer(raw, []col{{header: "Slug", key: "slug"}, {header: "Name", key: "name"}, {header: "Category", key: "category"}, {header: "Summary", key: "summary"}})
			return nil
		},
	}
	show := &cobra.Command{
		Use: "show <slug>", Aliases: []string{"get"}, Short: "A template's services with their CPU, memory, volume and monthly price, and the total",
		Example: "  arianet paas templates show wordpress", Args: cobra.ExactArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			cc, err := s.client()
			if err != nil {
				return nil
			}
			var t paasTemplate
			raw, err := paasGet(cc, "/app-templates/"+url.PathEscape(args[0]), nil, &t)
			if err != nil {
				return paasAPIError(err)
			}
			if jsonMode() {
				printRawJSON(raw)
				return nil
			}
			printTemplate(t)
			fmt.Printf("Create it: arianet paas deploy --template %s --app <name>\n", t.Slug)
			return nil
		},
	}
	return subgroup("templates", "One-click templates (WordPress, Laravel, Django, Node, Redis, ...)", []string{"template"}, list, show)
}

// ─── costs ───────────────────────────────────────────────────────────────────

type paasCosts struct {
	Currency      *string  `json:"currency"`
	Priced        bool     `json:"priced"`
	CurrentHour   *float64 `json:"current_hour"`
	Today         *float64 `json:"today"`
	MonthToDate   *float64 `json:"month_to_date"`
	ForecastMonth *float64 `json:"forecast_month"`
	From          string   `json:"from"`
	To            string   `json:"to"`
	Lines         []struct {
		App       string   `json:"app"`
		Service   string   `json:"service"`
		Resource  string   `json:"resource"`
		Quantity  float64  `json:"quantity"`
		Unit      string   `json:"unit"`
		UnitPrice *float64 `json:"unit_price"`
		Amount    *float64 `json:"amount"`
	} `json:"lines"`
}

func (s *paas) costsCmd() *cobra.Command {
	var all bool
	cmd := &cobra.Command{
		Use:   "costs",
		Short: "What your apps cost this hour, today, the month to date and the month's forecast, line by line as on the invoice",
		Long: `Print the cost of one app (the linked one, or --app) or of every app (--all): this hour so far,
today, the month to date and its forecast (UTC), and the month's lines per service and resource
(CPU, memory, volume, egress) with their quantity, unit price and amount: the lines of the invoice.`,
		Example: "  arianet paas costs\n  arianet paas costs --all\n  arianet paas costs --app shop -o json",
		Args:    cobra.NoArgs,
		RunE: func(cmd *cobra.Command, args []string) error {
			path := "/apps/costs"
			if !all {
				app, err := s.resolveApp(nil)
				if err != nil {
					return err
				}
				path = appPath(app) + "/costs"
			}
			cc, err := s.client()
			if err != nil {
				return nil
			}
			var c paasCosts
			raw, err := paasGet(cc, path, nil, &c)
			if err != nil {
				return paasAPIError(err)
			}
			if jsonMode() {
				printRawJSON(raw)
				return nil
			}
			cur := paasCurrency(c.Currency)
			if !c.Priced {
				printer.Warn("A resource has no price yet: its amounts are left out (not billed).")
			}
			fmt.Printf("This hour: %s  Today: %s  Month to date: %s  Forecast for the month: %s  (%s, UTC %s to %s)\n",
				paasMoney(c.CurrentHour), paasMoney(c.Today), paasMoney(c.MonthToDate), paasMoney(c.ForecastMonth), cur, c.From, c.To)
			if len(c.Lines) == 0 {
				printer.Info("No usage this month.")
				return nil
			}
			rows := make([][]string, 0, len(c.Lines))
			for _, l := range c.Lines {
				rows = append(rows, []string{l.App, l.Service, l.Resource, paasQty(l.Quantity) + " " + l.Unit, paasMoney(l.UnitPrice), paasMoney(l.Amount)})
			}
			printer.New(cfg.Output).Table([]string{"App", "Service", "Resource", "Quantity", "Unit price (" + cur + ")", "Amount (" + cur + ")"}, rows)
			return nil
		},
	}
	cmd.Flags().BoolVar(&all, "all", false, "every app of the account")
	return cmd
}

// ─── releases, rollback, builds, service actions ─────────────────────────────

func (s *paas) releasesCmd() *cobra.Command {
	var service string
	cmd := &cobra.Command{
		Use: "releases", Short: "A service's releases (newest first): the images it ran or runs",
		Example: "  arianet paas releases\n  arianet paas releases --service worker", Args: cobra.NoArgs,
		RunE: func(cmd *cobra.Command, args []string) error {
			app, err := s.resolveApp(nil)
			if err != nil {
				return err
			}
			cc, err := s.client()
			if err != nil {
				return nil
			}
			var raw json.RawMessage
			if err := cc.Get(servicePath(app, service)+"/releases", nil, &raw); err != nil {
				return paasAPIError(err)
			}
			if !jsonMode() {
				raw = releaseRollbackColumn(raw)
			}
			printAnswer(raw, []col{{header: "ID", key: "id"}, {header: "Live", key: "live"}, {header: "Build", key: "build_id"},
				{header: "Digest", key: "digest"}, {header: "Rollback", key: "rollback"}, {header: "Created", key: "created_at"}})
			return nil
		},
	}
	cmd.Flags().StringVar(&service, "service", "web", "the service")
	return cmd
}

// releaseRollbackColumn prepares the releases for the table: "digest" is the image's
// short digest (sha256:88f41c2f…), never a registry reference (an older API answered the
// full internal reference in image_ref), and "rollback" what a rollback to the release can
// restore. A release whose image the retention deleted can no longer be rolled back to;
// one made before settings were kept with releases restores code only.
func releaseRollbackColumn(raw json.RawMessage) json.RawMessage {
	var env map[string]any
	if json.Unmarshal(raw, &env) != nil {
		return raw
	}
	items, ok := env["data"].([]any)
	if !ok {
		return raw
	}
	for _, it := range items {
		r, ok := it.(map[string]any)
		if !ok {
			continue
		}
		digest, _ := r["digest"].(string)
		if digest == "" {
			ref, _ := r["image_ref"].(string)
			if i := strings.LastIndex(ref, "@"); i >= 0 {
				ref = ref[i+1:]
			}
			if strings.HasPrefix(ref, "sha256:") {
				digest = ref
			}
		}
		if len(digest) > len("sha256:")+12 {
			digest = digest[:len("sha256:")+12] + "…"
		}
		r["digest"] = digest
		delete(r, "image_ref")
		modes, _ := r["rollback_modes"].([]any)
		switch {
		case r["live"] == true:
			r["rollback"] = "-"
		case r["image_pruned"] == true:
			r["rollback"] = "no longer possible (image pruned)"
		case len(modes) > 1:
			r["rollback"] = "code, or code + settings (--with-settings)"
		default:
			r["rollback"] = "code"
		}
	}
	out, err := json.Marshal(env)
	if err != nil {
		return raw
	}
	return out
}

func (s *paas) rollbackCmd() *cobra.Command {
	var service string
	var yes, withSettings bool
	cmd := &cobra.Command{
		Use: "rollback <release-id>", Short: "Run one of a service's earlier releases again",
		Long: "Run one of a service's earlier releases again. By default only its code (image) comes back and the\n" +
			"service keeps its current settings. With --with-settings the settings the release ran with come back too:\n" +
			"variables, size, instances and autoscale, health check, start command and port; quota, budget and plan\n" +
			"are checked again. A release whose image was pruned by the image retention cannot be rolled back to.",
		Example: "  arianet paas releases\n  arianet paas rollback 41 --service web\n  arianet paas rollback 41 --with-settings", Args: cobra.ExactArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			if _, err := strconv.ParseInt(args[0], 10, 64); err != nil {
				return fmt.Errorf("release id %q is not a number (arianet paas releases)", args[0])
			}
			app, err := s.resolveApp(nil)
			if err != nil {
				return err
			}
			what := "code only, current settings kept"
			var body any
			if withSettings {
				what = "code and the release's settings"
				body = map[string]any{"mode": "code_and_settings"}
			}
			if !yes && !confirm(fmt.Sprintf("Roll service %s of %s back to release #%s (%s)?", service, app, args[0], what)) {
				printer.Info("Cancelled.")
				return nil
			}
			cc, err := s.client()
			if err != nil {
				return nil
			}
			raw, err := paasSend(cc, "POST", servicePath(app, service)+"/releases/"+args[0]+"/rollback", body, nil)
			if err != nil {
				return paasAPIError(err)
			}
			if jsonMode() {
				printRawJSON(raw)
				return nil
			}
			printer.Success(fmt.Sprintf("Service %s is rolling back to release #%s (%s).", service, args[0], what))
			return nil
		},
	}
	cmd.Flags().StringVar(&service, "service", "web", "the service")
	cmd.Flags().BoolVar(&withSettings, "with-settings", false, "also restore the settings the release ran with (variables, size, instances, health check, command, port)")
	cmd.Flags().BoolVarP(&yes, "yes", "y", false, "skip the confirmation prompt")
	return cmd
}

func (s *paas) buildsCmd() *cobra.Command {
	var service string
	list := &cobra.Command{
		Use: "list", Aliases: []string{"ls"}, Short: "The app's builds (newest 50)",
		Example: "  arianet paas builds list\n  arianet paas builds list --service web", Args: cobra.NoArgs,
		RunE: func(cmd *cobra.Command, args []string) error {
			app, err := s.resolveApp(nil)
			if err != nil {
				return err
			}
			cc, err := s.client()
			if err != nil {
				return nil
			}
			q := url.Values{}
			if service != "" {
				q.Set("service", service)
			}
			var raw json.RawMessage
			if err := cc.Get(appPath(app)+"/builds", q, &raw); err != nil {
				return paasAPIError(err)
			}
			printAnswer(raw, []col{{header: "ID", key: "id"}, {header: "Status", key: "status"}, {header: "Source", key: "source"},
				{header: "Builder", key: "builder"}, {header: "Commit", key: "commit"}, {header: "Error", key: "error_code"}, {header: "Created", key: "created_at"}})
			if !jsonMode() {
				var bs []paasBuild
				if paasData(raw, &bs) == nil {
					for _, b := range bs {
						if b.Status == "skipped" {
							printer.Info("skipped: the push changed no file under the service's watch paths (paths_unchanged); nothing was built or released.")
							break
						}
					}
				}
			}
			return nil
		},
	}
	list.Flags().StringVar(&service, "service", "", "only this service's builds")
	var followLog bool
	logCmd := &cobra.Command{
		Use: "log <build-id>", Short: "A build's output (fetch, build, push); --follow prints it as it is written",
		Example: "  arianet paas builds log 17\n  arianet paas builds log 17 --follow", Args: cobra.ExactArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			app, err := s.resolveApp(nil)
			if err != nil {
				return err
			}
			cc, err := s.client()
			if err != nil {
				return nil
			}
			if followLog && !jsonMode() {
				id, err := strconv.ParseInt(args[0], 10, 64)
				if err != nil || id <= 0 {
					return fmt.Errorf("%q is not a build id", args[0])
				}
				b, err := s.followBuild(cc, app, paasBuild{ID: id, Status: "building"}, time.Now().Add(paasWait))
				if err != nil {
					return paasAPIError(err)
				}
				msg := "Build " + args[0] + ": " + b.Status
				if b.Error != nil && *b.Error != "" {
					msg += ": " + *b.Error
				}
				printer.Info(msg)
				return nil
			}
			var l struct {
				Status string `json:"status"`
				Log    string `json:"log"`
			}
			raw, err := paasGet(cc, appPath(app)+"/builds/"+url.PathEscape(args[0])+"/log", nil, &l)
			if err != nil {
				return paasAPIError(err)
			}
			if jsonMode() {
				printRawJSON(raw)
				return nil
			}
			fmt.Print(printer.Clean(l.Log))
			if l.Log != "" && !strings.HasSuffix(l.Log, "\n") {
				fmt.Println()
			}
			printer.Info("Build " + args[0] + ": " + l.Status)
			return nil
		},
	}
	logCmd.Flags().BoolVarP(&followLog, "follow", "f", false, "print the output as it is written until the build ends (one event stream)")
	cancel := &cobra.Command{
		Use: "cancel <build-id>", Short: "Stop a build that has not ended",
		Example: "  arianet paas builds cancel 17", Args: cobra.ExactArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			app, err := s.resolveApp(nil)
			if err != nil {
				return err
			}
			cc, err := s.client()
			if err != nil {
				return nil
			}
			if _, err := paasSend(cc, "POST", appPath(app)+"/builds/"+url.PathEscape(args[0])+"/cancel", nil, nil); err != nil {
				return paasAPIError(err)
			}
			printer.Success("Build " + args[0] + " canceled.")
			return nil
		},
	}
	return subgroup("builds", "The app's builds and their logs", []string{"build"}, list, logCmd, cancel)
}

func (s *paas) serviceActionCmd(use, short, suffix, done string) *cobra.Command {
	var service string
	cmd := &cobra.Command{
		Use: use, Short: short, Example: "  arianet paas " + use + " --service web", Args: cobra.NoArgs,
		RunE: func(cmd *cobra.Command, args []string) error {
			app, err := s.resolveApp(nil)
			if err != nil {
				return err
			}
			cc, err := s.client()
			if err != nil {
				return nil
			}
			raw, err := paasSend(cc, "POST", servicePath(app, service)+suffix, nil, nil)
			if err != nil {
				return paasAPIError(err)
			}
			if jsonMode() {
				printRawJSON(raw)
				return nil
			}
			printer.Success(fmt.Sprintf("Service %s of %s is %s.", service, app, done))
			return nil
		},
	}
	cmd.Flags().StringVar(&service, "service", "web", "the service")
	return cmd
}

// ─── logs ────────────────────────────────────────────────────────────────────

// paasLogPoll is the pause between reads with --follow; tests shorten it.
var paasLogPoll = 3 * time.Second

// paasLogFollowDone ends --follow in tests (nil: never).
var paasLogFollowDone func() bool

type paasLogLine struct {
	Time     string  `json:"time"`
	Service  *string `json:"service"`
	BuildID  *string `json:"build_id"`
	Instance *string `json:"instance"`
	Stream   *string `json:"stream"`
	Line     string  `json:"line"`
}

func (l paasLogLine) text() string {
	at := l.Time
	if t, err := time.Parse(time.RFC3339Nano, l.Time); err == nil {
		at = t.UTC().Format("2006-01-02 15:04:05")
	}
	who := "-"
	switch {
	case l.BuildID != nil && *l.BuildID != "":
		who = "build#" + *l.BuildID
	case l.Instance != nil && *l.Instance != "":
		who = *l.Instance
	case l.Service != nil:
		who = *l.Service
	}
	return printer.CleanLine(at + " " + who + " " + l.Line)
}

func (s *paas) logsCmd() *cobra.Command {
	var service, build, since, until, contains string
	var limit, tail int
	var follow, live bool
	cmd := &cobra.Command{
		Use:   "logs",
		Short: "The app's logs (a service's or a build's): history by time and text, or --follow",
		Long: `Print the app's log lines, oldest first: every service's stdout and stderr and the builds' output,
kept as the plan says. --service or --build narrows them, --since/--until pick the time (default the
last hour), --contains filters by text, --follow keeps printing new lines until interrupted.
--live prints the last --tail lines of each running instance of --service straight from it.`,
		Example: `  arianet paas logs
  arianet paas logs --live --service web --tail 200
  arianet paas logs --service web --since 6h --contains error
  arianet paas logs --build 17
  arianet paas logs --follow
  arianet paas logs download --since 2d`,
		Args: cobra.NoArgs,
		RunE: func(cmd *cobra.Command, args []string) error {
			if live {
				return s.liveLogs(service, tail)
			}
			if limit < 1 || limit > 5000 {
				return errors.New("--limit is 1 to 5000")
			}
			from, err := paasTime(since, time.Now())
			if err != nil {
				return fmt.Errorf("--since: %w", err)
			}
			var to time.Time
			if until != "" {
				if follow {
					return errors.New("--until and --follow cannot be combined")
				}
				if to, err = paasTime(until, time.Now()); err != nil {
					return fmt.Errorf("--until: %w", err)
				}
			}
			app, err := s.resolveApp(nil)
			if err != nil {
				return err
			}
			cc, err := s.client()
			if err != nil {
				return nil
			}
			read := func(from time.Time) ([]paasLogLine, json.RawMessage, error) {
				q := url.Values{"limit": {strconv.Itoa(limit)}, "since": {from.UTC().Format(time.RFC3339Nano)}}
				if !to.IsZero() {
					q.Set("until", to.UTC().Format(time.RFC3339Nano))
				}
				if service != "" {
					q.Set("service", service)
				}
				if build != "" {
					q.Set("build", build)
				}
				if contains != "" {
					q.Set("contains", contains)
				}
				var lines []paasLogLine
				raw, err := paasGet(cc, appPath(app)+"/logs", q, &lines)
				return lines, raw, err
			}
			lines, raw, err := read(from)
			if err != nil {
				return paasAPIError(err)
			}
			if jsonMode() && !follow {
				printRawJSON(raw)
				return nil
			}
			seen := map[string]bool{}
			last := from
			emit := func(list []paasLogLine) {
				for _, l := range list {
					key := l.Time + "\x00" + derefStr(l.Instance) + "\x00" + derefStr(l.BuildID) + "\x00" + l.Line
					if seen[key] {
						continue
					}
					seen[key] = true
					if t, err := time.Parse(time.RFC3339Nano, l.Time); err == nil && t.After(last) {
						last = t
					}
					if jsonMode() {
						b, _ := json.Marshal(l)
						fmt.Println(string(b))
					} else {
						fmt.Println(l.text())
					}
				}
			}
			if len(lines) == 0 && !follow {
				printer.Info("No log lines in that time.")
				return nil
			}
			emit(lines)
			if !follow {
				return nil
			}
			// New lines are pushed over one event stream from the last one
			// printed; reading again is only for a server without it.
			sq := url.Values{"since": {last.UTC().Format(time.RFC3339Nano)}}
			for k, v := range map[string]string{"service": service, "build": build, "contains": contains} {
				if v != "" {
					sq.Set(k, v)
				}
			}
			err = streamLogs(cc, app, sq, emit)
			if !api.IsNoStream(err) {
				return paasAPIError(err)
			}
			noStreamFallback("the logs", err)
			for {
				time.Sleep(paasLogPoll)
				lines, _, err := read(last)
				if err != nil {
					return paasAPIError(err)
				}
				emit(lines)
				if paasLogFollowDone != nil && paasLogFollowDone() {
					return nil
				}
			}
		},
	}
	f := cmd.Flags()
	f.StringVar(&service, "service", "", "only this service's lines")
	f.StringVar(&build, "build", "", "only this build's output")
	f.StringVar(&since, "since", "1h", "from: a duration back (30m, 6h, 2d) or an RFC 3339 time")
	f.StringVar(&until, "until", "", "until: a duration back or an RFC 3339 time (default now; at most 7 days after --since)")
	f.StringVar(&contains, "contains", "", "only lines containing this text")
	f.IntVar(&limit, "limit", 500, "lines (1-5000): the latest")
	f.BoolVarP(&follow, "follow", "f", false, "keep printing new lines until interrupted")
	f.BoolVar(&live, "live", false, "the running instances' latest lines of --service (default web)")
	f.IntVar(&tail, "tail", 500, "with --live: lines per instance")
	cmd.AddCommand(s.logsDownloadCmd(), s.logsRetentionCmd())
	return cmd
}

// paasTime reads a duration back from now (30m, 6h, 2d) or an RFC 3339 time.
func paasTime(v string, now time.Time) (time.Time, error) {
	v = strings.TrimSpace(v)
	if strings.HasSuffix(v, "d") {
		if n, err := strconv.Atoi(strings.TrimSuffix(v, "d")); err == nil && n >= 0 {
			return now.Add(-time.Duration(n) * 24 * time.Hour), nil
		}
	}
	if d, err := time.ParseDuration(v); err == nil && d >= 0 {
		return now.Add(-d), nil
	}
	if t, err := time.Parse(time.RFC3339, v); err == nil {
		return t, nil
	}
	return time.Time{}, fmt.Errorf("%q is not a duration (30m, 6h, 2d) or an RFC 3339 time", v)
}

// sortedKeys is m's keys in order.
func sortedKeys[V any](m map[string]V) []string {
	out := make([]string, 0, len(m))
	for k := range m {
		out = append(out, k)
	}
	sort.Strings(out)
	return out
}
