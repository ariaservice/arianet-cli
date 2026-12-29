package commands

import (
	"archive/tar"
	"bufio"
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
	"unicode"

	"github.com/ariaservice/arianet-cli/internal/api"
	"github.com/ariaservice/arianet-cli/internal/printer"
	"github.com/ariaservice/arianet-cli/internal/sitebundle"
	"github.com/ariaservice/arianet-cli/internal/update"
	"github.com/spf13/cobra"
)

// sites: static and single-page sites of a project (arianet-infra-tasks
// #1373), served at https://<site>.<sites domain> and at custom domains.
// deploy packs a directory (a build output) into a tar.gz, opens a
// deployment, sends the archive straight to its upload URL and finalizes it.

var baasSiteCols = cols("Name", "name", "URL", "url", "Runtime", "runtime", "Live", "live_deployment.id", "SPA fallback", "spa_fallback",
	"Clean URLs", "clean_urls", "Updated", "updated_at")

var baasDeploymentCols = cols("ID", "id", "Status", "status", "Live", "live", "Source", "source", "Files", "file_count",
	"Bytes", "bytes", "Server", "server.entry", "Created", "created_at", "Ready", "ready_at", "Error", "error")

// baasDeploymentDetailCols is one deployment, with its server bundle
// (docs/ssr.md; "-" for a static deployment).
var baasDeploymentDetailCols = cols("ID", "id", "Status", "status", "Live", "live", "Source", "source", "Files", "file_count",
	"Bytes", "bytes", "Server entry", "server.entry", "Server bundle SHA-256", "server.sha256", "Server bundle bytes", "server.bytes",
	"Created", "created_at", "Ready", "ready_at", "Error", "error")

// siteIgnoreFile lists paths deploy leaves out (one glob a line, # comments,
// a trailing / for directories only, a leading / for a path from the root).
const siteIgnoreFile = ".arianetignore"

// siteArchiveTime is every archive entry's modification time, so the same
// files give the same archive.
var siteArchiveTime = time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)

// The sites server's path rules (docs/sites.md): checked here too, so a bad
// name is reported before anything is uploaded.
const (
	siteMaxSegment = 255
	siteMaxPath    = 1024
)

func sitesPath(id string) string { return "/projects/" + id + "/sites" }

func sitePath(id, site string) string { return sitesPath(id) + "/" + url.PathEscape(site) }

// checkSiteName refuses what cannot be a site name in a path; the service
// checks the rest (3-40 of a-z, 0-9 and -).
func checkSiteName(name string) (string, error) {
	name = strings.TrimSpace(name)
	if name == "" {
		return "", fmt.Errorf("--site is required: the site's name (arianet baas sites list)")
	}
	if strings.ContainsAny(name, "/\\?#% ") || name == "." || name == ".." {
		return "", fmt.Errorf("invalid site name %q", name)
	}
	return name, nil
}

// ─── the archive ─────────────────────────────────────────────────────────────

// siteFile is one file of a site: its path in the archive and on disk.
type siteFile struct {
	Path  string // relative, with /
	Local string
	Size  int64
}

// sitePack is the files deploy sends, in path order.
type sitePack struct {
	Files   []siteFile
	Bytes   int64
	Skipped []string // links and other non-regular entries, left out
	Ignored int      // left out by .arianetignore or by default
	// AllowEmpty: a server deployment's static part may be empty (the
	// server answers everything).
	AllowEmpty bool
}

type siteIgnoreRule struct {
	pattern  string
	dirOnly  bool
	anchored bool
}

// readSiteIgnore reads dir/.arianetignore; none is no rule.
func readSiteIgnore(dir string) ([]siteIgnoreRule, error) {
	f, err := os.Open(filepath.Join(dir, siteIgnoreFile))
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
		if line == "" || strings.HasPrefix(line, "#") {
			continue
		}
		r := siteIgnoreRule{}
		if strings.HasSuffix(line, "/") {
			r.dirOnly = true
			line = strings.TrimRight(line, "/")
		}
		if strings.HasPrefix(line, "/") {
			r.anchored = true
			line = strings.TrimLeft(line, "/")
		}
		if line == "" {
			continue
		}
		if _, err := path.Match(line, ""); err != nil {
			return nil, fmt.Errorf("%s: invalid pattern %q", siteIgnoreFile, sc.Text())
		}
		r.pattern = line
		rules = append(rules, r)
	}
	return rules, sc.Err()
}

// ignored reports whether rel (relative, with /) is left out.
func siteIgnored(rules []siteIgnoreRule, rel string, isDir bool) bool {
	base := path.Base(rel)
	if base == ".git" || base == siteIgnoreFile || base == ".DS_Store" {
		return true
	}
	for _, r := range rules {
		if r.dirOnly && !isDir {
			continue
		}
		if ok, _ := path.Match(r.pattern, rel); ok {
			return true
		}
		if !r.anchored && !strings.Contains(r.pattern, "/") {
			if ok, _ := path.Match(r.pattern, base); ok {
				return true
			}
		}
	}
	return false
}

// checkSitePath refuses a path the sites server would refuse.
func checkSitePath(rel string) error {
	if rel == "" || strings.HasPrefix(rel, "/") || len(rel) > siteMaxPath {
		return fmt.Errorf("%q cannot be deployed: a path is relative and at most %d bytes", rel, siteMaxPath)
	}
	for _, seg := range strings.Split(rel, "/") {
		if seg == "" || seg == "." || seg == ".." || len(seg) > siteMaxSegment {
			return fmt.Errorf("%q cannot be deployed: empty, . or .. segments and names over %d bytes are refused", rel, siteMaxSegment)
		}
	}
	for _, r := range rel {
		if r == '\\' || unicode.IsControl(r) {
			return fmt.Errorf("%q cannot be deployed: backslashes and control characters are refused in paths", rel)
		}
	}
	return nil
}

