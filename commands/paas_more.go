package commands

import (
	"encoding/json"
	"errors"
	"fmt"
	"net/url"
	"os"
	"path/filepath"
	"sort"
	"strconv"
	"strings"

	"github.com/ariaservice/arianet-cli/internal/printer"
	"github.com/spf13/cobra"
	"github.com/spf13/pflag"
)

// The rest of the App Platform's API, so every panel action has a command:
// access and limits, a price before ordering, linking a BaaS project,
// services one by one, instances, live logs, the starter project, builders,
// the project file on its own, metrics, add-ons and automatic DNS for a
// custom domain.

// ─── access, estimate, builders ──────────────────────────────────────────────

func (s *paas) accessCmd() *cobra.Command {
	return &cobra.Command{
		Use: "access", Aliases: []string{"limits"},
		Short:   "Whether your account has the App Platform here, its limits and what your apps use of them",
		Example: "  arianet paas access\n  arianet paas access -o json",
		Args:    cobra.NoArgs,
		RunE: func(cmd *cobra.Command, args []string) error {
			cc, err := s.client()
			if err != nil {
				return nil
			}
			var a struct {
				Available bool             `json:"available"`
				Region    bool             `json:"region"`
				Domain    string           `json:"domain"`
				Limits    map[string]int64 `json:"limits"`
				Usage     map[string]int64 `json:"usage"`
			}
			raw, err := paasGet(cc, "/apps/access", nil, &a)
			if err != nil {
				return paasAPIError(err)
			}
			if jsonMode() {
				printRawJSON(raw)
				return nil
			}
			if !a.Region {
				printer.Warn("The App Platform is not offered in this region.")
				return nil
			}
			if !a.Available {
				printer.Warn("Your account does not have the App Platform yet.")
				return nil
			}
			fmt.Printf("App Platform: available; apps answer at https://<app>.%s\n", a.Domain)
			rows := [][]string{}
			for _, k := range sortedKeys(a.Limits) {
				used := "-"
				if u, ok := a.Usage[paasUsageKey(k)]; ok {
					used = strconv.FormatInt(u, 10)
				}
				rows = append(rows, []string{k, strconv.FormatInt(a.Limits[k], 10), used})
			}
			if len(rows) > 0 {
				printer.New(cfg.Output).Table([]string{"Limit", "Value", "In use"}, rows)
			}
			return nil
		},
	}
}

// paasUsageKey is the usage field a limit is counted against ("max_apps" ->
// "apps").
func paasUsageKey(limit string) string {
	return strings.TrimPrefix(strings.TrimPrefix(limit, "max_"), "total_")
}

func (s *paas) estimateCmd() *cobra.Command {
	var name, kind string
	var cpu, mem, minI, maxI, vol int64
	var alwaysOn bool
	cmd := &cobra.Command{
		Use:   "estimate",
		Short: "Price a service before creating it: hourly and monthly per resource, and the total",
		Example: `  arianet paas estimate --cpu 500 --memory 512
  arianet paas estimate --kind worker --cpu 1000 --memory 2048 --min 1 --max 1
  arianet paas estimate --cpu 250 --memory 512 --volume 10 --always-on`,
		Args: cobra.NoArgs,
		RunE: func(cmd *cobra.Command, args []string) error {
			cc, err := s.client()
			if err != nil {
				return nil
			}
			svc := map[string]any{"name": name, "kind": kind, "cpu_millis": cpu, "memory_mb": mem, "instances_min": minI,
				"instances_max": maxI, "always_on": alwaysOn, "volume_gb": vol}
			var e paasEstimate
			raw, err := paasSend(cc, "POST", "/apps/estimate", map[string]any{"services": []map[string]any{svc}}, &e)
			if err != nil {
				return paasAPIError(err)
			}
			if jsonMode() {
				printRawJSON(raw)
				return nil
			}
			printEstimate(e)
			return nil
		},
	}
	f := cmd.Flags()
	f.StringVar(&name, "name", "web", "the service's name (shown on the lines)")
	f.StringVar(&kind, "kind", "web", "web, worker or cron")
	f.Int64Var(&cpu, "cpu", 500, "one instance's CPU in millicores (1000 = 1 vCPU)")
	f.Int64Var(&mem, "memory", 512, "one instance's memory in MB")
	f.Int64Var(&minI, "min", 0, "instances at least (0: a web service scales to zero)")
	f.Int64Var(&maxI, "max", 1, "instances at most")
	f.BoolVar(&alwaysOn, "always-on", false, "keep at least one instance running")
	f.Int64Var(&vol, "volume", 0, "a persistent volume in GB")
	return cmd
}

func (s *paas) buildersCmd() *cobra.Command {
	return &cobra.Command{
		Use:     "builders",
		Short:   "The builders a service built from source may use (auto detects the language)",
		Example: "  arianet paas builders",
		Args:    cobra.NoArgs,
		RunE: func(cmd *cobra.Command, args []string) error {
			cc, err := s.client()
			if err != nil {
				return nil
			}
			var raw json.RawMessage
			if err := cc.Get("/app-builders", nil, &raw); err != nil {
				return paasAPIError(err)
			}
			printAnswer(raw, []col{{header: "Builder", key: "slug"}, {header: "Name", key: "name.en"}})
			return nil
		},
	}
}

// ─── link a BaaS project ─────────────────────────────────────────────────────

func (s *paas) linkCmd() *cobra.Command {
	var project int64
	var unlink bool
	cmd := &cobra.Command{
		Use:   "link-project [app] (--project <id> | --unlink)",
		Short: "Link a BaaS project to the app (its URL and anon key reach the services) or unlink it",
		Example: `  arianet paas link-project --project 12
  arianet paas link-project shop --unlink`,
		Args: cobra.MaximumNArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			if unlink == (project > 0) {
				return errors.New("give --project <id> or --unlink")
			}
			name, err := s.resolveApp(args)
			if err != nil {
				return err
			}
			cc, err := s.client()
			if err != nil {
				return nil
			}
			raw, err := paasSend(cc, "PATCH", appPath(name), map[string]any{"project_id": project}, nil)
			if err != nil {
				return paasAPIError(err)
			}
			if jsonMode() {
				printRawJSON(raw)
				return nil
			}
			if unlink {
				printer.Success(fmt.Sprintf("App %s has no BaaS project now; services lose its variables at their next release.", name))
			} else {
				printer.Success(fmt.Sprintf("App %s is linked to BaaS project %d; services get its URL and anon key at their next release (arianet paas redeploy).", name, project))
			}
			return nil
		},
	}
	cmd.Flags().Int64Var(&project, "project", 0, "the BaaS project's id")
	cmd.Flags().BoolVar(&unlink, "unlink", false, "remove the link")
	return cmd
}

