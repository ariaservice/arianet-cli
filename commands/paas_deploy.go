package commands

import (
	"archive/tar"
	"bufio"
	"bytes"
	"compress/gzip"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"net/http"
	"net/url"
	"os"
	"path"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"time"

	"github.com/ariaservice/arianet-cli/internal/api"
	"github.com/ariaservice/arianet-cli/internal/printer"
	"github.com/spf13/cobra"
)

// arianet paas deploy (baas-service docs/apps.md A10): the source tree goes to
// the platform as a gzip tar; detection and the build run there, the same
// path a GitHub/GitLab push takes. arianet.yaml (or a docker-compose file)
// at the root describes several services; --template makes the app from a
// one-click template.

// paasMaxSource is the largest archive the platform takes.
const paasMaxSource = 200 << 20

// paasProjectFiles are the project files deploy applies, in order.
var paasProjectFiles = []string{"arianet.yaml", "arianet.yml", "docker-compose.yml", "docker-compose.yaml", "compose.yaml", "compose.yml"}

// paasAlwaysIgnored never leave the machine.
var paasAlwaysIgnored = []string{".git", "node_modules", "vendor", ".env", ".env.*", ".arianet", ".DS_Store"}

// paasWait bounds a deploy's build and start; paasPoll is the pause between
// reads of a build on a server without event streams (tests shorten both).
var (
	paasWait = 30 * time.Minute
	paasPoll = 2 * time.Second
)

// paasFile is one file of the source archive.
type paasFile struct {
	Path  string
	Local string
	Size  int64
	Mode  fs.FileMode
}

type paasPack struct {
	Files   []paasFile
	Bytes   int64
	Ignored int
	Skipped []string
}

// readIgnoreRules reads a .gitignore-style file (missing: none). Negations
// (!) are not supported and skipped; **/ is an unanchored pattern.
func readIgnoreRules(file string) ([]siteIgnoreRule, error) {
	f, err := os.Open(file)
	if errors.Is(err, fs.ErrNotExist) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	defer func() { _ = f.Close() }()
	var rules []siteIgnoreRule
	sc := bufio.NewScanner(f)
	for sc.Scan() {
		line := strings.TrimSpace(sc.Text())
		if line == "" || strings.HasPrefix(line, "#") || strings.HasPrefix(line, "!") {
			continue
		}
		r := siteIgnoreRule{}
		line = strings.TrimSuffix(line, "/**")
		if strings.HasSuffix(line, "/") {
			r.dirOnly = true
			line = strings.TrimRight(line, "/")
		}
		for strings.HasPrefix(line, "**/") {
			line = strings.TrimPrefix(line, "**/")
		}
		if strings.HasPrefix(line, "/") {
			r.anchored = true
			line = strings.TrimLeft(line, "/")
		}
		if line == "" {
			continue
		}
		if _, err := path.Match(line, ""); err != nil {
			continue // a pattern this matcher cannot read is not a reason to refuse the deploy
		}
		r.pattern = line
		rules = append(rules, r)
	}
	return rules, sc.Err()
}

// scanPaaSSource lists the files of dir that deploy sends: .gitignore and
// .arianetignore at the root are honoured, paasAlwaysIgnored never sent,
// links and special files skipped.
func scanPaaSSource(dir string) (*paasPack, error) {
	root, err := filepath.EvalSymlinks(dir)
	if err != nil {
		return nil, err
	}
	if st, err := os.Stat(root); err != nil {
		return nil, err
	} else if !st.IsDir() {
		return nil, fmt.Errorf("%s is not a directory", dir)
	}
	var rules []siteIgnoreRule
	for _, p := range paasAlwaysIgnored {
		rules = append(rules, siteIgnoreRule{pattern: p})
	}
	for _, name := range []string{".gitignore", siteIgnoreFile} {
		more, err := readIgnoreRules(filepath.Join(root, name))
		if err != nil {
			return nil, err
		}
		rules = append(rules, more...)
	}
	pk := &paasPack{}
	err = filepath.WalkDir(root, func(p string, d fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		if p == root {
			return nil
		}
		relOS, err := filepath.Rel(root, p)
		if err != nil {
			return err
		}
		rel := filepath.ToSlash(relOS)
		if siteIgnored(rules, rel, d.IsDir()) && path.Base(rel) != siteIgnoreFile {
			pk.Ignored++
			if d.IsDir() {
				return filepath.SkipDir
			}
			return nil
		}
		if d.IsDir() {
			return nil
		}
		if !d.Type().IsRegular() {
			pk.Skipped = append(pk.Skipped, rel)
			return nil
		}
		info, err := d.Info()
		if err != nil {
			return err
		}
		pk.Files = append(pk.Files, paasFile{Path: rel, Local: p, Size: info.Size(), Mode: info.Mode()})
		pk.Bytes += info.Size()
		return nil
	})
	if err != nil {
		return nil, err
	}
	sort.Slice(pk.Files, func(i, j int) bool { return pk.Files[i].Path < pk.Files[j].Path })
	return pk, nil
}

