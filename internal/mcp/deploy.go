package mcp

import (
	"archive/tar"
	"bytes"
	"compress/gzip"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"time"

	"github.com/ariaservice/arianet-cli/internal/api"
	"github.com/ariaservice/arianet-cli/internal/mcp/analyze"
	"github.com/ariaservice/arianet-cli/internal/sitebundle"
	"github.com/ariaservice/arianet-cli/pkg/mcp/catalog"
)

// projectReadyTimeout bounds the wait for a new BaaS project.
var projectReadyTimeout = 5 * time.Minute

// pollEvery is the pause between status reads.
var pollEvery = 3 * time.Second

// errWaiting stops deploy at a step the user must act on first (a build).
var errWaiting = errors.New("waiting")

func (s *Server) runDeploy(ctx context.Context, args map[string]any) *ToolResult {
	id, _ := args["plan_id"].(string)
	p := s.plans.get(id)
	if p == nil {
		return errorResult("Unknown plan_id " + id + ": plans live only in this MCP session. Call plan again (resources already in " + ManifestFile + " are reused).")
	}
	p.mu.Lock()
	defer p.mu.Unlock()

	m, err := ReadManifest(p.Root)
	if err != nil {
		return errorResult(err.Error())
	}
	if m == nil {
		m = &Manifest{Name: p.Name}
	}
	tok, _ := args[catalog.ArgConfirmToken].(string)
	var log []string
	for i := range p.Steps {
		st := &p.Steps[i]
		if st.Status == "done" || st.Status == "manual" {
			continue
		}
		if st.Status == "failed" && st.Error != "" && st.Kind == stepServer && st.Params == nil {
			// Could not even be planned.
			continue
		}
		if err := s.precheck(p, st, m); errors.Is(err, errWaiting) {
			st.Status = "waiting"
			return s.deployReport(p, log, nil)
		}
		if needsApproval(st) && !s.exists(st, m) {
			c := confirmation{Tool: "deploy", Class: st.Class, Action: "deploy step " + strconv.Itoa(i+1) + " of " + strconv.Itoa(len(p.Steps)) + ": " + st.Title}
			if st.Class == catalog.ClassBillable {
				c.Price = st.PriceNote
			}
			if detail := s.stepDetail(p, st, m); detail != "" {
				c.Action += "\n" + detail
			}
			cargs := map[string]any{"plan_id": p.ID, "step": st.ID}
			if tok != "" {
				cargs[catalog.ArgConfirmToken] = tok
				tok = "" // one token approves one step
			}
			ok, key, res := s.approve(ctx, c, cargs)
			if !ok {
				return s.deployReport(p, log, res)
			}
			st.Params = withKey(st.Params, key)
		}
		err := s.runStep(ctx, p, st, m)
		if errors.Is(err, errWaiting) {
			st.Status = "waiting"
			return s.deployReport(p, log, nil)
		}
		if err != nil {
			st.Status, st.Error = "failed", err.Error()
			_ = WriteManifest(p.Root, m)
			return s.deployReport(p, log, errorResult("Step "+st.ID+" failed: "+err.Error()+"\nEarlier steps stay as they are; fix the cause and call deploy again to continue from this step."))
		}
		st.Status, st.Error = "done", ""
		log = append(log, "done: "+st.Title)
		if err := WriteManifest(p.Root, m); err != nil {
			return s.deployReport(p, log, errorResult("Could not write "+ManifestFile+": "+err.Error()))
		}
	}
	return s.deployReport(p, log, nil)
}

