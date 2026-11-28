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
	"github.com/ariaservice/arianet-cli/internal/update"
	"github.com/spf13/cobra"
)

// sites: static and single-page sites of a project (arianet-infra-tasks
// #1373), served at https://<site>.<sites domain> and at custom domains.
// deploy packs a directory (a build output) into a tar.gz, opens a
// deployment, sends the archive straight to its upload URL and finalizes it.

var baasSiteCols = cols("Name", "name", "URL", "url", "Live", "live_deployment.id", "SPA fallback", "spa_fallback",
	"Clean URLs", "clean_urls", "Updated", "updated_at")

var baasDeploymentCols = cols("ID", "id", "Status", "status", "Live", "live", "Source", "source", "Files", "file_count",
	"Bytes", "bytes", "Created", "created_at", "Ready", "ready_at", "Error", "error")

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
	root, err := filepath.EvalSymlinks(dir)
	if err != nil {
		return nil, err
	}
	if st, err := os.Stat(root); err != nil {
		return nil, err
	} else if !st.IsDir() {
		return nil, fmt.Errorf("%s is not a directory", dir)
	}
	rules, err := readSiteIgnore(root)
	if err != nil {
		return nil, err
	}
	pk := &sitePack{}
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
	sort.Slice(pk.Files, func(i, j int) bool { return pk.Files[i].Path < pk.Files[j].Path })
	return pk, nil
}

// check refuses a pack past the plan's files or bytes (0: not checked).
func (pk *sitePack) check(maxBytes, maxFiles int64) error {
	if len(pk.Files) == 0 {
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
}

func renderSite(p *printer.Printer, obj map[string]any) {
	data, _ := obj["data"].(map[string]any)
	if data == nil {
		data = obj
	}
	printFields(p, data, cols("Name", "name", "URL", "url", "Hostname", "hostname", "Live deployment", "live_deployment.id",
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
		example: "  arianet baas sites create 12 --name shop --spa-fallback",
		body: append([]bodyFlag{{"name", "name", "string", "site name: 3-40 lowercase letters, digits or -, unique in the region", true}},
			siteSettingFlags...)})
	update := p.command(endpoint{use: "update <project-id> <site>", short: "Rename a site or change its settings", method: http.MethodPatch,
		path: "/projects/{0}/sites/{1}", nargs: 2, done: "Site {1} updated.", prepare: siteRules,
		example: "  arianet baas sites update 12 shop --clean-urls --header '/assets/* Cache-Control: public, max-age=600'\n" +
			"  arianet baas sites update 12 shop --name store",
		body: append(append([]bodyFlag{{"name", "name", "string", "new name (the hostname moves at once; custom domains keep serving it)", false}},
			siteSettingFlags...),
			bodyFlag{"clear-headers", "clear_headers", "bool", "remove every header rule", false},
			bodyFlag{"clear-redirects", "clear_redirects", "bool", "remove every redirect rule", false})})

	cmd := subgroup("sites", "Host static and single-page sites: deploy a build directory, roll back, custom domains", []string{"site"},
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
/path from the directory's root) are left out, as are .git and .DS_Store.`
	return cmd
}

// sitesAnswer is GET /sites.
type sitesAnswer struct {
	Data   []siteInfo `json:"data"`
	Limits struct {
		DeploymentBytes int64 `json:"deployment_bytes"`
		DeploymentFiles int64 `json:"deployment_files"`
	} `json:"limits"`
	Enabled *bool `json:"enabled"`
}

type siteInfo struct {
	Name           string          `json:"name"`
	URL            string          `json:"url"`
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

func (p *product) baasSiteDeployCmd() *cobra.Command {
	var site string
	var noPromote, create bool
	cmd := &cobra.Command{
		Use:   "deploy [project-id] <dir> --site <name>",
		Short: "Upload a directory as a new deployment of a site and make it live",
		Example: `  npm run build && arianet baas sites deploy ./dist --site shop
  arianet baas sites deploy 12 ./out --site docs --create
  arianet baas sites deploy ./dist --site shop --no-promote   # ready, not live`,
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
			pk, err := scanSite(dir)
			if err != nil {
				return err
			}
			for _, s := range pk.Skipped {
				fmt.Fprintf(os.Stderr, "Warning: skipped %s (not a regular file; symbolic links are not deployed)\n", printer.CleanLine(s))
			}
			if err := pk.check(0, 0); err != nil {
				return err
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
			var target *siteInfo
			for i := range list.Data {
				if list.Data[i].Name == name {
					target = &list.Data[i]
				}
			}
			if err := pk.check(list.Limits.DeploymentBytes, list.Limits.DeploymentFiles); err != nil {
				return err
			}
			if target == nil {
				if !create {
					return fmt.Errorf("project #%s has no site %q: add --create, or run arianet baas sites create --name %s", id, name, name)
				}
				var created struct {
					Data siteInfo `json:"data"`
				}
				if err := cc.Post(sitesPath(id), map[string]any{"name": name}, &created); err != nil {
					handleAPIError(err)
					return nil
				}
				target = &created.Data
				fmt.Fprintf(os.Stderr, "Created site %s\n", printer.CleanLine(name))
			}

			var opened struct {
				Data struct {
					Deployment deploymentInfo `json:"deployment"`
					Upload     struct {
						URL      string            `json:"url"`
						Method   string            `json:"method"`
						Headers  map[string]string `json:"headers"`
						MaxBytes int64             `json:"max_bytes"`
						MaxFiles int64             `json:"max_files"`
					} `json:"upload"`
				} `json:"data"`
			}
			if err := cc.Post(sitePath(id, name)+"/deployments", map[string]any{"source": "cli"}, &opened); err != nil {
				handleAPIError(err)
				return nil
			}
			dep, up := opened.Data.Deployment, opened.Data.Upload
			depPath := sitePath(id, name) + "/deployments/" + strconv.FormatInt(dep.ID, 10)
			if err := pk.check(up.MaxBytes, up.MaxFiles); err != nil {
				deleteQuietly(cc, depPath)
				return err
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
			if err == nil {
				_, err = tmp.Seek(0, io.SeekStart)
			}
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
			var body io.Reader = tmp
			tty := update.IsTerminal(os.Stderr)
			if tty {
				body = &progressReader{r: tmp, total: size}
			}
			method := up.Method
			if method == "" {
				method = http.MethodPut
			}
			headers := up.Headers
			if headers == nil {
				headers = map[string]string{"Content-Type": "application/gzip"}
			}
			var uploaded json.RawMessage
			err = cc.UploadTo(method, up.URL, headers, body, size, &uploaded)
			if tty {
				fmt.Fprintln(os.Stderr)
			}
			if err != nil {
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
			if noPromote {
				printer.Success(fmt.Sprintf("Deployment #%d of %s is ready (not live).", dep.ID, name))
				printer.Info(fmt.Sprintf("Make it live: arianet baas sites rollback %s --site %s %d", id, name, dep.ID))
				return nil
			}
			printer.Success(fmt.Sprintf("Deployment #%d of %s is live.", dep.ID, name))
			if target.URL != "" {
				fmt.Println(printer.CleanLine(target.URL))
			}
			return nil
		},
	}
	cmd.Flags().StringVar(&site, "site", "", "the site to deploy to (required)")
	cmd.Flags().BoolVar(&noPromote, "no-promote", false, "make the deployment ready without making it live")
	cmd.Flags().BoolVar(&create, "create", false, "create the site first when the project has none of that name")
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
					printAnswer(raw, baasDeploymentCols)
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