// writePaaSArchive writes the pack as a gzip tar; an executable file keeps
// mode 0755 (scripts, gradlew), the rest are 0644.
func writePaaSArchive(w io.Writer, pk *paasPack) error {
	gz := gzip.NewWriter(w)
	tw := tar.NewWriter(gz)
	for _, f := range pk.Files {
		mode := int64(0o644)
		if f.Mode&0o111 != 0 {
			mode = 0o755
		}
		if err := tw.WriteHeader(&tar.Header{Typeflag: tar.TypeReg, Name: f.Path, Size: f.Size, Mode: mode, ModTime: siteArchiveTime}); err != nil {
			return err
		}
		src, err := os.Open(f.Local)
		if err != nil {
			return err
		}
		n, err := io.CopyN(tw, src, f.Size)
		_ = src.Close()
		if err != nil || n != f.Size {
			return fmt.Errorf("%s changed while it was packed", f.Path)
		}
	}
	if err := tw.Close(); err != nil {
		return err
	}
	return gz.Close()
}

// paasProjectFile is the project file at dir's root ("" when none).
func paasProjectFile(dir string) string {
	for _, n := range paasProjectFiles {
		if st, err := os.Stat(filepath.Join(dir, n)); err == nil && st.Mode().IsRegular() {
			return n
		}
	}
	return ""
}

// paasProjectResult is POST /apps/{app}/project (or /plan, from-template).
type paasProjectResult struct {
	paasApp
	Services []struct {
		paasService
		Action  string   `json:"action"`
		Env     []string `json:"env"`
		BuildID *int64   `json:"build_id"`
		Next    *string  `json:"next"`
	} `json:"services"`
	Warnings []string     `json:"warnings"`
	Estimate paasEstimate `json:"estimate"`
}

func printProjectResult(r paasProjectResult, plan bool) {
	rows := make([][]string, 0, len(r.Services))
	for _, sv := range r.Services {
		vol := "-"
		if sv.VolumeGB > 0 {
			vol = fmt.Sprintf("%d GB", sv.VolumeGB)
		}
		next := "-"
		if sv.Next != nil && *sv.Next != "" {
			next = *sv.Next
		}
		action := sv.Action
		if plan && action != "" {
			action = "would be " + action
		}
		rows = append(rows, []string{sv.Name, sv.Kind, action, paasCPU(sv.CPUMillis), paasMem(sv.MemoryMB),
			fmt.Sprintf("%d-%d", sv.InstancesMin, sv.InstancesMax), vol, next})
	}
	printer.New(cfg.Output).Table([]string{"Service", "Kind", "Action", "CPU", "Memory", "Instances", "Volume", "Waits for"}, rows)
	printEstimate(r.Estimate)
	for _, w := range r.Warnings {
		printer.Warn(w)
	}
}