// precheck stops at a step the user must prepare first, before asking
// them to approve it.
func (s *Server) precheck(p *Plan, st *Step, m *Manifest) error {
	if st.Kind != stepSiteDeploy {
		return nil
	}
	out := filepath.Join(p.Root, filepath.FromSlash(strOr(st.Params["output"])))
	preset := strOr(st.Params["server_preset"])
	var next string
	if preset != "" {
		// A site server: its build output must be there (Next.js standalone, ...).
		_, err := sitebundle.For(preset, out, "")
		if err == nil {
			return nil
		}
		next = "build the app so its server build exists (" + err.Error() + "), then call deploy again"
	} else {
		if fi, err := os.Stat(filepath.Join(out, "index.html")); err == nil && !fi.IsDir() {
			return nil
		}
		next = "build the frontend so " + out + "/index.html exists, then call deploy again"
	}
	if st.Result == nil {
		st.Result = map[string]any{}
	}
	if build := strOr(st.Params["build"]); build != "" {
		next = fmt.Sprintf("run `%s` in %s (it reads the BaaS config just written), then call deploy again", build, filepath.Join(p.Root, filepath.FromSlash(st.Component)))
		if preset == "next-server" {
			next += ` (set output: "standalone" in next.config first)`
		}
	}
	st.Result["next"] = next
	return errWaiting
}

// exists reports whether the resource a step creates is in the manifest
// already: the step then only finishes (waits for it), nothing is ordered.
func (s *Server) exists(st *Step, m *Manifest) bool {
	switch st.Kind {
	case stepBaaSProject:
		return m.BaaS != nil && m.BaaS.ProjectID > 0
	case stepSite:
		return m.site(strOr(st.Params["name"])) != nil
	case stepServer:
		return m.server(strOr(st.Params["name"])) != nil
	}
	return false
}

func needsApproval(st *Step) bool {
	switch st.Kind {
	case stepAppConfig, stepManifest:
		// Local files the approved plan named; no secret is written.
		return false
	}
	return st.Class != catalog.ClassRead
}

func withKey(params map[string]any, key string) map[string]any {
	if params == nil {
		params = map[string]any{}
	}
	params["idempotency_key"] = key
	return params
}

func (s *Server) stepDetail(p *Plan, st *Step, m *Manifest) string {
	switch st.Kind {
	case stepServer:
		body, _ := st.Params["body"].(map[string]any)
		shown, _ := redact(body)
		b, _ := json.MarshalIndent(shown, "", "  ")
		prefix := s.product(st.Product).Prefix
		return "POST " + strings.TrimRight(s.caller.BaseURL(), "/") + prefix + "/servers\nBody:\n" + string(b)
	case stepMigrations:
		files, _ := migrationFiles(filepath.Join(p.Root, filepath.FromSlash(strOr(st.Params["dir"]))))
		var names []string
		for _, f := range files {
			names = append(names, f.name)
		}
		return "Migrations: " + strings.Join(names, ", ")
	case stepBaaSProject:
		return fmt.Sprintf("POST %s/baas/v1/projects {\"name\": %q, \"plan\": %q}", strings.TrimRight(s.caller.BaseURL(), "/"), strOr(st.Params["name"]), strOr(st.Params["plan"]))
	}
	return ""
}

func (s *Server) deployReport(p *Plan, log []string, pending *ToolResult) *ToolResult {
	var b strings.Builder
	if len(log) > 0 {
		b.WriteString(strings.Join(log, "\n") + "\n\n")
	}
	remaining := 0
	for i, st := range p.Steps {
		mark := map[string]string{"done": "[x]", "manual": "[manual]", "failed": "[failed]", "waiting": "[waiting]"}[st.Status]
		if mark == "" {
			mark = "[ ]"
			remaining++
		}
		fmt.Fprintf(&b, "%d. %s %s", i+1, mark, st.Title)
		if st.Error != "" {
			b.WriteString(" (" + st.Error + ")")
		}
		if url := strOr(st.Result["url"]); url != "" {
			b.WriteString(" -> " + url)
		}
		b.WriteString("\n")
		if st.Status == "waiting" {
			remaining++
			fmt.Fprintf(&b, "   Next: %s\n", strOr(st.Result["next"]))
		}
	}
	if pending != nil {
		text := ""
		if len(pending.Content) > 0 {
			text, _ = pending.Content[0]["text"].(string)
		}
		out := textResult(text + "\n\nDeploy progress:\n" + b.String())
		out.IsError, out.StructuredContent = pending.IsError, pending.StructuredContent
		return out
	}
	failed := 0
	for _, st := range p.Steps {
		if st.Status == "failed" {
			failed++
		}
	}
	if remaining == 0 && failed > 0 {
		fmt.Fprintf(&b, "\nDeploy stopped with %d failed step(s) above; the rest is in %s. Fix the cause and call plan and deploy again.", failed, ManifestFile)
	} else if remaining == 0 {
		b.WriteString("\nDeploy finished. " + ManifestFile + " in " + p.Root + " describes the app's infrastructure; commit it. Use status, logs and rollback next.")
	} else {
		b.WriteString("\nCall deploy again with plan_id " + p.ID + " to continue.")
	}
	return textResult(b.String())
}