// ─── services ────────────────────────────────────────────────────────────────

// paasServiceFlags are a service's settings as flags; only those given are
// sent.
type paasServiceFlags struct {
	kind, image, command, health, schedule, mount, release, starter string
	builder, rootDir, dockerfile, buildCommand, startCommand        string
	port, cpu, mem, minI, maxI, vol                                 int64
	alwaysOn                                                        bool
	watchPaths                                                      []string
	clearWatchPaths                                                 bool
	// Health checks, deploy overlap, autoscaling and a private registry
	// (arianet-infra-tasks#5976-#5978).
	registry, liveness                            string
	healthTimeout, healthStart, shutdown, overlap int64
	autoscaleCPU, autoscaleMemory                 int64
	noAutoscale                                   bool
}

// check refuses flags that contradict each other.
func (v *paasServiceFlags) check(f *pflag.FlagSet) error {
	if v.noAutoscale && (f.Changed("autoscale-cpu") || f.Changed("autoscale-memory")) {
		return errors.New("give --autoscale-cpu/--autoscale-memory or --no-autoscale, not both")
	}
	return nil
}

// paasMaxWatchPaths and paasMaxWatchPathLen are the API's limits on a
// service's build.watch_paths.
const (
	paasMaxWatchPaths   = 50
	paasMaxWatchPathLen = 255
)

var paasBuildFlagKeys = map[string]string{"builder": "builder", "root-dir": "root_dir", "dockerfile": "dockerfile",
	"build-command": "build_command", "start-command": "start_command"}

func (v *paasServiceFlags) register(f *pflag.FlagSet, create bool) {
	if create {
		f.StringVar(&v.kind, "kind", "web", "web (answers HTTP), worker (runs always) or cron (runs on --schedule)")
	}
	f.StringVar(&v.image, "image", "", "run this container image (e.g. redis:7) instead of building from source")
	f.StringVar(&v.builder, "builder", "", "how source is built: auto (detected), or one of arianet paas builders")
	f.StringVar(&v.rootDir, "root-dir", "", "the folder of the source the service is built from")
	f.StringVar(&v.dockerfile, "dockerfile", "", "the Dockerfile's path (builder dockerfile)")
	f.StringVar(&v.buildCommand, "build-command", "", "the build command (overrides the detected one)")
	f.StringVar(&v.startCommand, "start-command", "", "the start command (overrides the detected one)")
	f.StringVar(&v.command, "command", "", "the command the container runs (an image's, a worker's or a cron job's)")
	f.Int64Var(&v.port, "port", 0, "the port a web service listens on")
	f.StringVar(&v.health, "health-path", "", "a web service's health check path (e.g. /healthz)")
	f.StringVar(&v.schedule, "schedule", "", "a cron service's schedule in cron syntax (UTC), e.g. \"*/15 * * * *\"")
	f.Int64Var(&v.cpu, "cpu", 0, "one instance's CPU in millicores (1000 = 1 vCPU)")
	f.Int64Var(&v.mem, "memory", 0, "one instance's memory in MB")
	f.Int64Var(&v.minI, "min", 0, "instances at least (0: a web service scales to zero)")
	f.Int64Var(&v.maxI, "max", 0, "instances at most")
	f.BoolVar(&v.alwaysOn, "always-on", false, "keep at least one instance running (--always-on=false lets it scale to zero)")
	f.Int64Var(&v.vol, "volume", 0, "a persistent volume in GB (grows, never shrinks)")
	f.StringVar(&v.mount, "volume-mount", "", "where the volume is mounted (e.g. /data)")
	f.StringVar(&v.release, "release-command", "", "a command run once before each release goes live (migrations); \"\" removes it")
	f.StringVar(&v.starter, "starter", "", "the starter project built while the service has no code (\"\": none)")
	f.StringVar(&v.registry, "registry-credential", "", "pull --image with this private registry credential (arianet paas registry list; \"\": none)")
	f.Int64Var(&v.healthTimeout, "health-timeout", 0, "seconds one health check may take (1-60, default 3)")
	f.Int64Var(&v.healthStart, "health-start", 0, "seconds a new instance has to pass its first health check (10-1800, default 300)")
	f.StringVar(&v.liveness, "liveness-path", "", "a path checked while the service runs; an instance failing it is restarted (\"\": none)")
	f.Int64Var(&v.shutdown, "shutdown-seconds", 0, "seconds an instance has to stop after SIGTERM (0-300, default 20)")
	f.Int64Var(&v.overlap, "overlap-seconds", 0, "seconds new instances must stay ready before the old ones stop on a deploy (0-300)")
	f.Int64Var(&v.autoscaleCPU, "autoscale-cpu", 0, "add instances (up to --max) above this CPU percent (10-95); a target not given turns off")
	f.Int64Var(&v.autoscaleMemory, "autoscale-memory", 0, "add instances (up to --max) above this memory percent (10-95); a target not given turns off")
	f.BoolVar(&v.noAutoscale, "no-autoscale", false, "turn autoscaling off")
	f.StringArrayVar(&v.watchPaths, "watch-path", nil, "build on a push only when a changed file matches (.gitignore syntax, repeat it; !pattern excludes; replaces the list)")
	if !create {
		f.BoolVar(&v.clearWatchPaths, "clear-watch-paths", false, "remove the watch paths: every push builds again")
	}
}

// buildChanged reports whether a flag that changes the service's build
// settings was given (the current ones are read first on a change).
func buildChanged(f *pflag.FlagSet) bool {
	for flag := range paasBuildFlagKeys {
		if f.Changed(flag) {
			return true
		}
	}
	return f.Changed("watch-path") || (f.Lookup("clear-watch-paths") != nil && f.Changed("clear-watch-paths"))
}

// cleanWatchPaths trims the --watch-path patterns and checks the API's limits.
func cleanWatchPaths(in []string) ([]string, error) {
	out := make([]string, 0, len(in))
	for _, p := range in {
		p = strings.TrimSpace(p)
		if p == "" || p == "!" {
			continue
		}
		if len(p) > paasMaxWatchPathLen {
			return nil, fmt.Errorf("--watch-path %q: at most %d characters", p, paasMaxWatchPathLen)
		}
		out = append(out, p)
	}
	if len(out) > paasMaxWatchPaths {
		return nil, fmt.Errorf("at most %d --watch-path patterns", paasMaxWatchPaths)
	}
	return out, nil
}