// parseTemplateSets turns --set web.cpu=500 into the API's per-service
// overrides: cpu (millicores), memory (MB), volume (GB), min, max, always-on.
func parseTemplateSets(sets []string) (map[string]map[string]any, error) {
	out := map[string]map[string]any{}
	fields := map[string]string{"cpu": "cpu_millis", "memory": "memory_mb", "volume": "volume_gb", "min": "instances_min",
		"max": "instances_max", "always-on": "always_on", "always_on": "always_on"}
	for _, raw := range sets {
		for _, s := range strings.Split(raw, ",") {
			s = strings.TrimSpace(s)
			if s == "" {
				continue
			}
			k, v, ok := strings.Cut(s, "=")
			svc, field, ok2 := strings.Cut(k, ".")
			if !ok || !ok2 || svc == "" {
				return nil, fmt.Errorf("--set %q: want <service>.<cpu|memory|volume|min|max|always-on>=<value>", s)
			}
			name, known := fields[field]
			if !known {
				return nil, fmt.Errorf("--set %q: %q is cpu, memory, volume, min, max or always-on", s, field)
			}
			if out[svc] == nil {
				out[svc] = map[string]any{}
			}
			if name == "always_on" {
				b, err := strconv.ParseBool(v)
				if err != nil {
					return nil, fmt.Errorf("--set %q: true or false", s)
				}
				out[svc][name] = b
				continue
			}
			n, err := strconv.ParseInt(v, 10, 64)
			if err != nil || n < 0 {
				return nil, fmt.Errorf("--set %q: a whole number", s)
			}
			out[svc][name] = n
		}
	}
	return out, nil
}

func (s *paas) deployCmd() *cobra.Command {
	var service, dir, template string
	var dryRun, noWait, yes bool
	var sets, without, with []string
	cmd := &cobra.Command{
		Use:   "deploy",
		Short: "Deploy the app in this folder (no Dockerfile needed), or one from a template",
		Long: `Deploy the project in the current folder (or --dir). No Dockerfile is needed: the source is sent to
the platform, which detects the language (Node.js, Python, PHP/Laravel, Go, static) and builds it;
your own Dockerfile wins and arianet.toml overrides the detection. .gitignore and .arianetignore at the
root are honoured; .git, node_modules, vendor, .env files and .arianet are never sent.

The app is the one in .arianet/app.json, else --app, else the folder's name; the first deploy creates
it and writes .arianet/app.json. With arianet.yaml (or docker-compose.yml) at the root the file's
services are created or changed first and the source goes to each service built from it; otherwise
the source goes to one service (--service, default web, created when missing).

The build's output is printed as it runs, then the service is started and the URL printed.
--dry-run shows what would be sent and, for an existing app, the project file's plan and price.

--template creates the app from a one-click template instead (arianet paas templates list): every
service is priced first; --set changes a service's resources, e.g. --set web.cpu=1000 --set db.volume=20;
--without leaves an optional part out and --with adds one the template leaves out by default.`,
		Example: `  cd myApp && arianet paas deploy
  arianet paas deploy --app shop --dir ./backend
  arianet paas deploy --dry-run
  arianet paas deploy --template wordpress --app blog
  arianet paas deploy --template wordpress --app blog --set wordpress.memory=1024 --set db.volume=10 --yes
  arianet paas deploy --template laravel --app shop --without redis --yes`,
		Args: cobra.NoArgs,
		RunE: func(cmd *cobra.Command, args []string) error {
			if dir == "" {
				dir = "."
			}
			abs, err := filepath.Abs(dir)
			if err != nil {
				return err
			}
			link, err := readPaaSLink(abs)
			if err != nil {
				return err
			}
			name := s.app
			if name == "" && link != nil {
				name = link.App
			}
			if name == "" {
				name = slugAppName(filepath.Base(abs))
			}
			if name, err = s.resolveApp([]string{name}); err != nil {
				return err
			}
			if template != "" {
				return s.deployTemplate(abs, name, template, templateChoice{sets: sets, without: splitList(without), with: splitList(with)}, dryRun, noWait, yes)
			}
			if len(sets) > 0 || len(without) > 0 || len(with) > 0 {
				return errors.New("--set, --without and --with are for --template; change a service with arianet paas scale")
			}
			return s.deploySource(abs, name, service, dryRun, noWait)
		},
	}
	f := cmd.Flags()
	f.StringVar(&service, "service", "web", "the service the source goes to (without a project file)")
	f.StringVar(&dir, "dir", "", "the project folder (default: the current one)")
	f.BoolVar(&dryRun, "dry-run", false, "show what would be sent and the plan; change nothing")
	f.BoolVar(&noWait, "no-wait", false, "return once the source is uploaded; do not follow the build")
	f.StringVar(&template, "template", "", "create the app from a one-click template (arianet paas templates list)")
	f.StringArrayVar(&sets, "set", nil, "with --template: a service's resource, <service>.<cpu|memory|volume|min|max|always-on>=<value> (repeatable)")
	f.BoolVarP(&yes, "yes", "y", false, "with --template: create without asking after the price")
	f.StringArrayVar(&without, "without", nil, "with --template: leave out an optional part (repeatable or comma separated)")
	f.StringArrayVar(&with, "with", nil, "with --template: add a part the template leaves out by default (repeatable or comma separated)")
	return cmd
}