// runStep performs one approved step.
func (s *Server) runStep(ctx context.Context, p *Plan, st *Step, m *Manifest) error {
	if st.Result == nil {
		st.Result = map[string]any{}
	}
	switch st.Kind {
	case stepBaaSProject:
		return s.stepProject(ctx, p, st, m)
	case stepAppConfig:
		return s.stepAppConfig(ctx, p, st, m)
	case stepSite:
		return s.stepSite(ctx, p, st, m)
	case stepSiteDeploy:
		return s.stepSiteDeploy(ctx, p, st, m)
	case stepMigrations:
		return s.stepMigrations(ctx, p, st, m)
	case stepServer:
		return s.stepServer(ctx, p, st, m)
	case stepManifest:
		return nil // written after every step
	}
	return nil
}

func (s *Server) projectID(m *Manifest) (string, error) {
	if m.BaaS == nil || m.BaaS.ProjectID == 0 {
		return "", errors.New("the BaaS project does not exist yet (its step comes first)")
	}
	return strconv.FormatInt(m.BaaS.ProjectID, 10), nil
}

func (s *Server) call(ctx context.Context, product, region, method, path string, body any, key string) (any, error) {
	prod := s.product(product)
	req := api.RawRequest{Method: method, Path: path, Agent: "mcp", Headers: map[string]string{}}
	if key != "" {
		req.Headers["Idempotency-Key"] = key
	}
	if body != nil {
		b, err := json.Marshal(body)
		if err != nil {
			return nil, err
		}
		req.Body, req.BodySize, req.ContentType = bytes.NewReader(b), int64(len(b)), "application/json"
	}
	resp, err := s.caller.Call(ctx, prod, region, req)
	if err != nil {
		var apiErr *api.APIError
		if errors.As(err, &apiErr) {
			return nil, fmt.Errorf("HTTP %d %s: %s", apiErr.Status, apiErr.Code, apiErr.Message)
		}
		return nil, err
	}
	v, _ := decodeJSON(resp.Body)
	return v, nil
}

func (s *Server) stepProject(ctx context.Context, p *Plan, st *Step, m *Manifest) error {
	if m.BaaS == nil || m.BaaS.ProjectID == 0 {
		key := strOr(st.Params["idempotency_key"])
		v, err := s.call(ctx, "baas", p.Region, "POST", "/projects", map[string]any{"name": st.Params["name"], "plan": st.Params["plan"]}, key)
		if err != nil {
			return err
		}
		idf, ok := num(get(v, "data.id"))
		if !ok {
			return errors.New("the API answered without the project's id")
		}
		m.BaaS = &ManifestBaaS{ProjectID: int64(idf), Ref: str(get(v, "data.ref")), Region: firstNonEmptyStr(p.Region, str(get(v, "data.region"))), Plan: strOr(st.Params["plan"])}
		// Recorded before waiting: a slow provisioning never orders a second project.
		_ = WriteManifest(p.Root, m)
	}
	idf := float64(m.BaaS.ProjectID)
	id := strconv.FormatInt(m.BaaS.ProjectID, 10)
	deadline := time.Now().Add(projectReadyTimeout)
	for {
		pv, err := s.call(ctx, "baas", p.Region, "GET", "/projects/"+id, nil, "")
		if err == nil {
			state := str(get(pv, "data.state"))
			m.BaaS.Endpoint = str(get(pv, "data.endpoint"))
			if state == "active" {
				st.Result["project_id"], st.Result["endpoint"] = int64(idf), m.BaaS.Endpoint
				return nil
			}
			if state == "suspended" || state == "deleting" {
				return fmt.Errorf("the project is %s", state)
			}
		}
		if time.Now().After(deadline) {
			st.Result["next"] = "the project is still provisioning; call deploy again in a minute"
			return errWaiting
		}
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-time.After(pollEvery):
		}
	}
}