// body is the API's service body for the flags given; build settings are
// merged into base (the service's current ones on a change).
func (v *paasServiceFlags) body(f *pflag.FlagSet, base map[string]any) (map[string]any, error) {
	out := map[string]any{}
	str := map[string]*string{"kind": &v.kind, "image": &v.image, "command": &v.command, "health-path": &v.health,
		"schedule": &v.schedule, "volume-mount": &v.mount, "release-command": &v.release, "starter": &v.starter}
	keys := map[string]string{"health-path": "health_path", "volume-mount": "volume_mount", "release-command": "release_command"}
	for flag, p := range str {
		if f.Lookup(flag) != nil && f.Changed(flag) {
			k := flag
			if m, ok := keys[flag]; ok {
				k = m
			}
			out[k] = *p
		}
	}
	nums := map[string]struct {
		key string
		v   *int64
	}{"port": {"port", &v.port}, "cpu": {"cpu_millis", &v.cpu}, "memory": {"memory_mb", &v.mem}, "min": {"instances_min", &v.minI},
		"max": {"instances_max", &v.maxI}, "volume": {"volume_gb", &v.vol}}
	for flag, n := range nums {
		if f.Changed(flag) {
			out[n.key] = *n.v
		}
	}
	if f.Changed("always-on") {
		out["always_on"] = v.alwaysOn
	}
	for flag, n := range map[string]struct {
		key string
		v   *int64
	}{"health-timeout": {"health_timeout_seconds", &v.healthTimeout}, "health-start": {"health_start_seconds", &v.healthStart},
		"shutdown-seconds": {"shutdown_seconds", &v.shutdown}, "overlap-seconds": {"overlap_seconds", &v.overlap}} {
		if f.Changed(flag) {
			out[n.key] = *n.v
		}
	}
	if f.Changed("liveness-path") {
		out["liveness_path"] = v.liveness
	}
	if f.Changed("registry-credential") {
		out["registry_credential"] = v.registry
	}
	switch {
	case v.noAutoscale:
		out["autoscale"] = nil // null turns it off
	case f.Changed("autoscale-cpu") || f.Changed("autoscale-memory"):
		a := map[string]any{}
		if f.Changed("autoscale-cpu") {
			a["cpu_percent"] = v.autoscaleCPU
		}
		if f.Changed("autoscale-memory") {
			a["memory_percent"] = v.autoscaleMemory
		}
		out["autoscale"] = a
	}
	build := map[string]any{}
	for k, val := range base {
		build[k] = val
	}
	changed := false
	vals := map[string]string{"builder": v.builder, "root-dir": v.rootDir, "dockerfile": v.dockerfile,
		"build-command": v.buildCommand, "start-command": v.startCommand}
	for flag, key := range paasBuildFlagKeys {
		if f.Changed(flag) {
			build[key] = vals[flag]
			changed = true
		}
	}
	clear := f.Lookup("clear-watch-paths") != nil && f.Changed("clear-watch-paths") && v.clearWatchPaths
	if clear && f.Changed("watch-path") {
		return nil, errors.New("use either --watch-path or --clear-watch-paths, not both")
	}
	switch {
	case clear:
		build["watch_paths"] = []string{}
		changed = true
	case f.Changed("watch-path"):
		paths, err := cleanWatchPaths(v.watchPaths)
		if err != nil {
			return nil, err
		}
		build["watch_paths"] = paths
		changed = true
	}
	if changed {
		out["build"] = build
	}
	return out, nil
}

func printServiceDetail(sv map[string]any) {
	keys := []col{{header: "Name", key: "name"}, {header: "Kind", key: "kind"}, {header: "Status", key: "status"},
		{header: "Image", key: "image"}, {header: "Builder", key: "build.builder"}, {header: "Root dir", key: "build.root_dir"},
		{header: "Build command", key: "build.build_command"}, {header: "Start command", key: "build.start_command"},
		{header: "Watch paths", key: "build.watch_paths"},
		{header: "Command", key: "command"}, {header: "Port", key: "port"}, {header: "Health path", key: "health_path"},
		{header: "Schedule", key: "schedule"}, {header: "CPU (millicores)", key: "cpu_millis"}, {header: "Memory (MB)", key: "memory_mb"},
		{header: "Instances min", key: "instances_min"}, {header: "Instances max", key: "instances_max"}, {header: "Always on", key: "always_on"},
		{header: "Volume (GB)", key: "volume_gb"}, {header: "Volume mount", key: "volume_mount"}, {header: "Release command", key: "release_command"},
		{header: "Starter", key: "starter"}, {header: "Health timeout (s)", key: "health.timeout_seconds"},
		{header: "Health start (s)", key: "health.start_seconds"}, {header: "Liveness path", key: "health.liveness_path"},
		{header: "Shutdown (s)", key: "health.shutdown_seconds"}, {header: "Overlap (s)", key: "health.overlap_seconds"},
		{header: "Autoscale CPU %", key: "autoscale.cpu_percent"}, {header: "Autoscale memory %", key: "autoscale.memory_percent"},
		{header: "Registry credential", key: "registry_credential_id"},
		{header: "Live release", key: "live_release_id"}, {header: "Updated", key: "updated_at"}}
	rows := [][]string{}
	for _, k := range keys {
		v := lookup(sv, k.key)
		if v == nil {
			continue
		}
		rows = append(rows, []string{k.header, printer.CleanLine(cell(v))})
	}
	printer.New(cfg.Output).Table([]string{"Field", "Value"}, rows)
}