// scanSite lists the regular files under dir. Links and other special
// files are skipped (named in Skipped); .arianetignore, .git and .DS_Store
// are left out.
func scanSite(dir string) (*sitePack, error) {
	return scanSiteSources(dir, []sitebundle.Source{{Local: dir}})
}

// scanSiteSources lists the regular files of several directories, each at
// its path in the archive (a server deployment's static part gathers
// .next/static as _next/static and public/ at the root, docs/ssr.md).
// .arianetignore is read from ignoreDir and matched against archive paths;
// an optional source that does not exist is no error.
func scanSiteSources(ignoreDir string, srcs []sitebundle.Source) (*sitePack, error) {
	var rules []siteIgnoreRule
	if root, err := filepath.EvalSymlinks(ignoreDir); err == nil {
		if rules, err = readSiteIgnore(root); err != nil {
			return nil, err
		}
	}
	pk := &sitePack{}
	seen := map[string]string{}
	for _, src := range srcs {
		root, err := filepath.EvalSymlinks(src.Local)
		if src.Optional && errors.Is(err, fs.ErrNotExist) {
			continue
		}
		if err != nil {
			return nil, err
		}
		if st, err := os.Stat(root); err != nil {
			return nil, err
		} else if !st.IsDir() {
			return nil, fmt.Errorf("%s is not a directory", src.Local)
		}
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
			if src.Archive != "" {
				rel = src.Archive + "/" + rel
			}
			if siteIgnored(rules, rel, d.IsDir()) {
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
			if err := checkSitePath(rel); err != nil {
				return err
			}
			if other, dup := seen[rel]; dup {
				return fmt.Errorf("%q would be deployed twice: from %s and %s", rel, other, p)
			}
			seen[rel] = p
			info, err := d.Info()
			if err != nil {
				return err
			}
			pk.Files = append(pk.Files, siteFile{Path: rel, Local: p, Size: info.Size()})
			pk.Bytes += info.Size()
			return nil
		})
		if err != nil {
			return nil, err
		}
	}
	sort.Slice(pk.Files, func(i, j int) bool { return pk.Files[i].Path < pk.Files[j].Path })
	return pk, nil
}

// check refuses a pack past the plan's files or bytes (0: not checked).
func (pk *sitePack) check(maxBytes, maxFiles int64) error {
	if len(pk.Files) == 0 && !pk.AllowEmpty {
		return fmt.Errorf("nothing to deploy: the directory has no files")
	}
	if maxFiles > 0 && int64(len(pk.Files)) > maxFiles {
		return fmt.Errorf("the site has %d files; the plan allows %d a deployment", len(pk.Files), maxFiles)
	}
	if maxBytes > 0 && pk.Bytes > maxBytes {
		return fmt.Errorf("the site's files are %s; the plan allows %s a deployment", siteBytes(pk.Bytes), siteBytes(maxBytes))
	}
	return nil
}