func (s *Server) stepAppConfig(ctx context.Context, p *Plan, st *Step, m *Manifest) error {
	id, err := s.projectID(m)
	if err != nil {
		return err
	}
	comp, ok := st.Params["component"].(analyze.Component)
	if !ok {
		return errors.New("the step lost its component; call plan again")
	}
	if m.BaaS.Endpoint == "" {
		pv, err := s.call(ctx, "baas", m.BaaS.Region, "GET", "/projects/"+id, nil, "")
		if err != nil {
			return err
		}
		m.BaaS.Endpoint = str(get(pv, "data.endpoint"))
	}
	// The anon key is public by design; the service key is never fetched.
	kv, err := s.call(ctx, "baas", m.BaaS.Region, "POST", "/projects/"+id+"/keys/anon/reveal", nil, "")
	if err != nil {
		return fmt.Errorf("reading the anon key (needs the scope baas:keys:manage): %w", err)
	}
	if kind := str(get(kv, "data.kind")); kind != "" && kind != "anon" {
		return fmt.Errorf("the API answered a %s key, not the anon key; nothing was written", kind)
	}
	anon := str(get(kv, "data.key"))
	if anon == "" {
		return errors.New("the API answered without the anon key")
	}
	file, names, err := writeAppConfig(p.Root, comp, appConfig{Endpoint: m.BaaS.Endpoint, AnonKey: anon})
	if err != nil {
		return err
	}
	st.Result["file"], st.Result["variables"] = file, names
	if site := m.siteByDir(comp.Path); site != nil {
		site.EnvFile = file
	}
	return nil
}

func (m *Manifest) siteByDir(dir string) *ManifestSite {
	if m.BaaS == nil {
		return nil
	}
	for i := range m.BaaS.Sites {
		if m.BaaS.Sites[i].Dir == dir {
			return &m.BaaS.Sites[i]
		}
	}
	return nil
}

func (s *Server) stepSite(ctx context.Context, p *Plan, st *Step, m *Manifest) error {
	id, err := s.projectID(m)
	if err != nil {
		return err
	}
	name := strOr(st.Params["name"])
	if m.site(name) == nil {
		body := map[string]any{"name": name}
		if strOr(st.Params["runtime"]) == "node" {
			body["runtime"] = "node"
		} else {
			body["spa_fallback"] = st.Params["spa_fallback"]
		}
		v, err := s.call(ctx, "baas", m.BaaS.Region, "POST", "/projects/"+id+"/sites", body, "")
		if err != nil && !strings.Contains(err.Error(), "HTTP 409") {
			if strings.Contains(err.Error(), "HTTP 404") {
				return fmt.Errorf("BaaS Sites is not available in this region yet (%w); deploy the frontend later", err)
			}
			return siteServerErr(err)
		}
		site := ManifestSite{Name: name, Dir: st.Component, URL: str(get(v, "data.url"))}
		if strOr(st.Params["runtime"]) == "node" {
			site.Runtime = "node"
		}
		for _, c := range p.analysis.Components {
			if c.Path == st.Component {
				site.Output, site.Build = c.Output, c.Build
				if site.Runtime == "node" {
					site.Server = sitePresetFor(c)
				}
			}
		}
		for _, other := range p.Steps {
			if other.Kind == stepAppConfig && other.Component == st.Component {
				site.EnvFile = strOr(other.Result["file"])
			}
		}
		m.BaaS.Sites = append(m.BaaS.Sites, site)
	}
	st.Result["url"] = m.site(name).URL
	return nil
}