func (s *paas) servicesCmd() *cobra.Command {
	list := &cobra.Command{
		Use: "list", Aliases: []string{"ls"}, Short: "The app's services with their kind, status and resources",
		Example: "  arianet paas services list\n  arianet paas services list --app shop -o json", Args: cobra.NoArgs,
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
			if err := cc.Get(appPath(app)+"/services", nil, &raw); err != nil {
				return paasAPIError(err)
			}
			printAnswer(raw, []col{{header: "Name", key: "name"}, {header: "Kind", key: "kind"}, {header: "Status", key: "status"},
				{header: "CPU (m)", key: "cpu_millis"}, {header: "Memory (MB)", key: "memory_mb"}, {header: "Min", key: "instances_min"},
				{header: "Max", key: "instances_max"}, {header: "Volume (GB)", key: "volume_gb"}, {header: "Image", key: "image"}})
			return nil
		},
	}
	show := &cobra.Command{
		Use: "show <service>", Aliases: []string{"get"}, Short: "A service's settings: source, commands, port, schedule, resources",
		Example: "  arianet paas services show web", Args: cobra.ExactArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			app, err := s.resolveApp(nil)
			if err != nil {
				return err
			}
			cc, err := s.client()
			if err != nil {
				return nil
			}
			var sv map[string]any
			raw, err := paasGet(cc, servicePath(app, args[0]), nil, &sv)
			if err != nil {
				return paasAPIError(err)
			}
			if jsonMode() {
				printRawJSON(raw)
				return nil
			}
			printServiceDetail(sv)
			return nil
		},
	}
	var cf paasServiceFlags
	create := &cobra.Command{
		Use:   "create <service>",
		Short: "Add a service to the app: built from source (deploy sends it), from a repository, or an image",
		Long: `Add a service. Without --image the service is built from source: send it with arianet paas deploy
--service <name> or connect a repository (arianet paas repository connect). With --image the image is
imported and started at once. A cron service needs --schedule.`,
		Example: `  arianet paas services create api --kind web --port 8080
  arianet paas services create cache --kind worker --image redis:7 --memory 256
  arianet paas services create nightly --kind cron --schedule "0 3 * * *" --command "php artisan backup"
  arianet paas services create admin --kind web --root-dir admin --watch-path 'admin/**'
  arianet paas services create api --image ghcr.io/acme/api:1.4 --registry-credential ghcr --port 8080`,
		Args: cobra.ExactArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			app, err := s.resolveApp(nil)
			if err != nil {
				return err
			}
			if err := cf.check(cmd.Flags()); err != nil {
				return err
			}
			body, err := cf.body(cmd.Flags(), map[string]any{"builder": "auto"})
			if err != nil {
				return err
			}
			body["name"] = args[0]
			body["kind"] = cf.kind
			if cf.image == "" && body["build"] == nil {
				body["build"] = map[string]any{"builder": "auto"}
			}
			cc, err := s.client()
			if err != nil {
				return nil
			}
			var sv paasService
			raw, err := paasSend(cc, "POST", appPath(app)+"/services", body, &sv)
			if err != nil {
				return paasAPIError(err)
			}
			if jsonMode() {
				printRawJSON(raw)
				return nil
			}
			printer.Success(fmt.Sprintf("Service %s (%s) created: %s, %s.", sv.Name, sv.Kind, paasCPU(sv.CPUMillis), paasMem(sv.MemoryMB)))
			if cf.image == "" {
				printer.Info(fmt.Sprintf("Send its code: arianet paas deploy --service %s (or arianet paas repository connect --service %s)", sv.Name, sv.Name))
			}
			return nil
		},
	}
	cf.register(create.Flags(), true)
	var uf paasServiceFlags
	update := &cobra.Command{
		Use:   "update <service>",
		Short: "Change a service's settings (only the flags given); the change rolls out as a new release",
		Example: `  arianet paas services update web --port 3000 --health-path /healthz
  arianet paas services update web --start-command "node server.js"
  arianet paas services update worker --image redis:7.2
  arianet paas services update api --watch-path 'api/**' --watch-path go.mod --watch-path '!api/docs/**'
  arianet paas services update api --clear-watch-paths
  arianet paas services update web --health-timeout 5 --liveness-path /livez --overlap-seconds 30
  arianet paas services update web --max 5 --autoscale-cpu 70
  arianet paas services update web --no-autoscale`,
		Args: cobra.ExactArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			app, err := s.resolveApp(nil)
			if err != nil {
				return err
			}
			if err := uf.check(cmd.Flags()); err != nil {
				return err
			}
			cc, err := s.client()
			if err != nil {
				return nil
			}
			if cmd.Flags().Changed("watch-path") && cmd.Flags().Changed("clear-watch-paths") && uf.clearWatchPaths {
				return errors.New("use either --watch-path or --clear-watch-paths, not both")
			}
			var base map[string]any
			if buildChanged(cmd.Flags()) {
				var cur struct {
					Build map[string]any `json:"build"`
				}
				if _, err := paasGet(cc, servicePath(app, args[0]), nil, &cur); err != nil {
					return paasAPIError(err)
				}
				base = cur.Build
			}
			body, err := uf.body(cmd.Flags(), base)
			if err != nil {
				return err
			}
			if len(body) == 0 {
				return errors.New("nothing to change: give a setting flag (arianet paas services update --help)")
			}
			var sv map[string]any
			raw, err := paasSend(cc, "PATCH", servicePath(app, args[0]), body, &sv)
			if err != nil {
				return paasAPIError(err)
			}
			if jsonMode() {
				printRawJSON(raw)
				return nil
			}
			printer.Success("Service " + args[0] + " changed.")
			printServiceDetail(sv)
			return nil
		},
	}
	uf.register(update.Flags(), false)
	var yes bool
	del := &cobra.Command{
		Use: "delete <service>", Aliases: []string{"rm", "remove"},
		Short:   "Delete a service with its volume and releases (it stops being billed at once)",
		Example: "  arianet paas services delete cache\n  arianet paas services delete cache --yes", Args: cobra.ExactArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			app, err := s.resolveApp(nil)
			if err != nil {
				return err
			}
			if !yes && !typedName(fmt.Sprintf("Delete service %s of %s with its volume? Type its name to confirm", args[0], app), args[0]) {
				printer.Info("Cancelled.")
				return nil
			}
			cc, err := s.client()
			if err != nil {
				return nil
			}
			raw, err := paasSend(cc, "DELETE", servicePath(app, args[0]), nil, nil)
			if err != nil {
				return paasAPIError(err)
			}
			if jsonMode() && len(raw) > 0 {
				printRawJSON(raw)
				return nil
			}
			printer.Success(fmt.Sprintf("Service %s of %s is being deleted.", args[0], app))
			return nil
		},
	}
	del.Flags().BoolVarP(&yes, "yes", "y", false, "skip typing the name")
	return subgroup("services", "An app's services one by one: list, show, create, update, delete", []string{"service", "svc"}, list, show, create, update, del)
}

// ─── instances, starter ──────────────────────────────────────────────────────

func (s *paas) instancesCmd() *cobra.Command {
	var service string
	cmd := &cobra.Command{
		Use: "instances", Short: "A service's running instances: ready, restarts, started, and why one is not running",
		Example: "  arianet paas instances\n  arianet paas instances --service worker", Args: cobra.NoArgs,
		RunE: func(cmd *cobra.Command, args []string) error {
			app, err := s.resolveApp(nil)
			if err != nil {
				return err
			}
			cc, err := s.client()
			if err != nil {
				return nil
			}
			var in struct {
				Status    string  `json:"status"`
				Desired   int64   `json:"desired"`
				Ready     int64   `json:"ready"`
				Reason    *string `json:"reason"`
				Message   *string `json:"message"`
				Instances []struct {
					Name      string  `json:"name"`
					Ready     bool    `json:"ready"`
					Restarts  int64   `json:"restarts"`
					StartedAt *string `json:"started_at"`
					Reason    *string `json:"reason"`
				} `json:"instances"`
			}
			raw, err := paasGet(cc, servicePath(app, service)+"/instances", nil, &in)
			if err != nil {
				return paasAPIError(err)
			}
			if jsonMode() {
				printRawJSON(raw)
				return nil
			}
			fmt.Printf("Service %s: %s, %d of %d ready\n", service, in.Status, in.Ready, in.Desired)
			if in.Reason != nil && *in.Reason != "" {
				msg := *in.Reason
				if in.Message != nil && *in.Message != "" {
					msg += ": " + *in.Message
				}
				printer.Warn(printer.CleanLine(msg))
			}
			if len(in.Instances) == 0 {
				printer.Info("No instance is running (a scale-to-zero service starts on the next request).")
				return nil
			}
			rows := [][]string{}
			for _, i := range in.Instances {
				rows = append(rows, []string{i.Name, yesNo(i.Ready), strconv.FormatInt(i.Restarts, 10), derefStr(i.StartedAt), printer.CleanLine(derefStr(i.Reason))})
			}
			printer.New(cfg.Output).Table([]string{"Instance", "Ready", "Restarts", "Started", "Reason"}, rows)
			return nil
		},
	}
	cmd.Flags().StringVar(&service, "service", "web", "the service")
	return cmd
}