func isNotFound(err error) bool {
	var apiErr *api.APIError
	return errors.As(err, &apiErr) && apiErr.Status == http.StatusNotFound
}

// ensureApp reads the app, creating it when it does not exist (dry: nil).
func (s *paas) ensureApp(cc *api.CloudClient, name string, dry bool) (*paasApp, error) {
	var a paasApp
	if _, err := paasGet(cc, appPath(name), nil, &a); err == nil {
		return &a, nil
	} else if !isNotFound(err) {
		return nil, err
	}
	if dry {
		fmt.Printf("App %s does not exist yet: it would be created.\n", name)
		return nil, nil
	}
	if _, err := paasSend(cc, "POST", "/apps", map[string]any{"name": name}, &a); err != nil {
		return nil, err
	}
	printer.Success(fmt.Sprintf("App %s created: %s", a.Name, a.URL))
	return &a, nil
}

func (s *paas) pack(dir string) (*paasPack, error) {
	pk, err := scanPaaSSource(dir)
	if err != nil {
		return nil, err
	}
	if len(pk.Files) == 0 {
		return nil, errors.New("nothing to deploy: the folder has no files (after .gitignore and .arianetignore)")
	}
	return pk, nil
}

func (s *paas) deploySource(dir, name, service string, dry, noWait bool) error {
	projectFile := paasProjectFile(dir)
	pk, err := s.pack(dir)
	if err != nil {
		return err
	}
	cc, err := s.client()
	if err != nil {
		return nil
	}
	a, err := s.ensureApp(cc, name, dry)
	if err != nil {
		return paasAPIError(err)
	}
	fmt.Printf("Source: %d files, %s (%d left out by the ignore rules)\n", len(pk.Files), siteBytes(pk.Bytes), pk.Ignored)
	if pk.Bytes > paasMaxSource {
		printer.Warn(fmt.Sprintf("The source is over %s before compression: leave build outputs out with .arianetignore.", siteBytes(paasMaxSource)))
	}
	var targets []string
	if projectFile != "" {
		src, err := os.ReadFile(filepath.Join(dir, projectFile))
		if err != nil {
			return err
		}
		fmt.Printf("Project file: %s\n", projectFile)
		if dry {
			if a == nil {
				printer.Info("The plan and its price are shown once the app exists (a deploy without --dry-run creates it).")
				return nil
			}
			var r paasProjectResult
			if _, err := paasYAML(cc, appPath(name)+"/project/plan", src, &r); err != nil {
				return paasAPIError(err)
			}
			printProjectResult(r, true)
			return nil
		}
		var r paasProjectResult
		if _, err := paasYAML(cc, appPath(name)+"/project", src, &r); err != nil {
			return paasAPIError(err)
		}
		printProjectResult(r, false)
		for _, sv := range r.Services {
			if sv.Next != nil && *sv.Next == "source" {
				targets = append(targets, sv.Name)
			}
		}
		if err := s.saveLink(dir, name, a); err != nil {
			return err
		}
		if len(targets) == 0 {
			printer.Info("No service is built from this folder's source: images are imported and run.")
			return s.finish(cc, name, nil, noWait)
		}
	} else {
		if dry {
			fmt.Printf("The source would be built for service %s (detected on the platform; your Dockerfile wins).\n", service)
			return nil
		}
		has := false
		for _, sv := range a.Services {
			if sv.Name == service {
				has = true
			}
		}
		if !has {
			kind := "web"
			if len(a.Services) > 0 {
				for _, sv := range a.Services {
					if sv.Kind == "web" {
						kind = "worker"
					}
				}
			}
			var sv paasService
			if _, err := paasSend(cc, "POST", appPath(name)+"/services", map[string]any{"name": service, "kind": kind, "build": map[string]any{"builder": "auto"}}, &sv); err != nil {
				return paasAPIError(err)
			}
			printer.Success(fmt.Sprintf("Service %s (%s) created: %s, %s.", sv.Name, sv.Kind, paasCPU(sv.CPUMillis), paasMem(sv.MemoryMB)))
		}
		targets = []string{service}
		if err := s.saveLink(dir, name, a); err != nil {
			return err
		}
	}
	builds, err := s.upload(cc, name, targets, pk)
	if err != nil {
		return err
	}
	return s.finish(cc, name, builds, noWait)
}