func (s *Server) stepSiteDeploy(ctx context.Context, p *Plan, st *Step, m *Manifest) error {
	id, err := s.projectID(m)
	if err != nil {
		return err
	}
	name := strOr(st.Params["name"])
	site := m.site(name)
	if site == nil {
		return errors.New("the site does not exist yet (its step comes first)")
	}
	if err := s.precheck(p, st, m); err != nil {
		return err
	}
	out := filepath.Join(p.Root, filepath.FromSlash(strOr(st.Params["output"])))

	// A site server (runtime node, #5796): the server bundle laid out as the
	// platform's builder does, checked here, uploaded before the files.
	var layout *sitebundle.Layout
	var bundle *os.File
	var binfo *sitebundle.Info
	statics := []sitebundle.Source{{Local: out}}
	if preset := strOr(st.Params["server_preset"]); preset != "" {
		if layout, err = sitebundle.For(preset, out, ""); err != nil {
			return err
		}
		if bundle, err = os.CreateTemp("", "arianet-server-*.tar.gz"); err != nil {
			return err
		}
		defer func() { _ = os.Remove(bundle.Name()) }()
		defer func() { _ = bundle.Close() }()
		if binfo, err = sitebundle.WriteBundle(bundle, layout); err != nil {
			return err
		}
		statics = layout.Static
	}
	archive, files, err := tarGzSources(statics)
	if err != nil {
		return err
	}
	base := "/projects/" + id + "/sites/" + urlEscape(name) + "/deployments"
	open := map[string]any{"source": "cli"}
	if layout != nil {
		open["server"] = true
	}
	v, err := s.call(ctx, "baas", m.BaaS.Region, "POST", base, open, "")
	if err != nil {
		return siteServerErr(err)
	}
	depID, _ := num(get(v, "data.deployment.id"))
	upURL := str(get(v, "data.upload.url"))
	if upURL == "" || depID == 0 {
		return errors.New("the API did not answer an upload URL")
	}
	dep := strconv.FormatInt(int64(depID), 10)
	abandon := func(err error) error {
		_, _ = s.call(ctx, "baas", m.BaaS.Region, "DELETE", base+"/"+dep, nil, "")
		return err
	}
	if max, ok := num(get(v, "data.upload.max_bytes")); ok && max > 0 && float64(len(archive)) > max {
		return abandon(fmt.Errorf("the site is %d bytes packed, over the plan's %d", len(archive), int64(max)))
	}
	if max, ok := num(get(v, "data.upload.max_files")); ok && max > 0 && float64(files) > max {
		return abandon(fmt.Errorf("the site has %d files, over the plan's %d", files, int64(max)))
	}
	if layout != nil {
		srvURL := str(get(v, "data.upload.server.url"))
		if srvURL == "" {
			return abandon(errors.New("the API answered no server upload URL: site servers are not available for this deployment"))
		}
		if max, ok := num(get(v, "data.upload.server.max_bytes")); ok && max > 0 && float64(binfo.Bytes) > max {
			return abandon(fmt.Errorf("the server bundle is %d bytes packed, over the plan's %d", binfo.Bytes, int64(max)))
		}
		u, err := url.Parse(srvURL)
		if err != nil {
			return abandon(fmt.Errorf("the API answered an invalid server upload URL"))
		}
		q := u.Query()
		q.Set("entry", layout.Entry)
		q.Set("sha256", binfo.SHA256)
		u.RawQuery = q.Encode()
		if _, err := bundle.Seek(0, io.SeekStart); err != nil {
			return abandon(err)
		}
		if err := s.upload(ctx, u.String(), str(get(v, "data.upload.server.method")), get(v, "data.upload.server.headers"), bundle, binfo.Bytes); err != nil {
			return abandon(fmt.Errorf("server bundle %w", err))
		}
	}
	if err := s.upload(ctx, upURL, str(get(v, "data.upload.method")), get(v, "data.upload.headers"), bytes.NewReader(archive), int64(len(archive))); err != nil {
		return abandon(err)
	}
	if _, err := s.call(ctx, "baas", m.BaaS.Region, "POST", base+"/"+dep+"/finalize", map[string]any{"promote": true}, ""); err != nil {
		return err
	}
	site.Deployment = int64(depID)
	st.Result["url"], st.Result["deployment"], st.Result["files"] = site.URL, int64(depID), files
	if layout != nil {
		st.Result["server"] = map[string]any{"preset": layout.Preset, "entry": layout.Entry, "bytes": binfo.Bytes, "sha256": binfo.SHA256}
	}
	return nil
}