func (s *paas) starterCmd() *cobra.Command {
	var service string
	var noWait bool
	cmd := &cobra.Command{
		Use:   "starter",
		Short: "Build the service's starter project again as its next release (replaces the code it runs)",
		Example: `  arianet paas starter --service web
  arianet paas starter --service web --no-wait`,
		Args: cobra.NoArgs,
		RunE: func(cmd *cobra.Command, args []string) error {
			app, err := s.resolveApp(nil)
			if err != nil {
				return err
			}
			cc, err := s.client()
			if err != nil {
				return nil
			}
			var b paasBuild
			raw, err := paasSend(cc, "POST", servicePath(app, service)+"/starter", nil, &b)
			if err != nil {
				return paasAPIError(err)
			}
			if jsonMode() {
				printRawJSON(raw)
				return nil
			}
			printer.Info(fmt.Sprintf("Build #%d of %s (starter) queued.", b.ID, service))
			return s.finish(cc, app, map[string]paasBuild{service: b}, noWait)
		},
	}
	cmd.Flags().StringVar(&service, "service", "web", "the service")
	cmd.Flags().BoolVar(&noWait, "no-wait", false, "return once the build is queued")
	return cmd
}

// ─── project file ────────────────────────────────────────────────────────────

func (s *paas) projectCmd() *cobra.Command {
	var file string
	read := func() (string, []byte, error) {
		if file == "" {
			file = paasProjectFile(".")
		}
		if file == "" {
			return "", nil, errors.New("no arianet.yaml (or docker-compose.yml) here: give --file <path>")
		}
		b, err := os.ReadFile(file)
		return filepath.Base(file), b, err
	}
	plan := &cobra.Command{
		Use:   "plan",
		Short: "What the project file would create or change, and its price; nothing changes",
		Example: `  arianet paas project plan
  arianet paas project plan --file deploy/arianet.yaml --app shop`,
		Args: cobra.NoArgs,
		RunE: func(cmd *cobra.Command, args []string) error {
			app, err := s.resolveApp(nil)
			if err != nil {
				return err
			}
			name, src, err := read()
			if err != nil {
				return err
			}
			cc, err := s.client()
			if err != nil {
				return nil
			}
			var r paasProjectResult
			raw, err := paasYAML(cc, appPath(app)+"/project/plan", src, &r)
			if err != nil {
				return paasAPIError(err)
			}
			if jsonMode() {
				printRawJSON(raw)
				return nil
			}
			fmt.Printf("Plan of %s for app %s:\n", name, app)
			printProjectResult(r, true)
			return nil
		},
	}
	var yes bool
	apply := &cobra.Command{
		Use:   "apply",
		Short: "Create or change the app's services as the project file says (no source is sent)",
		Long: `Apply arianet.yaml (or docker-compose.yml): services are created or changed, images imported and
started. Services built from source then wait for it (arianet paas deploy, or a repository). The plan
and its price are shown first; --yes applies without asking.`,
		Example: `  arianet paas project apply
  arianet paas project apply --file arianet.yaml --app shop --yes`,
		Args: cobra.NoArgs,
		RunE: func(cmd *cobra.Command, args []string) error {
			app, err := s.resolveApp(nil)
			if err != nil {
				return err
			}
			name, src, err := read()
			if err != nil {
				return err
			}
			cc, err := s.client()
			if err != nil {
				return nil
			}
			if !yes {
				var r paasProjectResult
				if _, err := paasYAML(cc, appPath(app)+"/project/plan", src, &r); err != nil {
					return paasAPIError(err)
				}
				printProjectResult(r, true)
				if !confirm(fmt.Sprintf("Apply %s to app %s at this price (billed per hour from the wallet)?", name, app)) {
					printer.Info("Cancelled.")
					return nil
				}
			}
			var r paasProjectResult
			raw, err := paasYAML(cc, appPath(app)+"/project", src, &r)
			if err != nil {
				return paasAPIError(err)
			}
			if jsonMode() {
				printRawJSON(raw)
				return nil
			}
			printer.Success(fmt.Sprintf("%s applied to app %s.", name, app))
			printProjectResult(r, false)
			return nil
		},
	}
	apply.Flags().BoolVarP(&yes, "yes", "y", false, "apply without showing the plan and asking")
	g := subgroup("project", "The project file (arianet.yaml or docker-compose.yml) on its own: plan, apply", nil, plan, apply)
	g.PersistentFlags().StringVar(&file, "file", "", "the project file (default: arianet.yaml, docker-compose.yml... in this folder)")
	return g
}

// ─── metrics ─────────────────────────────────────────────────────────────────