// paasYAML posts a project file.
func paasYAML(cc *api.CloudClient, p string, src []byte, out any) (json.RawMessage, error) {
	var raw json.RawMessage
	if err := cc.Upload(http.MethodPost, p, nil, bytes.NewReader(src), int64(len(src)), "application/yaml", &raw); err != nil {
		return nil, err
	}
	return raw, paasData(raw, out)
}

func (s *paas) saveLink(dir, name string, a *paasApp) error {
	l := paasLink{App: name}
	if a != nil {
		l.Region, l.URL = a.Region, a.URL
	}
	if old, _ := readPaaSLink(dir); old != nil && *old == l {
		return nil
	}
	if err := writePaaSLink(dir, l); err != nil {
		return fmt.Errorf("link the folder: %w", err)
	}
	printer.Info(fmt.Sprintf("Linked this folder to app %s (%s).", name, paasLinkFile))
	return nil
}

// upload sends the archive to each service and returns the builds by service.
func (s *paas) upload(cc *api.CloudClient, app string, services []string, pk *paasPack) (map[string]paasBuild, error) {
	tmp, err := os.CreateTemp("", "arianet-app-*.tar.gz")
	if err != nil {
		return nil, err
	}
	defer func() { _ = os.Remove(tmp.Name()) }()
	defer func() { _ = tmp.Close() }()
	if err := writePaaSArchive(tmp, pk); err != nil {
		return nil, err
	}
	size, err := tmp.Seek(0, io.SeekCurrent)
	if err != nil {
		return nil, err
	}
	if size > paasMaxSource {
		return nil, fmt.Errorf("the archive is %s; the platform takes at most %s: leave build outputs and data out with .arianetignore", siteBytes(size), siteBytes(paasMaxSource))
	}
	builds := map[string]paasBuild{}
	for _, svc := range services {
		if _, err := tmp.Seek(0, io.SeekStart); err != nil {
			return nil, err
		}
		fmt.Printf("Uploading %s to service %s...\n", siteBytes(size), svc)
		var raw json.RawMessage
		body := &progressReader{r: tmp, total: size}
		err := cc.Upload(http.MethodPost, servicePath(app, svc)+"/upload", nil, body, size, "application/gzip", &raw)
		fmt.Fprintln(os.Stderr)
		if err != nil {
			return nil, paasAPIError(err)
		}
		var b paasBuild
		if err := paasData(raw, &b); err != nil {
			return nil, err
		}
		builds[svc] = b
		printer.Info(fmt.Sprintf("Build #%d of %s queued.", b.ID, svc))
	}
	return builds, nil
}