// upload PUTs size bytes of body to a signed upload URL (no API token).
func (s *Server) upload(ctx context.Context, target, method string, headers any, body io.Reader, size int64) error {
	req, err := http.NewRequestWithContext(ctx, firstNonEmptyStr(method, http.MethodPut), target, body)
	if err != nil {
		return err
	}
	req.ContentLength = size
	req.Header.Set("Content-Type", "application/gzip")
	if hdrs, ok := headers.(map[string]any); ok {
		for k, hv := range hdrs {
			req.Header.Set(k, str(hv))
		}
	}
	hc := s.opts.HTTP
	if hc == nil {
		hc = &http.Client{Timeout: 10 * time.Minute, CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }}
	}
	resp, err := hc.Do(req)
	if err != nil {
		return fmt.Errorf("upload: %w", err)
	}
	answer, _ := io.ReadAll(io.LimitReader(resp.Body, 64<<10))
	_ = resp.Body.Close()
	if resp.StatusCode >= 300 {
		return fmt.Errorf("upload answered HTTP %d: %s", resp.StatusCode, strings.TrimSpace(string(answer)))
	}
	return nil
}

// siteServerErr explains a refusal for site servers (403
// server_runtime_unavailable) and passes any other error on.
func siteServerErr(err error) error {
	if err != nil && strings.Contains(err.Error(), "server_runtime_unavailable") {
		return fmt.Errorf("the BaaS plan does not include site servers (server-side rendering), or they are not offered in this region (%w): "+
			"plan again without ssr baas (the app then runs on a Cloud or VPS server), or move the project to a plan with site servers", err)
	}
	return err
}

func urlEscape(s string) string { return strings.ReplaceAll(s, "/", "%2F") }

// tarGzSources packs the sources' regular files (no symlinks), each
// directory at its path in the archive, as a .tar.gz. A missing optional
// source is skipped.
func tarGzSources(srcs []sitebundle.Source) ([]byte, int, error) {
	var buf bytes.Buffer
	gz := gzip.NewWriter(&buf)
	tw := tar.NewWriter(gz)
	files := 0
	seen := map[string]bool{}
	for _, src := range srcs {
		dir := src.Local
		if _, err := os.Stat(dir); errors.Is(err, fs.ErrNotExist) && src.Optional {
			continue
		}
		err := filepath.WalkDir(dir, func(p string, d fs.DirEntry, err error) error {
			if err != nil {
				return err
			}
			if d.IsDir() || !d.Type().IsRegular() {
				return nil
			}
			rel, _ := filepath.Rel(dir, p)
			rel = filepath.ToSlash(rel)
			if strings.HasPrefix(path0(rel), ".") && rel != ".well-known" && !strings.HasPrefix(rel, ".well-known/") {
				return nil // .env files and the like never go online
			}
			if src.Archive != "" {
				rel = src.Archive + "/" + rel
			}
			if seen[rel] {
				return fmt.Errorf("%s would be deployed twice", rel)
			}
			seen[rel] = true
			info, err := d.Info()
			if err != nil {
				return err
			}
			f, err := os.Open(p)
			if err != nil {
				return err
			}
			defer f.Close()
			if err := tw.WriteHeader(&tar.Header{Name: rel, Mode: 0o644, Size: info.Size(), ModTime: info.ModTime(), Typeflag: tar.TypeReg}); err != nil {
				return err
			}
			if _, err := io.Copy(tw, f); err != nil {
				return err
			}
			files++
			return nil
		})
		if err != nil {
			return nil, 0, err
		}
	}
	if err := tw.Close(); err != nil {
		return nil, 0, err
	}
	if err := gz.Close(); err != nil {
		return nil, 0, err
	}
	return buf.Bytes(), files, nil
}

// path0 is the last element of a slash path.
func path0(rel string) string { return rel[strings.LastIndex(rel, "/")+1:] }