func (s *paas) metricsCmd() *cobra.Command {
	var hours int
	cmd := &cobra.Command{
		Use:   "metrics",
		Short: "The app's CPU and memory now per instance, and requests, errors, latency and egress per service",
		Example: `  arianet paas metrics
  arianet paas metrics --hours 168 -o json`,
		Args: cobra.NoArgs,
		RunE: func(cmd *cobra.Command, args []string) error {
			if hours < 1 || hours > 744 {
				return errors.New("--hours is 1 to 744 (31 days)")
			}
			app, err := s.resolveApp(nil)
			if err != nil {
				return err
			}
			cc, err := s.client()
			if err != nil {
				return nil
			}
			var m struct {
				Live []struct {
					Instance  string  `json:"instance"`
					Service   string  `json:"service"`
					CPUMillis float64 `json:"cpu_millis"`
					MemoryMB  float64 `json:"memory_mb"`
				} `json:"live"`
				Series []struct {
					Service     string  `json:"service"`
					Requests    float64 `json:"requests"`
					Errors      float64 `json:"errors"`
					LatencyMs   float64 `json:"latency_ms_avg"`
					EgressBytes float64 `json:"egress_bytes"`
					CPUAvg      float64 `json:"cpu_millis_avg"`
					MemAvg      float64 `json:"memory_mb_avg"`
				} `json:"series"`
			}
			raw, err := paasGet(cc, appPath(app)+"/metrics", url.Values{"hours": {strconv.Itoa(hours)}}, &m)
			if err != nil {
				return paasAPIError(err)
			}
			if jsonMode() {
				printRawJSON(raw)
				return nil
			}
			p := printer.New(cfg.Output)
			if len(m.Live) > 0 {
				fmt.Println("Now:")
				rows := [][]string{}
				for _, l := range m.Live {
					rows = append(rows, []string{l.Service, l.Instance, paasQty(l.CPUMillis) + " m", paasQty(l.MemoryMB) + " MB"})
				}
				p.Table([]string{"Service", "Instance", "CPU", "Memory"}, rows)
			} else {
				printer.Info("No instance is running now.")
			}
			type agg struct {
				req, errs, latW, egress, cpu, mem float64
				n                                 int
			}
			by := map[string]*agg{}
			for _, pt := range m.Series {
				a := by[pt.Service]
				if a == nil {
					a = &agg{}
					by[pt.Service] = a
				}
				a.req += pt.Requests
				a.errs += pt.Errors
				a.latW += pt.LatencyMs * pt.Requests
				a.egress += pt.EgressBytes
				a.cpu += pt.CPUAvg
				a.mem += pt.MemAvg
				a.n++
			}
			if len(by) == 0 {
				printer.Info(fmt.Sprintf("No usage in the last %d hours.", hours))
				return nil
			}
			names := make([]string, 0, len(by))
			for k := range by {
				names = append(names, k)
			}
			sort.Strings(names)
			rows := [][]string{}
			for _, n := range names {
				a := by[n]
				lat := "-"
				if a.req > 0 {
					lat = strconv.FormatFloat(a.latW/a.req, 'f', 0, 64) + " ms"
				}
				rows = append(rows, []string{n, paasQty(a.req), paasQty(a.errs), lat, siteBytes(int64(a.egress)),
					strconv.FormatFloat(a.cpu/float64(a.n), 'f', 0, 64) + " m", strconv.FormatFloat(a.mem/float64(a.n), 'f', 0, 64) + " MB"})
			}
			fmt.Printf("The last %d hours:\n", hours)
			p.Table([]string{"Service", "Requests", "Errors", "Latency (avg)", "Egress", "CPU (avg)", "Memory (avg)"}, rows)
			return nil
		},
	}
	cmd.Flags().IntVar(&hours, "hours", 24, "the hours back (1-744)")
	return cmd
}

// ─── add-ons ─────────────────────────────────────────────────────────────────

type paasAddon struct {
	Key  string `json:"key"`
	Role string `json:"role"`
	Name struct {
		EN string `json:"en"`
	} `json:"name"`
	Summary struct {
		EN string `json:"en"`
	} `json:"summary"`
	FromService bool `json:"from_service"`
	Sizes       []struct {
		Key       string   `json:"key"`
		CPUMillis int64    `json:"cpu_millis"`
		MemoryMB  int64    `json:"memory_mb"`
		Monthly   *float64 `json:"monthly"`
		Fits      bool     `json:"fits"`
	} `json:"sizes"`
}

type paasComponentResult struct {
	Service struct {
		paasService
		Next *string `json:"next"`
	} `json:"service"`
	Wire []struct {
		Service string `json:"service"`
		Vars    []struct {
			Name     string  `json:"name"`
			Value    *string `json:"value"`
			Secret   bool    `json:"secret"`
			Replaces bool    `json:"replaces"`
		} `json:"vars"`
		Redeployed bool `json:"redeployed"`
		Pending    bool `json:"pending"`
	} `json:"wire"`
	Estimate paasEstimate `json:"estimate"`
	Warnings []string     `json:"warnings"`
}

func printComponent(r paasComponentResult, plan bool) {
	sv := r.Service
	verb := "Adds"
	if !plan {
		verb = "Added"
	}
	fmt.Printf("%s service %s (%s): %s, %s\n", verb, sv.Name, sv.Kind, paasCPU(sv.CPUMillis), paasMem(sv.MemoryMB))
	for _, w := range r.Wire {
		names := []string{}
		for _, v := range w.Vars {
			n := v.Name
			if v.Replaces {
				n += " (replaces)"
			}
			names = append(names, n)
		}
		state := ""
		switch {
		case w.Redeployed:
			state = "; redeployed"
		case w.Pending:
			state = "; read at its next release"
		}
		fmt.Printf("  %s gets %s%s\n", w.Service, strings.Join(names, ", "), state)
	}
	printEstimate(r.Estimate)
	for _, w := range r.Warnings {
		printer.Warn(w)
	}
}