// finish follows the builds and the services' start and prints the URL.
func (s *paas) finish(cc *api.CloudClient, app string, builds map[string]paasBuild, noWait bool) error {
	if noWait {
		printer.Info("Follow it with: arianet paas logs --follow (or arianet paas builds list)")
		return nil
	}
	deadline := time.Now().Add(paasWait)
	failed, skipped := false, 0
	for _, svc := range sortedKeys(builds) {
		b, err := s.followBuild(cc, app, builds[svc], deadline)
		if err != nil {
			return err
		}
		switch b.Status {
		case "succeeded":
			printer.Success(fmt.Sprintf("Build #%d of %s succeeded.", b.ID, svc))
		case "skipped":
			skipped++
			printer.Info(fmt.Sprintf("Build #%d of %s skipped: %s", b.ID, svc, skippedReason(b)))
		default:
			failed = true
			msg := fmt.Sprintf("Build #%d of %s %s", b.ID, svc, b.Status)
			if b.ErrorCode != nil {
				msg += " (" + *b.ErrorCode + ")"
			}
			if b.Error != nil && *b.Error != "" {
				msg += ": " + *b.Error
			}
			printer.Error(msg)
		}
	}
	if failed {
		return errors.New("the deploy failed: see the build output above (arianet paas builds log <id>)")
	}
	if len(builds) > 0 && skipped == len(builds) {
		return nil // nothing was built: the live releases stay
	}
	a, err := s.waitRunning(cc, app, deadline)
	if err != nil {
		return err
	}
	printAppStatus(*a)
	printer.Success("Live at " + a.URL)
	return nil
}

// skippedReason says why a build was skipped (nothing was built or released).
func skippedReason(b paasBuild) string {
	if b.ErrorCode != nil && *b.ErrorCode == "paths_unchanged" {
		return "the push changed no file under the service's watch paths, nothing was built."
	}
	if b.Error != nil && *b.Error != "" {
		return *b.Error
	}
	return "nothing was built."
}

// followBuild prints a build's output and returns its final state: over
// the app's event stream, or by reading it again on a server without one.
func (s *paas) followBuild(cc *api.CloudClient, app string, b paasBuild, deadline time.Time) (paasBuild, error) {
	got, err := streamBuild(cc, app, b, deadline)
	if !api.IsNoStream(err) {
		return got, err
	}
	noStreamFallback("the build", err)
	return pollBuild(cc, app, b, deadline)
}

// pollBuild is followBuild for a server without event streams.
func pollBuild(cc *api.CloudClient, app string, b paasBuild, deadline time.Time) (paasBuild, error) {
	printed := 0
	id := strconv.FormatInt(b.ID, 10)
	for {
		var l struct {
			Status string `json:"status"`
			Log    string `json:"log"`
		}
		if _, err := paasGet(cc, appPath(app)+"/builds/"+id+"/log", nil, &l); err == nil {
			if len(l.Log) < printed {
				printed = 0 // the log was replaced (a retried build)
			}
			if len(l.Log) > printed {
				fmt.Print(printer.Clean(l.Log[printed:]))
				printed = len(l.Log)
			}
		}
		if _, err := paasGet(cc, appPath(app)+"/builds/"+id, nil, &b); err != nil {
			return b, paasAPIError(err)
		}
		if b.Status != "queued" && b.Status != "building" {
			if printed > 0 {
				fmt.Println()
			}
			return b, nil
		}
		if time.Now().After(deadline) {
			return b, fmt.Errorf("build #%d is still %s; follow it with arianet paas builds log %d", b.ID, b.Status, b.ID)
		}
		time.Sleep(paasPoll)
	}
}

// waitRunning waits until no service is building or deploying: the app
// read once, then its event stream until the services settle, then read
// once more for the answer.
func (s *paas) waitRunning(cc *api.CloudClient, app string, deadline time.Time) (*paasApp, error) {
	var a paasApp
	if _, err := paasGet(cc, appPath(app), nil, &a); err != nil {
		return nil, paasAPIError(err)
	}
	settled := true
	for _, sv := range a.Services {
		switch sv.Status {
		case "created", "queued", "building", "released", "deploying", "failed":
			settled = false
		}
	}
	if settled {
		return &a, nil
	}
	err := streamRunning(cc, app, a.Services, deadline)
	if api.IsNoStream(err) {
		noStreamFallback("the services", err)
		return pollRunning(cc, app, deadline)
	}
	if err != nil {
		return nil, err
	}
	if _, err := paasGet(cc, appPath(app), nil, &a); err != nil {
		return nil, paasAPIError(err)
	}
	return &a, nil
}