// writeSiteArchive writes the pack as a gzip-compressed tar: regular files
// only, at their relative paths, mode 0644, a fixed time.
func writeSiteArchive(w io.Writer, pk *sitePack) error {
	gz := gzip.NewWriter(w)
	tw := tar.NewWriter(gz)
	for _, f := range pk.Files {
		h := &tar.Header{Typeflag: tar.TypeReg, Name: f.Path, Size: f.Size, Mode: 0o644, ModTime: siteArchiveTime}
		if err := tw.WriteHeader(h); err != nil {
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

// siteBytes is n bytes for people (1024-based).
func siteBytes(n int64) string {
	const unit = 1024
	if n < unit {
		return fmt.Sprintf("%d B", n)
	}
	div, exp := int64(unit), 0
	for m := n / unit; m >= unit && exp < 4; m /= unit {
		div *= unit
		exp++
	}
	return fmt.Sprintf("%.1f %ciB", float64(n)/float64(div), "KMGTP"[exp])
}

// progressReader prints how much of total was read, on stderr.
type progressReader struct {
	r     io.Reader
	total int64
	done  int64
	last  time.Time
}

func (pr *progressReader) Read(b []byte) (int, error) {
	n, err := pr.r.Read(b)
	pr.done += int64(n)
	if time.Since(pr.last) > 100*time.Millisecond || err == io.EOF || pr.done == pr.total {
		pr.last = time.Now()
		pct := 100
		if pr.total > 0 {
			pct = int(pr.done * 100 / pr.total)
		}
		fmt.Fprintf(os.Stderr, "\r  Uploading %s  %s / %s   ", printer.ProgressBar(pct, 100, 24), siteBytes(pr.done), siteBytes(pr.total))
	}
	return n, err
}

// ─── rules flags ─────────────────────────────────────────────────────────────

// siteRules turns --header '<path> <Name>: <value>' and --redirect '<from>
// <to> [status]' (body "headers" / "redirects" as texts) into the API's
// objects, and --clear-headers / --clear-redirects into empty lists.
func siteRules(_ []string, body map[string]any) (map[string]any, error) {
	if rt, ok := body["runtime"].(string); ok {
		rt = strings.ToLower(strings.TrimSpace(rt))
		if rt != "static" && rt != "node" {
			return nil, fmt.Errorf("--runtime is static or node, not %q", rt)
		}
		body["runtime"] = rt
	}
	if raw, ok := body["headers"].([]string); ok {
		list := []map[string]string{}
		for _, h := range raw {
			p, rest, ok := strings.Cut(strings.TrimSpace(h), " ")
			name, value, ok2 := strings.Cut(rest, ":")
			if !ok || !ok2 || strings.TrimSpace(name) == "" {
				return nil, fmt.Errorf("--header %q: expected '<path> <Name>: <value>', e.g. '/assets/* Cache-Control: public, max-age=600'", h)
			}
			list = append(list, map[string]string{"path": p, "name": strings.TrimSpace(name), "value": strings.TrimSpace(value)})
		}
		body["headers"] = list
	}
	if raw, ok := body["redirects"].([]string); ok {
		list := []map[string]any{}
		for _, r := range raw {
			parts := strings.Fields(r)
			if len(parts) < 2 || len(parts) > 3 {
				return nil, fmt.Errorf("--redirect %q: expected '<from> <to> [status]', e.g. '/old/* /new 301'", r)
			}
			rd := map[string]any{"from": parts[0], "to": parts[1]}
			if len(parts) == 3 {
				status, err := strconv.Atoi(parts[2])
				if err != nil {
					return nil, fmt.Errorf("--redirect %q: the status is 301, 302, 307 or 308", r)
				}
				rd["status"] = status
			}
			list = append(list, rd)
		}
		body["redirects"] = list
	}
	for _, f := range []string{"headers", "redirects"} {
		clear, _ := body["clear_"+f].(bool)
		delete(body, "clear_"+f)
		if !clear {
			continue
		}
		if _, given := body[f]; given {
			return nil, fmt.Errorf("--clear-%s and --%s cannot be combined", f, strings.TrimSuffix(f, "s"))
		}
		body[f] = []any{}
	}
	return body, nil
}

var siteSettingFlags = []bodyFlag{
	{"spa-fallback", "spa_fallback", "bool", "serve /index.html for paths that are not files (single-page apps)", false},
	{"clean-urls", "clean_urls", "bool", "serve /about from /about.html (and redirect /about.html to /about)", false},
	{"header", "headers", "texts", "a header rule '<path> <Name>: <value>' (path exact or a prefix ending in *); replaces the site's header rules", false},
	{"redirect", "redirects", "texts", "a redirect rule '<from> <to> [301|302|307|308]'; replaces the site's redirect rules", false},
	{"runtime", "runtime", "string", "static (files only) or node (the deployment's server bundle runs as the site's server: server-side rendering; needs a plan with site servers)", false},
}

// ─── rendering ───────────────────────────────────────────────────────────────

func siteObjects(v any) []map[string]any {
	list, _ := v.([]any)
	out := make([]map[string]any, 0, len(list))
	for _, it := range list {
		if m, ok := it.(map[string]any); ok {
			out = append(out, m)
		}
	}
	return out
}

func renderSites(p *printer.Printer, obj map[string]any) {
	if enabled, ok := obj["enabled"].(bool); ok && !enabled {
		printer.Info("Sites are not available in this region yet.")
		return
	}
	items := siteObjects(obj["data"])
	if len(items) == 0 {
		printer.Info("No site yet: arianet baas sites deploy ./dist --site <name> --create")
	} else {
		headers, rows := rowsOf(items, baasSiteCols)
		p.Table(headers, rows)
	}
	limits, _ := obj["limits"].(map[string]any)
	usage, _ := obj["usage"].(map[string]any)
	if limits == nil {
		return
	}
	n := func(m map[string]any, k string) int64 { v, _ := strconv.ParseInt(cell(m[k]), 10, 64); return v }
	printer.Info(fmt.Sprintf("Sites %d of %d; a deployment up to %s and %d files; storage %s of %s; traffic this month %s of %s",
		len(items), n(limits, "max_sites"), siteBytes(n(limits, "deployment_bytes")), n(limits, "deployment_files"),
		siteBytes(n(usage, "storage_bytes")), siteBytes(n(limits, "storage_bytes")),
		siteBytes(n(usage, "egress_bytes_month")), siteBytes(n(limits, "egress_bytes_month"))))
	servers, _ := obj["servers"].(map[string]any)
	switch {
	case servers == nil:
	case servers["enabled"] != true:
		printer.Info("Site servers (server-side rendering) are not available in this region.")
	case n(servers, "max_server_sites") == 0:
		printer.Info("Site servers (server-side rendering): not included in the project's plan.")
	default:
		nodes := 0
		for _, it := range items {
			if it["runtime"] == "node" {
				nodes++
			}
		}
		printer.Info(fmt.Sprintf("Site servers %d of %d; each up to %d replicas of %d MB memory and %d mCPU; a request up to %d s",
			nodes, n(servers, "max_server_sites"), n(servers, "max_replicas"), n(servers, "memory_mb"), n(servers, "cpu_millis"),
			n(servers, "request_timeout_ms")/1000))
	}
}

func renderSite(p *printer.Printer, obj map[string]any) {
	data, _ := obj["data"].(map[string]any)
	if data == nil {
		data = obj
	}
	printFields(p, data, cols("Name", "name", "URL", "url", "Hostname", "hostname", "Runtime", "runtime", "Environment variables", "has_env",
		"Live deployment", "live_deployment.id", "Server entry", "live_deployment.server.entry",
		"SPA fallback", "spa_fallback", "Clean URLs", "clean_urls", "Created", "created_at", "Updated", "updated_at"))
	for _, h := range siteObjects(data["headers"]) {
		printer.Info(fmt.Sprintf("Header   %s  %s: %s", str(h["path"]), str(h["name"]), str(h["value"])))
	}
	for _, r := range siteObjects(data["redirects"]) {
		printer.Info(fmt.Sprintf("Redirect %s -> %s (%s)", str(r["from"]), str(r["to"]), cell(r["status"])))
	}
	if deps := siteObjects(data["deployments"]); len(deps) > 0 {
		headers, rows := rowsOf(deps, baasDeploymentCols)
		p.TableAdvanced("Deployments", headers, rows)
	}
	if domains := siteObjects(data["domains"]); len(domains) > 0 {
		headers, rows := rowsOf(domains, baasDomainCols)
		p.TableAdvanced("Custom domains", headers, rows)
		for _, d := range domains {
			printDomainRecords(d)
		}
	}
}

// ─── commands ────────────────────────────────────────────────────────────────

func (p *product) baasSitesCmd() *cobra.Command {
	create := p.command(endpoint{use: "create <project-id>", short: "Create a site (its hostname is <name>.<sites domain>)", method: http.MethodPost,
		path: "/projects/{0}/sites", nargs: 1, done: "Site created.", prepare: siteRules,
		example: "  arianet baas sites create 12 --name shop --spa-fallback\n" +
			"  arianet baas sites create 12 --name web --runtime node   # its own Node.js server (server-side rendering)",
		body: append([]bodyFlag{{"name", "name", "string", "site name: 3-40 lowercase letters, digits or -, unique in the region", true}},
			siteSettingFlags...)})
	update := p.command(endpoint{use: "update <project-id> <site>", short: "Rename a site or change its settings", method: http.MethodPatch,
		path: "/projects/{0}/sites/{1}", nargs: 2, done: "Site {1} updated.", prepare: siteRules,
		example: "  arianet baas sites update 12 shop --clean-urls --header '/assets/* Cache-Control: public, max-age=600'\n" +
			"  arianet baas sites update 12 shop --name store\n" +
			"  arianet baas sites update 12 shop --runtime node     # then deploy a server build: arianet baas sites deploy . --site shop",
		body: append(append([]bodyFlag{{"name", "name", "string", "new name (the hostname moves at once; custom domains keep serving it)", false}},
			siteSettingFlags...),
			bodyFlag{"clear-headers", "clear_headers", "bool", "remove every header rule", false},
			bodyFlag{"clear-redirects", "clear_redirects", "bool", "remove every redirect rule", false})})

	cmd := subgroup("sites", "Host static, single-page and server-rendered sites: deploy a build, roll back, environment, custom domains", []string{"site"},
		p.command(endpoint{use: "list <project-id>", aliases: []string{"ls"}, short: "List the project's sites with the plan's limits",
			method: http.MethodGet, path: "/projects/{0}/sites", nargs: 1, render: renderSites,
			example: "  arianet baas sites list 12\n  arianet baas sites list          # in a linked directory"}),
		p.command(endpoint{use: "get <project-id> <site>", aliases: []string{"show"}, short: "Show a site with its deployments and domains",
			method: http.MethodGet, path: "/projects/{0}/sites/{1}", nargs: 2, render: renderSite,
			example: "  arianet baas sites get 12 shop\n  arianet baas sites get 12 shop -o json"}),
		create, update,
		p.command(endpoint{use: "delete <project-id> <site>", aliases: []string{"rm"}, short: "Delete a site, its deployments and its custom domains",
			method: http.MethodDelete, path: "/projects/{0}/sites/{1}", nargs: 2,
			confirm: "Delete site {1} of project #{0} with every deployment and its custom domains?", done: "Site {1} deleted.",
			example: "  arianet baas sites delete 12 shop\n  arianet baas sites delete 12 shop --yes   # no question (scripts)"}),
		p.baasSiteDeployCmd(),
		p.baasSiteDeploymentsCmd(),
		p.baasSiteRollbackCmd(),
		p.baasSiteEnvCmd(),
		p.baasSiteLogsCmd(),
		subgroup("domains", "Serve a site at your own hostname", []string{"domain"}, p.baasSiteDomainAddCmd()),
	)
	cmd.Long = `A project's sites serve static files and single-page apps (a build output such as dist/,
build/ or out/) at https://<site>.<sites domain> and at custom domains, next to the project's
API. Every deployment is kept unchanged; one is live, and rollback makes an earlier one live
again at once.

  arianet baas sites deploy ./dist --site shop --create
  arianet baas sites rollback --site shop

deploy packs the directory's regular files (symbolic links are skipped with a warning) into
a tar.gz, refuses it locally when it passes the plan's files or bytes, uploads it and makes it
live. Paths listed in .arianetignore (one glob a line, # comments, dir/ for directories,
/path from the directory's root) are left out, as are .git and .DS_Store.

A site with runtime node runs its own Node.js server (server-side rendering, API routes:
Next.js standalone, Nuxt, SvelteKit adapter-node, Astro @astrojs/node or any Node.js server),
on plans that include site servers. Its deployments carry a server bundle beside the static
files; its environment variables are kept sealed:

  arianet baas sites create --name web --runtime node
  next build && arianet baas sites deploy . --site web
  arianet baas sites env set --site web --from-file .env.production
  arianet baas sites logs --site web --follow`
	return cmd
}

// sitesAnswer is GET /sites.
type sitesAnswer struct {
	Data   []siteInfo `json:"data"`
	Limits struct {
		DeploymentBytes int64 `json:"deployment_bytes"`
		DeploymentFiles int64 `json:"deployment_files"`
	} `json:"limits"`
	Enabled *bool              `json:"enabled"`
	Servers *siteServersLimits `json:"servers"`
}

// siteServersLimits is GET /sites' servers: the plan's site servers.
type siteServersLimits struct {
	Enabled        bool  `json:"enabled"`
	MaxServerSites int64 `json:"max_server_sites"`
}

type siteInfo struct {
	Name           string          `json:"name"`
	URL            string          `json:"url"`
	Runtime        string          `json:"runtime"`
	LiveDeployment *deploymentInfo `json:"live_deployment"`
}

type deploymentInfo struct {
	ID     int64  `json:"id"`
	Status string `json:"status"`
	Live   bool   `json:"live"`
}

// deleteQuietly removes an unfinished deployment after a refusal, so it
// does not hold one of the site's waiting uploads.
func deleteQuietly(cc *api.CloudClient, path string) {
	_ = cc.Delete(path, nil, nil, nil)
}

// siteServerDeploy is a deployment's server bundle (docs/ssr.md): a build
// output laid out by a preset, or a prebuilt server.tar.gz.
type siteServerDeploy struct {
	preset string // a sitebundle preset, or "bundle" for --server-bundle
	layout *sitebundle.Layout
	file   string
	entry  string
}

func (s *siteServerDeploy) describe() string {
	if s.layout == nil {
		return "prebuilt bundle, starts " + s.entry
	}
	return s.preset + ", starts " + s.entry
}

// planSiteServer decides from the flags and the directory whether a deploy
// carries a server bundle; nil is a static deployment. Without flags a
// framework's server build in dir (Next.js standalone, Nuxt .output, ...)
// makes it a server deployment.
func planSiteServer(dir, server, entry, bundle string) (*siteServerDeploy, error) {
	server = strings.ToLower(strings.TrimSpace(server))
	entry = strings.TrimSpace(entry)
	if bundle != "" {
		if server != "" {
			return nil, fmt.Errorf("--server-bundle and --server cannot be combined: the bundle is built already")
		}
		if entry == "" {
			return nil, fmt.Errorf("--server-bundle needs --entry: the file in the bundle node starts (e.g. server.js)")
		}
		if err := sitebundle.ValidEntry(entry); err != nil {
			return nil, err
		}
		return &siteServerDeploy{preset: "bundle", file: bundle, entry: entry}, nil
	}
	if server == "none" || server == "static" {
		if entry != "" {
			return nil, fmt.Errorf("--entry is the server's start file: it cannot be combined with --server %s", server)
		}
		return nil, nil
	}
	if server == "" && entry == "" {
		preset, err := sitebundle.Detect(dir, "")
		if err != nil || preset == "" {
			return nil, nil // static files
		}
		server = preset
	}
	if server == "" || server == "auto" {
		preset, err := sitebundle.Detect(dir, entry)
		if err != nil {
			return nil, err
		}
		if preset == "" {
			return nil, fmt.Errorf("%s holds no server build: build the app first (Next.js with output: \"standalone\", Nuxt, SvelteKit adapter-node, "+
				"Astro @astrojs/node) and pass its directory, or name the server with --server <preset> or --entry <file>", dir)
		}
		server = preset
	}
	if !sitebundle.ValidPreset(server) {
		return nil, fmt.Errorf("--server is auto, none or one of %s, not %q", strings.Join(sitebundle.Presets, ", "), server)
	}
	l, err := sitebundle.For(server, dir, entry)
	if err != nil {
		return nil, err
	}
	return &siteServerDeploy{preset: server, layout: l, entry: l.Entry}, nil
}

// siteUpload is an upload target the API answered.
type siteUpload struct {
	URL      string            `json:"url"`
	Method   string            `json:"method"`
	Headers  map[string]string `json:"headers"`
	MaxBytes int64             `json:"max_bytes"`
	MaxFiles int64             `json:"max_files"`
}

// send PUTs size bytes of f to target (with a progress bar on a terminal).
func (up siteUpload) send(cc *api.CloudClient, target string, f *os.File, size int64, out any) error {
	if _, err := f.Seek(0, io.SeekStart); err != nil {
		return err
	}
	var body io.Reader = f
	tty := update.IsTerminal(os.Stderr)
	if tty {
		body = &progressReader{r: f, total: size}
	}
	method := up.Method
	if method == "" {
		method = http.MethodPut
	}
	headers := up.Headers
	if headers == nil {
		headers = map[string]string{"Content-Type": "application/gzip"}
	}
	err := cc.UploadTo(method, target, headers, body, size, out)
	if tty {
		fmt.Fprintln(os.Stderr)
	}
	return err
}

// serverUploadURL is the server URL with the bundle's entry and digest.
func serverUploadURL(raw, entry, sum string) (string, error) {
	u, err := url.Parse(raw)
	if err != nil || u.Scheme == "" {
		return "", fmt.Errorf("the API answered an invalid server upload URL")
	}
	q := u.Query()
	q.Set("entry", entry)
	q.Set("sha256", sum)
	u.RawQuery = q.Encode()
	return u.String(), nil
}

func (p *product) baasSiteDeployCmd() *cobra.Command {
	var site, server, entry, bundle string
	var noPromote, create bool
	cmd := &cobra.Command{
		Use:   "deploy [project-id] <dir> --site <name>",
		Short: "Upload a directory as a new deployment of a site and make it live",
		Long: `Upload a build as a new deployment of a site and make it live.

A static site (runtime static) gets the directory's files: pass the build output (dist/, build/,
out/). A site with its own server (runtime node: server-side rendering, API routes) gets a server
bundle (server.tar.gz) beside its static files: pass the app's directory after its build and the
bundle is laid out the way the platform's builder does it:

  next-server     .next/standalone (output: "standalone"), .next/static and public/ beside server.js
  nuxt-server     .output (the default node-server preset), static files from .output/public
  sveltekit-node  build/ (adapter-node) with package.json and node_modules, static build/client
  astro-node      dist/ (@astrojs/node, mode: "standalone") with package.json and node_modules
  node            any Node.js server: the directory, started with --entry <file>

The preset is detected from the build output (--server auto); --server names it, --server none
forces a static deployment, and --server-bundle deploys a server.tar.gz you built yourself
(--entry names its start file; <dir> then holds the static files, possibly none). The bundle is
checked locally with the platform's rules (relative links that stay inside, no hard links or
devices, at most 200,000 entries and 1.5 GiB unpacked, the entry present) before anything is
uploaded. Make a site a server site with: arianet baas sites update <project> <site> --runtime node`,
		Example: `  npm run build && arianet baas sites deploy ./dist --site shop
  arianet baas sites deploy 12 ./out --site docs --create
  arianet baas sites deploy ./dist --site shop --no-promote   # ready, not live
  next build && arianet baas sites deploy . --site shop       # runtime node: the Next.js standalone server
  arianet baas sites deploy . --site api --server node --entry server.mjs
  arianet baas sites deploy ./public --site app --server-bundle server.tar.gz --entry index.mjs`,
		Args: projectArgsRange(1, 1),
		RunE: func(cmd *cobra.Command, args []string) error {
			args, err := withProject(args, 1, 1)
			if err != nil {
				return err
			}
			id, dir := args[0], args[1]
			name, err := checkSiteName(site)
			if err != nil {
				return err
			}
			srv, err := planSiteServer(dir, server, entry, bundle)
			if err != nil {
				return err
			}
			var pk *sitePack
			if srv != nil && srv.layout != nil {
				pk, err = scanSiteSources(dir, srv.layout.Static)
			} else {
				pk, err = scanSite(dir)
			}
			if err != nil {
				return err
			}
			pk.AllowEmpty = srv != nil
			for _, s := range pk.Skipped {
				fmt.Fprintf(os.Stderr, "Warning: skipped %s (not a regular file; symbolic links are not deployed)\n", printer.CleanLine(s))
			}
			if err := pk.check(0, 0); err != nil {
				return err
			}

			// The server bundle is packed and checked before any request.
			var bundleFile *os.File
			var bundleInfo *sitebundle.Info
			if srv != nil {
				if srv.layout != nil {
					for _, n := range srv.layout.Notes {
						fmt.Fprintf(os.Stderr, "Note: %s\n", n)
					}
					tmp, err := os.CreateTemp("", "arianet-server-*.tar.gz")
					if err != nil {
						return err
					}
					defer func() { _ = os.Remove(tmp.Name()) }()
					defer func() { _ = tmp.Close() }()
					if bundleInfo, err = sitebundle.WriteBundle(tmp, srv.layout); err != nil {
						return err
					}
					for _, s := range bundleInfo.Skipped {
						fmt.Fprintf(os.Stderr, "Warning: skipped %s in the server bundle (not a file, directory or link)\n", printer.CleanLine(s))
					}
					bundleFile = tmp
				} else {
					if bundleInfo, err = sitebundle.CheckFile(srv.file, srv.entry); err != nil {
						return err
					}
					if bundleFile, err = os.Open(srv.file); err != nil {
						return err
					}
					defer func() { _ = bundleFile.Close() }()
				}
			}

			cc := p.client()
			if cc == nil {
				return nil
			}
			var list sitesAnswer
			if err := cc.Get(sitesPath(id), nil, &list); err != nil {
				handleAPIError(err)
				return nil
			}
			if list.Enabled != nil && !*list.Enabled {
				return fmt.Errorf("sites are not available in this region yet")
			}
			if srv != nil && list.Servers != nil {
				if !list.Servers.Enabled {
					return fmt.Errorf("site servers (server-side rendering) are not available in this region: deploy a static build instead")
				}
				if list.Servers.MaxServerSites == 0 {
					return fmt.Errorf("the project's plan does not include site servers (server-side rendering): deploy a static build, or move the project to a plan with site servers")
				}
			}
			var target *siteInfo
			for i := range list.Data {
				if list.Data[i].Name == name {
					target = &list.Data[i]
				}
			}
			if err := pk.check(list.Limits.DeploymentBytes, list.Limits.DeploymentFiles); err != nil {
				return err
			}
			if bundleInfo != nil && list.Limits.DeploymentBytes > 0 && bundleInfo.Bytes > list.Limits.DeploymentBytes {
				return fmt.Errorf("the server bundle is %s packed; the plan allows %s a deployment", siteBytes(bundleInfo.Bytes), siteBytes(list.Limits.DeploymentBytes))
			}
			if target == nil {
				if !create {
					return fmt.Errorf("project #%s has no site %q: add --create, or run arianet baas sites create --name %s", id, name, name)
				}
				body := map[string]any{"name": name}
				if srv != nil {
					body["runtime"] = "node"
				}
				var created struct {
					Data siteInfo `json:"data"`
				}
				if err := cc.Post(sitesPath(id), body, &created); err != nil {
					handleAPIError(err)
					return nil
				}
				target = &created.Data
				if srv != nil {
					target.Runtime = "node"
				}
				fmt.Fprintf(os.Stderr, "Created site %s\n", printer.CleanLine(name))
			}
			runtime := target.Runtime
			if runtime == "" {
				runtime = "static"
			}
			if srv != nil && runtime != "node" {
				return fmt.Errorf("site %s serves static files (runtime %s), but this deploy carries a server (%s).\n"+
					"Make it a server site first: arianet baas sites update %s %s --runtime node\n"+
					"or deploy its static output with --server none", name, runtime, srv.describe(), id, name)
			}
			if srv == nil && runtime == "node" {
				return fmt.Errorf("site %s runs a server (runtime node), but %s holds no server build.\n"+
					"Build the app and pass its directory (Next.js: output: \"standalone\"), name the server with --server <preset> or --entry <file>,\n"+
					"or switch the site to static files: arianet baas sites update %s %s --runtime static", name, dir, id, name)
			}

			var opened struct {
				Data struct {
					Deployment deploymentInfo `json:"deployment"`
					Upload     struct {
						siteUpload
						Server *siteUpload `json:"server"`
					} `json:"upload"`
				} `json:"data"`
			}
			openBody := map[string]any{"source": "cli"}
			if srv != nil {
				openBody["server"] = true
			}
			if err := cc.Post(sitePath(id, name)+"/deployments", openBody, &opened); err != nil {
				handleAPIError(err)
				return nil
			}
			dep, up := opened.Data.Deployment, opened.Data.Upload
			depPath := sitePath(id, name) + "/deployments/" + strconv.FormatInt(dep.ID, 10)
			if err := pk.check(up.MaxBytes, up.MaxFiles); err != nil {
				deleteQuietly(cc, depPath)
				return err
			}

			if srv != nil {
				if up.Server == nil || up.Server.URL == "" {
					deleteQuietly(cc, depPath)
					return fmt.Errorf("the API answered no server upload URL: site servers are not available for this deployment")
				}
				if up.Server.MaxBytes > 0 && bundleInfo.Bytes > up.Server.MaxBytes {
					deleteQuietly(cc, depPath)
					return fmt.Errorf("the server bundle is %s packed; the plan allows %s", siteBytes(bundleInfo.Bytes), siteBytes(up.Server.MaxBytes))
				}
				serverURL, err := serverUploadURL(up.Server.URL, srv.entry, bundleInfo.SHA256)
				if err != nil {
					deleteQuietly(cc, depPath)
					return err
				}
				fmt.Fprintf(os.Stderr, "Uploading the server bundle (%s, %s packed, %d entries) to deployment #%d\n",
					printer.CleanLine(srv.describe()), siteBytes(bundleInfo.Bytes), bundleInfo.Entries, dep.ID)
				var stored json.RawMessage
				if err := up.Server.send(cc, serverURL, bundleFile, bundleInfo.Bytes, &stored); err != nil {
					deleteQuietly(cc, depPath)
					handleAPIError(err)
					return nil
				}
			}

			tmp, err := os.CreateTemp("", "arianet-site-*.tar.gz")
			if err != nil {
				deleteQuietly(cc, depPath)
				return err
			}
			defer func() { _ = os.Remove(tmp.Name()) }()
			defer func() { _ = tmp.Close() }()
			if err := writeSiteArchive(tmp, pk); err != nil {
				deleteQuietly(cc, depPath)
				return err
			}
			size, err := tmp.Seek(0, io.SeekCurrent)
			if err != nil {
				deleteQuietly(cc, depPath)
				return err
			}
			if up.MaxBytes > 0 && size > up.MaxBytes {
				deleteQuietly(cc, depPath)
				return fmt.Errorf("the archive is %s; the plan allows %s a deployment", siteBytes(size), siteBytes(up.MaxBytes))
			}

			fmt.Fprintf(os.Stderr, "Deploying %d files (%s, %s packed) to %s as deployment #%d\n",
				len(pk.Files), siteBytes(pk.Bytes), siteBytes(size), printer.CleanLine(name), dep.ID)
			var uploaded json.RawMessage
			if err := up.siteUpload.send(cc, up.URL, tmp, size, &uploaded); err != nil {
				deleteQuietly(cc, depPath)
				handleAPIError(err)
				return nil
			}

			var raw json.RawMessage
			if err := cc.Post(depPath+"/finalize", map[string]any{"promote": !noPromote}, &raw); err != nil {
				handleAPIError(err)
				return nil
			}
			if jsonMode() {
				printRawJSON(raw)
				return nil
			}
			kind := ""
			if srv != nil {
				kind = " (server: " + srv.describe() + ")"
			}
			if noPromote {
				printer.Success(fmt.Sprintf("Deployment #%d of %s is ready (not live)%s.", dep.ID, name, kind))
				printer.Info(fmt.Sprintf("Make it live: arianet baas sites rollback %s --site %s %d", id, name, dep.ID))
				return nil
			}
			printer.Success(fmt.Sprintf("Deployment #%d of %s is live%s.", dep.ID, name, kind))
			if target.URL != "" {
				fmt.Println(printer.CleanLine(target.URL))
			}
			return nil
		},
	}
	cmd.Flags().StringVar(&site, "site", "", "the site to deploy to (required)")
	cmd.Flags().BoolVar(&noPromote, "no-promote", false, "make the deployment ready without making it live")
	cmd.Flags().BoolVar(&create, "create", false, "create the site first when the project has none of that name (runtime node when the deploy carries a server)")
	cmd.Flags().StringVar(&server, "server", "", "the server bundle: auto (detect the build), none (static files only), next-server, nuxt-server, sveltekit-node, astro-node or node (default: auto when <dir> holds a server build)")
	cmd.Flags().StringVar(&entry, "entry", "", "the server's start file, relative to the bundle (required with --server node and --server-bundle)")
	cmd.Flags().StringVar(&bundle, "server-bundle", "", "deploy this prebuilt server.tar.gz (with --entry); <dir> holds the static files")
	return cmd
}

// resolveSite is --site, or the project's only site when it is left out.
func resolveSite(cc *api.CloudClient, id, site string) (string, error) {
	if strings.TrimSpace(site) != "" {
		return checkSiteName(site)
	}
	var list sitesAnswer
	if err := cc.Get(sitesPath(id), nil, &list); err != nil {
		return "", err
	}
	if len(list.Data) == 1 {
		return list.Data[0].Name, nil
	}
	names := make([]string, 0, len(list.Data))
	for _, s := range list.Data {
		names = append(names, s.Name)
	}
	if len(names) == 0 {
		return "", fmt.Errorf("project #%s has no site yet", id)
	}
	return "", fmt.Errorf("--site is required: the project has %s", strings.Join(names, ", "))
}

func deploymentID(arg string) (string, error) {
	arg = strings.TrimSpace(arg)
	if !digitsOnly.MatchString(arg) {
		return "", fmt.Errorf("invalid deployment ID %q: expected a number (arianet baas sites deployments)", arg)
	}
	return arg, nil
}

func (p *product) baasSiteDeploymentsCmd() *cobra.Command {
	var site string
	cmd := &cobra.Command{
		Use:     "deployments [project-id] [--site <name>]",
		Aliases: []string{"deployment", "deploys"},
		Short:   "List a site's deployments, newest first (get and delete are subcommands)",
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
			name, err := resolveSite(cc, args[0], site)
			if err != nil {
				return siteErr(err)
			}
			var raw json.RawMessage
			if err := cc.Get(sitePath(args[0], name)+"/deployments", nil, &raw); err != nil {
				handleAPIError(err)
				return nil
			}
			printAnswer(raw, baasDeploymentCols)
			return nil
		},
	}
	cmd.PersistentFlags().StringVar(&site, "site", "", "the site (default: the project's only site)")

	one := func(use string, aliases []string, short, example, method, confirmText, done string) *cobra.Command {
		var yes bool
		c := &cobra.Command{
			Use:     use,
			Aliases: aliases,
			Short:   short,
			Example: example,
			Args:    projectArgsRange(1, 1),
			RunE: func(cmd *cobra.Command, args []string) error {
				args, err := withProject(args, 1, 1)
				if err != nil {
					return err
				}
				dep, err := deploymentID(args[1])
				if err != nil {
					return err
				}
				cc := p.client()
				if cc == nil {
					return nil
				}
				name, err := resolveSite(cc, args[0], site)
				if err != nil {
					return siteErr(err)
				}
				if confirmText != "" && !yes && !confirm(fmt.Sprintf(confirmText, dep, name)) {
					printer.Info("Cancelled.")
					return nil
				}
				path := sitePath(args[0], name) + "/deployments/" + dep
				var raw json.RawMessage
				if method == http.MethodGet {
					err = cc.Get(path, nil, &raw)
				} else {
					err = cc.Delete(path, nil, nil, &raw)
				}
				if err != nil {
					handleAPIError(err)
					return nil
				}
				if method == http.MethodGet {
					printAnswer(raw, baasDeploymentDetailCols)
					return nil
				}
				p.reportChange(cc, raw, fmt.Sprintf(done, dep, name), waitFlags{})
				return nil
			},
		}
		if confirmText != "" {
			c.Flags().BoolVarP(&yes, "yes", "y", false, "skip the confirmation prompt")
		}
		return c
	}
	cmd.AddCommand(
		one("get [project-id] <deployment-id>", []string{"show"}, "Show one deployment",
			"  arianet baas sites deployments get 12 7 --site shop", http.MethodGet, "", ""),
		one("delete [project-id] <deployment-id>", []string{"rm"}, "Delete a deployment and its files (not the live one)",
			"  arianet baas sites deployments delete 12 5 --site shop --yes", http.MethodDelete,
			"Delete deployment #%s of site %s with its files?", "Deployment #%s of %s deleted."),
	)
	return cmd
}

// siteErr passes an API error to handleAPIError (which exits) and returns
// any other.
func siteErr(err error) error {
	var apiErr *api.APIError
	if errors.As(err, &apiErr) {
		handleAPIError(err)
		return nil
	}
	return err
}

// previousReady is the newest ready deployment older than the live one
// (deployments newest first); "" when there is none.
func previousReady(deps []deploymentInfo) string {
	seenLive := false
	for _, d := range deps {
		if d.Live {
			seenLive = true
			continue
		}
		if seenLive && d.Status == "ready" {
			return strconv.FormatInt(d.ID, 10)
		}
	}
	return ""
}

func (p *product) baasSiteRollbackCmd() *cobra.Command {
	var site string
	cmd := &cobra.Command{
		Use:     "rollback [project-id] [deployment-id] --site <name>",
		Aliases: []string{"promote"},
		Short:   "Make an earlier deployment live (default: the one before the live one)",
		Example: `  arianet baas sites rollback --site shop          # the previous ready deployment
  arianet baas sites rollback 12 41 --site shop    # a given one (also: promote)

In a linked directory (arianet baas link) a single number is the deployment ID.`,
		Args: projectArgsRange(0, 1),
		RunE: func(cmd *cobra.Command, args []string) error {
			if len(args) == 1 {
				// One number in a linked directory is the deployment ID.
				if l, err := readBaaSLink(); err == nil && l != nil {
					args = append([]string{""}, args...)
					if args[0], err = linkedProjectID(); err != nil {
						return err
					}
				}
			}
			args, err := withProject(args, 0, 1)
			if err != nil {
				return err
			}
			id := args[0]
			name, err := checkSiteName(site)
			if err != nil {
				return err
			}
			var dep string
			if len(args) == 2 {
				if dep, err = deploymentID(args[1]); err != nil {
					return err
				}
			}
			cc := p.client()
			if cc == nil {
				return nil
			}
			if dep == "" {
				var got struct {
					Data struct {
						LiveDeployment *deploymentInfo  `json:"live_deployment"`
						Deployments    []deploymentInfo `json:"deployments"`
					} `json:"data"`
				}
				if err := cc.Get(sitePath(id, name), nil, &got); err != nil {
					handleAPIError(err)
					return nil
				}
				if got.Data.LiveDeployment == nil {
					return fmt.Errorf("site %s has no live deployment: name the one to make live", name)
				}
				if dep = previousReady(got.Data.Deployments); dep == "" {
					return fmt.Errorf("site %s has no ready deployment older than the live one (#%d)", name, got.Data.LiveDeployment.ID)
				}
			}
			var raw json.RawMessage
			if err := cc.Post(sitePath(id, name)+"/deployments/"+dep+"/promote", nil, &raw); err != nil {
				handleAPIError(err)
				return nil
			}
			if jsonMode() {
				printRawJSON(raw)
				return nil
			}
			printer.Success(fmt.Sprintf("Deployment #%s of %s is live.", dep, name))
			if obj, err := decodeObject(raw); err == nil {
				if d, ok := obj["data"].(map[string]any); ok && str(d["url"]) != "" {
					fmt.Println(printer.CleanLine(str(d["url"])))
				}
			}
			return nil
		},
	}
	cmd.Flags().StringVar(&site, "site", "", "the site (required)")
	return cmd
}

func (p *product) baasSiteDomainAddCmd() *cobra.Command {
	var site string
	cmd := &cobra.Command{
		Use:     "add [project-id] <hostname> --site <name>",
		Short:   "Serve a site at your own hostname; prints the CNAME and TXT records to create",
		Example: "  arianet baas sites domains add www.example.com --site shop",
		Args:    projectArgsRange(1, 1),
		RunE: func(cmd *cobra.Command, args []string) error {
			args, err := withProject(args, 1, 1)
			if err != nil {
				return err
			}
			name, err := checkSiteName(site)
			if err != nil {
				return err
			}
			cc := p.client()
			if cc == nil {
				return nil
			}
			var raw json.RawMessage
			body := map[string]string{"hostname": strings.TrimSpace(args[1]), "site": name}
			if err := cc.Post("/projects/"+args[0]+"/domains", body, &raw); err != nil {
				handleAPIError(err)
				return nil
			}
			obj, derr := decodeObject(raw)
			d, _ := obj["data"].(map[string]any)
			if jsonMode() || derr != nil || d == nil {
				printRawJSON(raw)
				return nil
			}
			printer.Success(fmt.Sprintf("Added %s for site %s (%s). Create these records, then run arianet baas domains check.",
				str(d["hostname"]), name, str(d["state"])))
			printFields(printer.New(cfg.Output), d, baasDomainCols)
			printDomainRecords(d)
			return nil
		},
	}
	cmd.Flags().StringVar(&site, "site", "", "the site the hostname serves (required)")
	return cmd
}