func (s *paas) addonsCmd() *cobra.Command {
	list := &cobra.Command{
		Use: "list", Aliases: []string{"ls"}, Short: "The parts an app can add (databases, caches, workers, cron jobs), each with its sizes and price",
		Example: "  arianet paas addons list", Args: cobra.NoArgs,
		RunE: func(cmd *cobra.Command, args []string) error {
			cc, err := s.client()
			if err != nil {
				return nil
			}
			var list []paasAddon
			raw, err := paasGet(cc, "/app-addons", nil, &list)
			if err != nil {
				return paasAPIError(err)
			}
			if jsonMode() {
				printRawJSON(raw)
				return nil
			}
			rows := [][]string{}
			for _, a := range list {
				sizes := []string{}
				for _, z := range a.Sizes {
					sizes = append(sizes, fmt.Sprintf("%s %s/%s %s", z.Key, paasCPU(z.CPUMillis), paasMem(z.MemoryMB), paasMoney(z.Monthly)))
				}
				rows = append(rows, []string{a.Key, a.Name.EN, a.Role, strings.Join(sizes, "; ")})
			}
			printer.New(cfg.Output).Table([]string{"Add-on", "Name", "Role", "Sizes (monthly, rial)"}, rows)
			return nil
		},
	}
	var name, from, command, schedule, size string
	var cpu, mem, vol int64
	var wire []string
	var redeploy, dryRun, yes bool
	add := &cobra.Command{
		Use:   "add <addon>",
		Short: "Add a part to the app and set its variables on the services you choose",
		Long: `Add a database, cache, worker or cron job to an app that exists. --wire names the services that get
its variables (e.g. DATABASE_URL); --redeploy restarts them so they read them now, else they get them at
their next release. A worker or cron job runs on the image of the service given by --from. The plan and
its price are shown first; --yes adds without asking, --dry-run only shows the plan. Removing a part is
arianet paas services delete <name>.`,
		Example: `  arianet paas addons add redis --wire web --redeploy
  arianet paas addons add postgresql --size large --wire web,worker
  arianet paas addons add cron --from web --command "php artisan schedule:run" --schedule "* * * * *"`,
		Args: cobra.ExactArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			app, err := s.resolveApp(nil)
			if err != nil {
				return err
			}
			cc, err := s.client()
			if err != nil {
				return nil
			}
			res := map[string]any{}
			if size != "" {
				var list []paasAddon
				if _, err := paasGet(cc, "/app-addons", nil, &list); err != nil {
					return paasAPIError(err)
				}
				found := false
				for _, a := range list {
					if a.Key != args[0] {
						continue
					}
					for _, z := range a.Sizes {
						if z.Key == size {
							res["cpu_millis"], res["memory_mb"], found = z.CPUMillis, z.MemoryMB, true
						}
					}
				}
				if !found {
					return fmt.Errorf("add-on %s has no size %q (arianet paas addons list)", args[0], size)
				}
			}
			f := cmd.Flags()
			if f.Changed("cpu") {
				res["cpu_millis"] = cpu
			}
			if f.Changed("memory") {
				res["memory_mb"] = mem
			}
			if f.Changed("volume") {
				res["volume_gb"] = vol
			}
			body := map[string]any{"addon": args[0]}
			for k, v := range map[string]string{"name": name, "from": from, "command": command, "schedule": schedule} {
				if v != "" {
					body[k] = v
				}
			}
			if len(res) > 0 {
				body["resources"] = res
			}
			var targets []string
			for _, w := range wire {
				for _, t := range strings.Split(w, ",") {
					if t = strings.TrimSpace(t); t != "" {
						targets = append(targets, t)
					}
				}
			}
			if len(targets) > 0 {
				body["wire"] = targets
			}
			if redeploy {
				body["redeploy"] = true
			}
			if dryRun || !yes {
				var r paasComponentResult
				raw, err := paasSend(cc, "POST", appPath(app)+"/components/plan", body, &r)
				if err != nil {
					return paasAPIError(err)
				}
				if jsonMode() && dryRun {
					printRawJSON(raw)
					return nil
				}
				printComponent(r, true)
				if dryRun {
					return nil
				}
				if !confirm(fmt.Sprintf("Add %s to app %s at this price (billed per hour from the wallet)?", args[0], app)) {
					printer.Info("Cancelled.")
					return nil
				}
			}
			var r paasComponentResult
			raw, err := paasSend(cc, "POST", appPath(app)+"/components", body, &r)
			if err != nil {
				return paasAPIError(err)
			}
			if jsonMode() {
				printRawJSON(raw)
				return nil
			}
			printComponent(r, false)
			return nil
		},
	}
	f := add.Flags()
	f.StringVar(&name, "name", "", "the new service's name (default: the add-on's)")
	f.StringVar(&from, "from", "", "a worker or cron job: the service whose image it runs")
	f.StringVar(&command, "command", "", "a worker or cron job: the command it runs")
	f.StringVar(&schedule, "schedule", "", "a cron job: its schedule in cron syntax (UTC)")
	f.StringVar(&size, "size", "", "small, recommended or large (arianet paas addons list)")
	f.Int64Var(&cpu, "cpu", 0, "CPU in millicores (instead of --size)")
	f.Int64Var(&mem, "memory", 0, "memory in MB (instead of --size)")
	f.Int64Var(&vol, "volume", 0, "the volume in GB (databases)")
	f.StringArrayVar(&wire, "wire", nil, "services that get its variables (repeatable or comma separated)")
	f.BoolVar(&redeploy, "redeploy", false, "restart the wired services now so they read the variables")
	f.BoolVar(&dryRun, "dry-run", false, "only show what would be added and its price")
	f.BoolVarP(&yes, "yes", "y", false, "add without showing the plan and asking")
	return subgroup("addons", "Add a database, cache, worker or cron job to an app that exists", []string{"addon", "components"}, list, add,
		s.addonsWireCmd())
}

// addonsWireCmd wires a database or cache the app has into more services
// (POST /apps/{app}/services/{service}/wire).
func (s *paas) addonsWireCmd() *cobra.Command {
	var to, values []string
	var redeploy, dryRun bool
	cmd := &cobra.Command{
		Use:   "wire <database-or-cache>",
		Short: "Set the variables of a database or cache the app has on more services (one created after it)",
		Long: `Set the variables of a database or cache the app already has (added as an add-on or by a template)
on more of its services, e.g. a worker or web service created after it. They are set as references
(${{db.MARIADB_PASSWORD}}), so a changed password or host reaches them. --redeploy restarts them now,
else they read them at their next release. --value adds a variable in your program's own shape over
the add-on's variables (${addon.NAME}). --dry-run only shows what would be set.`,
		Example: `  arianet paas addons wire db --to web --redeploy
  arianet paas addons wire cache --to web,worker
  arianet paas addons wire postgres --to web --value 'DB_URL=postgres://${addon.DB_USERNAME}@${addon.DB_HOST}/${addon.DB_DATABASE}'`,
		Args: cobra.ExactArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			app, err := s.resolveApp(nil)
			if err != nil {
				return err
			}
			var targets []string
			for _, w := range to {
				for _, t := range strings.Split(w, ",") {
					if t = strings.TrimSpace(t); t != "" {
						targets = append(targets, t)
					}
				}
			}
			if len(targets) == 0 {
				return fmt.Errorf("name the services that get its variables with --to")
			}
			body := map[string]any{"wire": targets}
			if len(values) > 0 {
				wv := map[string]string{}
				for _, kv := range values {
					k, v, ok := strings.Cut(kv, "=")
					if !ok || k == "" {
						return fmt.Errorf("--value takes NAME=template, got %q", kv)
					}
					wv[k] = v
				}
				body["wire_values"] = wv
			}
			if redeploy {
				body["redeploy"] = true
			}
			if dryRun {
				body["dry_run"] = true
			}
			cc, err := s.client()
			if err != nil {
				return nil
			}
			var r paasComponentResult
			raw, err := paasSend(cc, "POST", appPath(app)+"/services/"+url.PathEscape(args[0])+"/wire", body, &r)
			if err != nil {
				return paasAPIError(err)
			}
			if jsonMode() {
				printRawJSON(raw)
				return nil
			}
			verb := "Wired"
			if dryRun {
				verb = "Would wire"
			}
			fmt.Printf("%s %s:\n", verb, args[0])
			for _, w := range r.Wire {
				names := []string{}
				for _, v := range w.Vars {
					n := v.Name
					if v.Replaces {
						n += " (replaces)"
					}
					names = append(names, n)
				}
				state := ""
				switch {
				case w.Redeployed:
					state = "; redeployed"
				case w.Pending:
					state = "; read at its next release (arianet paas redeploy --service " + w.Service + ")"
				}
				fmt.Printf("  %s gets %s%s\n", w.Service, strings.Join(names, ", "), state)
			}
			for _, w := range r.Warnings {
				printer.Warn(w)
			}
			return nil
		},
	}
	f := cmd.Flags()
	f.StringArrayVar(&to, "to", nil, "services that get its variables (repeatable or comma separated)")
	f.StringArrayVar(&values, "value", nil, "NAME=template over the add-on's variables (${addon.NAME}), repeatable")
	f.BoolVar(&redeploy, "redeploy", false, "restart the wired services now so they read the variables")
	f.BoolVar(&dryRun, "dry-run", false, "only show what would be set")
	return cmd
}