// pollRunning is waitRunning for a server without event streams.
func pollRunning(cc *api.CloudClient, app string, deadline time.Time) (*paasApp, error) {
	shown := ""
	for {
		var a paasApp
		if _, err := paasGet(cc, appPath(app), nil, &a); err != nil {
			return nil, paasAPIError(err)
		}
		busy := ""
		for _, sv := range a.Services {
			switch sv.Status {
			case "created", "queued", "building", "released", "deploying":
				busy = sv.Name + " is " + sv.Status
			case "failed":
				var inst struct {
					Reason  *string `json:"reason"`
					Message *string `json:"message"`
				}
				_, _ = paasGet(cc, servicePath(app, sv.Name)+"/instances", nil, &inst)
				msg := "service " + sv.Name + " cannot run"
				if inst.Reason != nil {
					msg += ": " + *inst.Reason
				}
				if inst.Message != nil {
					msg += " (" + *inst.Message + ")"
				}
				return nil, errors.New(msg + "; see arianet paas logs --service " + sv.Name)
			}
		}
		if busy == "" {
			return &a, nil
		}
		if busy != shown {
			printer.Info("Starting: " + busy + "...")
			shown = busy
		}
		if time.Now().After(deadline) {
			return nil, errors.New(busy + " after the wait; check arianet paas status")
		}
		time.Sleep(paasPoll)
	}
}

// templateChoice is what deploy --template changes in the template.
type templateChoice struct {
	sets, without, with []string
}

func (s *paas) deployTemplate(dir, name, template string, choice templateChoice, dry, noWait, yes bool) error {
	overrides, err := parseTemplateSets(choice.sets)
	if err != nil {
		return err
	}
	cc, err := s.client()
	if err != nil {
		return nil
	}
	tpath := "/app-templates/" + url.PathEscape(template)
	var t paasTemplate
	changes := map[string]any{}
	if len(overrides) > 0 {
		changes["services"] = overrides
	}
	if len(choice.without) > 0 {
		changes["without"] = choice.without
	}
	if len(choice.with) > 0 {
		changes["with"] = choice.with
	}
	if len(changes) > 0 {
		_, err = paasSend(cc, "POST", tpath+"/estimate", changes, &t)
	} else {
		_, err = paasGet(cc, tpath, nil, &t)
	}
	if err != nil {
		return paasAPIError(err)
	}
	printTemplate(t)
	if dry {
		fmt.Printf("App %s would be created from %s with these services.\n", name, t.Slug)
		return nil
	}
	if !yes && !confirm(fmt.Sprintf("Create app %s from %s at this price (billed per hour from the wallet)?", name, t.Name)) {
		printer.Info("Cancelled.")
		return nil
	}
	body := map[string]any{"name": name, "template": template}
	for k, v := range changes {
		body[k] = v
	}
	var r paasProjectResult
	if _, err := paasSend(cc, "POST", "/apps/from-template", body, &r); err != nil {
		return paasAPIError(err)
	}
	printer.Success(fmt.Sprintf("App %s created from %s: %s", r.Name, t.Name, r.URL))
	printProjectResult(r, false)
	a := r.paasApp
	var targets []string
	for _, sv := range r.Services {
		if sv.Next != nil && *sv.Next == "source" {
			targets = append(targets, sv.Name)
		}
	}
	if err := s.saveLink(dir, name, &a); err != nil {
		return err
	}
	if len(targets) == 0 {
		return s.finish(cc, name, nil, noWait)
	}
	pk, err := scanPaaSSource(dir)
	if err != nil || len(pk.Files) == 0 || !looksLikeSource(dir) {
		printer.Info(fmt.Sprintf("Service(s) %s are built from your code: run arianet paas deploy in its folder.", strings.Join(targets, ", ")))
		return nil
	}
	builds, err := s.upload(cc, name, targets, pk)
	if err != nil {
		return err
	}
	return s.finish(cc, name, builds, noWait)
}

// paasSourceMarkers are files that show a folder holds an app's source.
var paasSourceMarkers = []string{"package.json", "composer.json", "requirements.txt", "pyproject.toml", "go.mod", "Dockerfile", "index.html", "arianet.toml"}

// looksLikeSource reports whether dir holds an app's source (a template's
// from-source services get it only then, never a random folder).
func looksLikeSource(dir string) bool {
	for _, m := range paasSourceMarkers {
		if st, err := os.Stat(filepath.Join(dir, m)); err == nil && st.Mode().IsRegular() {
			return true
		}
	}
	return false
}