type migrationFile struct {
	name string
	path string
}

func migrationFiles(dir string) ([]migrationFile, error) {
	entries, err := os.ReadDir(dir)
	if err != nil {
		return nil, err
	}
	var out []migrationFile
	for _, e := range entries {
		if e.Type().IsRegular() && strings.HasSuffix(e.Name(), ".sql") && !strings.HasSuffix(e.Name(), ".down.sql") {
			out = append(out, migrationFile{name: e.Name(), path: filepath.Join(dir, e.Name())})
		}
	}
	sort.Slice(out, func(i, j int) bool { return out[i].name < out[j].name })
	return out, nil
}

func (s *Server) stepMigrations(ctx context.Context, p *Plan, st *Step, m *Manifest) error {
	id, err := s.projectID(m)
	if err != nil {
		return err
	}
	dir := strOr(st.Params["dir"])
	files, err := migrationFiles(filepath.Join(p.Root, filepath.FromSlash(dir)))
	if err != nil {
		return err
	}
	if len(files) == 0 {
		return nil
	}
	var migs []map[string]any
	for _, f := range files {
		b, err := os.ReadFile(f.path)
		if err != nil {
			return err
		}
		migs = append(migs, map[string]any{"name": strings.TrimSuffix(strings.TrimSuffix(f.name, ".up.sql"), ".sql"), "sql": string(b)})
	}
	path := "/projects/" + id + "/migrations"
	if _, err := s.call(ctx, "baas", m.BaaS.Region, "POST", path, map[string]any{"migrations": migs, "dry_run": true}, ""); err != nil {
		return fmt.Errorf("the dry run failed, nothing was applied: %w", err)
	}
	v, err := s.call(ctx, "baas", m.BaaS.Region, "POST", path, map[string]any{"migrations": migs}, "")
	if err != nil {
		return err
	}
	m.BaaS.Migrations = dir
	if applied, ok := get(v, "data.applied").([]any); ok {
		st.Result["applied"] = len(applied)
	} else {
		st.Result["applied"] = len(migs)
	}
	return nil
}

func (s *Server) stepServer(ctx context.Context, p *Plan, st *Step, m *Manifest) error {
	name := strOr(st.Params["name"])
	if m.server(name) != nil {
		return nil
	}
	body, _ := st.Params["body"].(map[string]any)
	region := strOr(st.Params["region"])
	prod := s.product(st.Product)
	b, _ := json.Marshal(body)
	req := api.RawRequest{Method: "POST", Path: "/servers", Agent: "mcp", Body: bytes.NewReader(b), BodySize: int64(len(b)), ContentType: "application/json",
		Headers: map[string]string{"Idempotency-Key": strOr(st.Params["idempotency_key"])}}
	resp, err := s.caller.Call(ctx, prod, region, req)
	if err != nil {
		var apiErr *api.APIError
		if errors.As(err, &apiErr) {
			return fmt.Errorf("HTTP %d %s: %s", apiErr.Status, apiErr.Code, apiErr.Message)
		}
		return err
	}
	v, _ := decodeJSON(resp.Body)
	idv := get(v, "data.id")
	if idv == nil {
		// Cloud answers {"data": [servers]} for a count.
		if l := list(get(v, "data")); len(l) > 0 {
			idv = l[0]["id"]
		}
	}
	idf, ok := num(idv)
	if !ok {
		return errors.New("the API answered without the server's id")
	}
	if _, found := redact(v); found {
		// A root password, shown once: kept for the user, not the model.
		if path, err := s.saveSecret("deploy-"+st.Product+"-server", resp.Body); err == nil {
			st.Result["secrets_file"] = path
		}
	}
	planID, _ := asInt(st.Params["plan_id"])
	comps, _ := st.Params["components"].([]string)
	m.Servers = append(m.Servers, ManifestServer{Product: st.Product, ID: int64(idf), Name: name, Region: region,
		Datacenter: strOr(st.Params["datacenter"]), PlanID: int64(planID), Image: strOr(st.Params["image"]), Components: comps})
	st.Result["server_id"] = int64(idf)
	return nil
}