// ─── automatic DNS for a custom domain ───────────────────────────────────────

type paasDomainDNS struct {
	Hostname string  `json:"hostname"`
	State    string  `json:"state"`
	Error    *string `json:"error"`
	DNSAuto  *struct {
		Enabled       bool    `json:"enabled"`
		Available     bool    `json:"available"`
		Configured    bool    `json:"configured"`
		State         *string `json:"state"`
		ProviderLabel *string `json:"provider_label"`
		Zone          *string `json:"zone"`
		Message       *string `json:"message"`
		Conflicts     []struct {
			Type    string `json:"type"`
			Name    string `json:"name"`
			Content string `json:"content"`
		} `json:"conflicts"`
		Records []struct {
			Type  string `json:"type"`
			Name  string `json:"name"`
			Value string `json:"value"`
		} `json:"records"`
	} `json:"dns_auto"`
}

func printDomainDNS(d paasDomainDNS) {
	fmt.Printf("%s: %s\n", d.Hostname, d.State)
	a := d.DNSAuto
	if a == nil || !a.Enabled {
		printer.Info("Automatic DNS is not offered in this region: add the records by hand (arianet paas domains add prints them).")
		return
	}
	switch {
	case a.Configured:
		printer.Success(fmt.Sprintf("The records are set on %s (zone %s).", derefStr(a.ProviderLabel), derefStr(a.Zone)))
	case a.Available:
		fmt.Printf("Arianet can set these records on %s (zone %s):\n", derefStr(a.ProviderLabel), derefStr(a.Zone))
	default:
		msg := derefStr(a.State)
		if a.Message != nil && *a.Message != "" {
			msg += ": " + *a.Message
		}
		printer.Warn("Automatic DNS is not possible for this domain (" + printer.CleanLine(msg) + ").")
	}
	if len(a.Records) > 0 && !a.Configured {
		rows := [][]string{}
		for _, r := range a.Records {
			rows = append(rows, []string{r.Type, r.Name, r.Value})
		}
		printer.New(cfg.Output).Table([]string{"Type", "Name", "Value"}, rows)
	}
	if len(a.Conflicts) > 0 {
		printer.Warn("These records of yours are in the way (Arianet never changes them; remove them first):")
		rows := [][]string{}
		for _, c := range a.Conflicts {
			rows = append(rows, []string{c.Type, c.Name, c.Content})
		}
		printer.New(cfg.Output).Table([]string{"Type", "Name", "Content"}, rows)
	}
}

// domainDNSCmds are domains auto-dns and domains dns-check.
func (s *paas) domainDNSCmds() []*cobra.Command {
	run := func(suffix string, ask bool) func(*cobra.Command, []string) error {
		var yes bool
		return func(cmd *cobra.Command, args []string) error {
			if f := cmd.Flags().Lookup("yes"); f != nil {
				yes = f.Value.String() == "true"
			}
			app, err := s.resolveApp(nil)
			if err != nil {
				return err
			}
			host := strings.ToLower(strings.TrimSpace(args[0]))
			if host == "" || strings.ContainsAny(host, "/ ") {
				return fmt.Errorf("invalid hostname %q", args[0])
			}
			cc, err := s.client()
			if err != nil {
				return nil
			}
			base := appPath(app) + "/domains/" + url.PathEscape(host)
			if ask && !yes {
				var d paasDomainDNS
				if _, err := paasSend(cc, "POST", base+"/dns/check", nil, &d); err != nil {
					return paasAPIError(err)
				}
				printDomainDNS(d)
				if d.DNSAuto == nil || !d.DNSAuto.Available {
					return nil
				}
				if !confirm("Set these records on " + host + "'s DNS?") {
					printer.Info("Cancelled.")
					return nil
				}
			}
			var d paasDomainDNS
			raw, err := paasSend(cc, "POST", base+suffix, nil, &d)
			if err != nil {
				return paasAPIError(err)
			}
			if jsonMode() {
				printRawJSON(raw)
				return nil
			}
			printDomainDNS(d)
			return nil
		}
	}
	auto := &cobra.Command{
		Use:   "auto-dns <hostname>",
		Short: "Set the domain's records for you when its DNS is on Arianet DNS or a connected Cloudflare account",
		Example: `  arianet paas domains auto-dns www.example.com
  arianet paas domains auto-dns www.example.com --yes`,
		Args: cobra.ExactArgs(1), RunE: run("/dns/auto", true),
	}
	auto.Flags().BoolP("yes", "y", false, "set the records without showing them and asking")
	check := &cobra.Command{
		Use:     "dns-check <hostname>",
		Short:   "Whether Arianet can set the domain's records (its zone, provider, the records, what is in the way)",
		Example: "  arianet paas domains dns-check www.example.com",
		Args:    cobra.ExactArgs(1), RunE: run("/dns/check", false),
	}
	return []*cobra.Command{auto, check}
}

// liveLogs prints the latest lines of each running instance of a service.
func (s *paas) liveLogs(service string, tail int) error {
	if tail < 1 || tail > 5000 {
		return errors.New("--tail is 1 to 5000")
	}
	if service == "" {
		service = "web"
	}
	app, err := s.resolveApp(nil)
	if err != nil {
		return err
	}
	cc, err := s.client()
	if err != nil {
		return nil
	}
	var list []struct {
		Instance string `json:"instance"`
		Log      string `json:"log"`
	}
	raw, err := paasGet(cc, servicePath(app, service)+"/logs", url.Values{"tail": {strconv.Itoa(tail)}}, &list)
	if err != nil {
		return paasAPIError(err)
	}
	if jsonMode() {
		printRawJSON(raw)
		return nil
	}
	if len(list) == 0 {
		printer.Info("No instance of " + service + " is running (arianet paas logs shows the history).")
		return nil
	}
	for _, l := range list {
		fmt.Printf("== %s ==\n", printer.CleanLine(l.Instance))
		fmt.Print(printer.Clean(l.Log))
		if l.Log != "" && !strings.HasSuffix(l.Log, "\n") {
			fmt.Println()
		}
	}
	return nil
}
