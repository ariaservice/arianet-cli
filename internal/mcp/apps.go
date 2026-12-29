package mcp

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"sort"
	"strconv"
	"strings"

	"github.com/ariaservice/arianet-cli/internal/api"
	"github.com/ariaservice/arianet-cli/internal/mcp/analyze"
	"github.com/ariaservice/arianet-cli/pkg/mcp/catalog"
	"github.com/ariaservice/arianet-cli/pkg/mcp/engine"
)

// HTTPDoer sends a request outside the API (a site's signed upload URL).
type HTTPDoer interface {
	Do(*http.Request) (*http.Response, error)
}

var pathProp = map[string]any{"type": "string", "description": "The project directory (default: the directory the MCP server was started in)."}

func (s *Server) appTools() []*engine.Tool {
	return []*engine.Tool{
		{
			Name:  "analyze",
			Title: "Analyze a project directory",
			Description: "Inspect a local project (read-only): frontend frameworks (package.json), backend runtimes, Dockerfiles and compose " +
				"services, databases, migrations, mobile apps (Flutter, React Native, Android, iOS) and the environment variable NAMES the code reads " +
				"(never their values). Start here, then call plan.",
			Schema: schema(map[string]any{"path": pathProp}),
			Class:  catalog.ClassRead,
			Run:    s.runAnalyze,
		},
		{
			Name:  "plan",
			Title: "Plan the app's infrastructure with prices",
			Description: "Map each part of the analyzed project to an Arianet product (static/SPA frontend: BaaS Sites; database, auth, files, " +
				"SMS: a BaaS project; API, server, Docker or SSR app: a Cloud or VPS server, or with ssr baas a BaaS site server; domain: Domains) using the real plans and " +
				"prices from the APIs, with an estimated monthly cost. Creates NOTHING. Show the plan to the user; deploy runs it after they agree.",
			Schema: schema(map[string]any{
				"path":        pathProp,
				"name":        map[string]any{"type": "string", "description": "Name for the project and its resources (default: the app's name)."},
				"location":    map[string]any{"type": "string", "enum": []string{"iran", "europe"}, "description": "Where servers run: iran (VPS, iran-1) or europe (Arianet Cloud). Default iran."},
				"baas_region": map[string]any{"type": "string", "description": "BaaS region (default: the product's default region)."},
				"baas_plan":   map[string]any{"type": "string", "description": "BaaS plan code (default: the free plan, else the cheapest)."},
				"server_plan": map[string]any{"type": "integer", "description": "Server plan id (default: the cheapest that fits)."},
				"domain":      map[string]any{"type": "string", "description": "A domain for the app (default: one found in the project, e.g. CNAME)."},
				"ssr": map[string]any{"type": "string", "enum": []string{"server", "baas"}, "description": "Where a server-rendered frontend (Next.js, Nuxt, SvelteKit, Astro) runs: " +
					"server (a Cloud or VPS server, the default) or baas (a BaaS site with its own Node.js server, runtime node; needs a BaaS plan with site servers)."},
				"ssh_key_file": map[string]any{"type": "string", "description": "Public SSH key installed on a Cloud server (default ~/.ssh/id_ed25519.pub or id_rsa.pub when present)."},
			}),
			Class: catalog.ClassRead,
			Run:   s.runPlan,
		},
		{
			Name:  "deploy",
			Title: "Deploy an approved plan",
			Description: "Run a plan from the plan tool step by step: create the BaaS project, write the app's config (endpoint and anon key only, " +
				"never service keys) and arianet.toml, create and deploy Sites, apply SQL migrations, create servers. Every step that creates, " +
				"changes or costs money is confirmed by the user first (paid steps show the price). Call again after each confirmation or build until it reports done.",
			Schema: schema(map[string]any{
				"plan_id":       map[string]any{"type": "string", "description": "The id the plan tool returned."},
				"confirm_token": map[string]any{"type": "string", "description": "Only after the user approved the step the last answer showed: its token."},
			}, "plan_id"),
			Class: catalog.ClassBillable,
			Run:   s.runDeploy,
		},
		{
			Name:        "status",
			Title:       "Status of the app's resources",
			Description: "Read arianet.toml in the project and show the live state of each resource: the BaaS project, its Sites and their live deployments, servers. Read-only.",
			Schema:      schema(map[string]any{"path": pathProp}),
			Class:       catalog.ClassRead,
			Run:         s.runStatus,
		},
		{
			Name:        "logs",
			Title:       "Logs of the app",
			Description: "Recent logs of the app from arianet.toml: the BaaS project's request logs, an edge function's logs, a site's deployments, or a site server's requests and console lines. Read-only.",
			Schema: schema(map[string]any{
				"path": pathProp,
				"source": map[string]any{"type": "string", "enum": []string{"project", "function", "site", "site_server"},
					"description": "Default project. site: a site's deployments; site_server: a site server's requests and console lines (runtime node)."},
				"function": map[string]any{"type": "string", "description": "Function name (source=function)."},
				"site":     map[string]any{"type": "string", "description": "Site name (source=site: default the first; source=site_server: default the first with runtime node)."},
				"level":    map[string]any{"type": "string", "description": "Project logs: only this level, e.g. error."},
				"limit":    map[string]any{"type": "integer", "minimum": 1, "maximum": 200, "description": "Default 50."},
			}),
			Class: catalog.ClassRead,
			Run:   s.runLogs,
		},
		{
			Name:  "rollback",
			Title: "Roll back a site or function",
			Description: "Make an earlier deployment of a site live again (instant), or an earlier version of an edge function active. " +
				"Without a target it picks the deployment before the live one. Needs the user's confirmation.",
			Schema: schema(map[string]any{
				"path":          pathProp,
				"site":          map[string]any{"type": "string", "description": "Site name (default the first in arianet.toml)."},
				"deployment":    map[string]any{"type": "integer", "description": "Site deployment id to make live (default: the one before the live one)."},
				"function":      map[string]any{"type": "string", "description": "Roll back this edge function instead of a site."},
				"version":       map[string]any{"type": "integer", "description": "Function version to activate (required with function)."},
				"confirm_token": map[string]any{"type": "string", "description": "Only after the user approved the rollback the last answer showed: its token."},
			}),
			Class: catalog.ClassDestructive,
			Run:   s.runRollback,
		},
		{
			Name:        "connect-git",
			Title:       "Connect a Git repository (coming soon)",
			Description: "Connect a GitHub or GitLab repository so every push builds and deploys. Coming soon (Git connections); until then use deploy.",
			Schema:      schema(map[string]any{"path": pathProp, "repository": map[string]any{"type": "string"}}),
			Class:       catalog.ClassRead,
			Run: func(ctx context.Context, args map[string]any) *ToolResult {
				return textResult("connect-git is coming soon: Git connections (a push builds and deploys the app) are the next phase of Arianet BaaS. " +
					"Until then, deploy from this directory with the deploy tool (or `arianet baas` commands) after each change.")
			},
		},
	}
}

func (s *Server) projectDir(args map[string]any) string {
	p, _ := args["path"].(string)
	if strings.TrimSpace(p) == "" {
		p = "."
	}
	return s.resolvePath(p)
}

func (s *Server) runAnalyze(ctx context.Context, args map[string]any) *ToolResult {
	rep, err := analyze.Analyze(s.projectDir(args))
	if err != nil {
		return errorResult("analyze: " + err.Error())
	}
	return jsonResult(rep, "Next: call plan for this directory to map it to Arianet products with prices (it creates nothing).")
}

// ─── API helpers ─────────────────────────────────────────────────────────────

// direct calls a product API without a catalog entry (an operation the
// published spec does not list yet, such as a new Sites endpoint).
func (s *Server) direct(ctx context.Context, product, region, method, path string, query url.Values, body any) (any, error) {
	prod, ok := s.eng.Product(product)
	if !ok {
		return nil, fmt.Errorf("unknown product %s", product)
	}
	req := api.RawRequest{Method: method, Path: path, Query: query, Agent: "mcp", Headers: map[string]string{}}
	if body != nil {
		b, err := json.Marshal(body)
		if err != nil {
			return nil, err
		}
		req.Body = bytes.NewReader(b)
		req.BodySize = int64(len(b))
		req.ContentType = "application/json"
	}
	resp, err := s.caller.Call(ctx, prod, region, req)
	if err != nil {
		return nil, err
	}
	v, _ := decodeJSON(resp.Body)
	return v, nil
}

// get reads a value at a dotted path ("data.id") of a decoded answer.
func get(v any, path string) any {
	for _, k := range strings.Split(path, ".") {
		m, ok := v.(map[string]any)
		if !ok {
			return nil
		}
		v = m[k]
	}
	return v
}

func str(v any) string {
	switch t := v.(type) {
	case string:
		return t
	case json.Number:
		return t.String()
	case float64:
		return strconv.FormatFloat(t, 'f', -1, 64)
	case nil:
		return ""
	}
	return fmt.Sprint(v)
}

func num(v any) (float64, bool) {
	switch t := v.(type) {
	case json.Number:
		f, err := t.Float64()
		return f, err == nil
	case float64:
		return t, true
	case string:
		f, err := strconv.ParseFloat(strings.TrimSpace(t), 64)
		return f, err == nil
	}
	return 0, false
}

func list(v any) []map[string]any {
	l, _ := v.([]any)
	if l == nil {
		l, _ = get(v, "data").([]any)
	}
	out := make([]map[string]any, 0, len(l))
	for _, x := range l {
		if m, ok := x.(map[string]any); ok {
			out = append(out, m)
		}
	}
	return out
}

// monthlyPrice reads a plan's monthly price whatever product it is from.
func monthlyPrice(m map[string]any) (float64, string, bool) {
	cur := str(m["currency"])
	for _, k := range []string{"monthly_price", "price_monthly"} {
		if f, ok := num(m[k]); ok {
			return f, cur, true
		}
	}
	for _, b := range list(map[string]any{"data": m["billing"]}) {
		if str(b["mode"]) == "monthly" {
			if p, ok := b["price"].(map[string]any); ok {
				if f, ok := num(p["amount"]); ok {
					return f, str(p["currency"]), true
				}
			}
		}
	}
	return 0, cur, false
}

// ─── Manifest helpers ────────────────────────────────────────────────────────

func (s *Server) manifestFor(args map[string]any) (string, *Manifest, *ToolResult) {
	dir := s.projectDir(args)
	m, err := ReadManifest(dir)
	if err != nil {
		return dir, nil, errorResult(err.Error())
	}
	if m == nil {
		return dir, nil, errorResult("No " + ManifestFile + " in " + dir + ": deploy the app first (analyze, plan, deploy).")
	}
	return dir, m, nil
}

func (s *Server) runStatus(ctx context.Context, args map[string]any) *ToolResult {
	_, m, res := s.manifestFor(args)
	if res != nil {
		return res
	}
	out := map[string]any{"name": m.Name}
	if m.BaaS != nil {
		id := strconv.FormatInt(m.BaaS.ProjectID, 10)
		proj := map[string]any{"project_id": m.BaaS.ProjectID, "region": m.BaaS.Region}
		if v, err := s.direct(ctx, "baas", m.BaaS.Region, "GET", "/projects/"+id, nil, nil); err != nil {
			proj["error"] = err.Error()
		} else {
			d := get(v, "data")
			proj["state"], proj["plan"], proj["endpoint"], proj["running_action"] = get(d, "state"), get(d, "plan"), get(d, "endpoint"), get(d, "running_action")
		}
		var sites []any
		for _, st := range m.BaaS.Sites {
			entry := map[string]any{"name": st.Name, "url": st.URL}
			if v, err := s.direct(ctx, "baas", m.BaaS.Region, "GET", "/projects/"+id+"/sites/"+url.PathEscape(st.Name), nil, nil); err != nil {
				entry["error"] = err.Error()
			} else {
				d := get(v, "data")
				entry["url"] = get(d, "url")
				if live, ok := get(d, "live_deployment").(map[string]any); ok {
					entry["live_deployment"] = map[string]any{"id": live["id"], "status": live["status"], "ready_at": live["ready_at"], "files": live["file_count"]}
				}
			}
			sites = append(sites, entry)
		}
		proj["sites"] = sites
		out["baas"] = proj
	}
	var servers []any
	for _, sv := range m.Servers {
		entry := map[string]any{"product": sv.Product, "id": sv.ID, "name": sv.Name}
		v, err := s.direct(ctx, sv.Product, sv.Region, "GET", "/servers/"+strconv.FormatInt(sv.ID, 10), nil, nil)
		if err != nil {
			entry["error"] = err.Error()
		} else {
			d := get(v, "data")
			for _, k := range []string{"status", "state", "power_state", "ipv4", "public_ipv4", "ip", "datacenter"} {
				if x := get(d, k); x != nil {
					entry[k] = x
				}
			}
		}
		servers = append(servers, entry)
	}
	if len(servers) > 0 {
		out["servers"] = servers
	}
	red, _ := redact(out)
	return jsonResult(red, "")
}

func (s *Server) runLogs(ctx context.Context, args map[string]any) *ToolResult {
	_, m, res := s.manifestFor(args)
	if res != nil {
		return res
	}
	if m.BaaS == nil {
		return errorResult("The app has no BaaS project in " + ManifestFile + "; server logs are read on the server itself (ssh, docker compose logs).")
	}
	id := strconv.FormatInt(m.BaaS.ProjectID, 10)
	limit := 50
	if n, ok := asInt(args["limit"]); ok && n > 0 {
		limit = min(n, 200)
	}
	q := url.Values{"limit": {strconv.Itoa(limit)}}
	source, _ := args["source"].(string)
	var path string
	switch source {
	case "", "project":
		path = "/projects/" + id + "/logs"
		if lv, _ := args["level"].(string); lv != "" {
			q.Set("level", lv)
		}
	case "function":
		fn, _ := args["function"].(string)
		if fn == "" {
			return errorResult("source=function needs function (its name).")
		}
		path = "/projects/" + id + "/functions/" + url.PathEscape(fn) + "/logs"
	case "site":
		name, _ := args["site"].(string)
		if name == "" && len(m.BaaS.Sites) > 0 {
			name = m.BaaS.Sites[0].Name
		}
		if name == "" {
			return errorResult("The app has no site in " + ManifestFile + ".")
		}
		path = "/projects/" + id + "/sites/" + url.PathEscape(name) + "/deployments"
		q = nil
	case "site_server":
		name, _ := args["site"].(string)
		if name == "" {
			for _, st := range m.BaaS.Sites {
				if st.Runtime == "node" {
					name = st.Name
					break
				}
			}
		}
		if name == "" {
			return errorResult("The app has no site server (runtime node) in " + ManifestFile + ": pass site.")
		}
		path = "/projects/" + id + "/sites/" + url.PathEscape(name) + "/logs"
	default:
		return errorResult("source must be project, function, site or site_server.")
	}
	v, err := s.direct(ctx, "baas", m.BaaS.Region, "GET", path, q, nil)
	if err != nil {
		return s.apiErrorResult(&catalog.Tool{Name: "logs", Scopes: []string{"baas:projects:read"}}, err)
	}
	v, _ = redact(v)
	v, hint := truncateList(v, []string{"limit"})
	return jsonResult(v, hint)
}

func (s *Server) runRollback(ctx context.Context, args map[string]any) *ToolResult {
	_, m, res := s.manifestFor(args)
	if res != nil {
		return res
	}
	if m.BaaS == nil {
		return errorResult("The app has no BaaS project in " + ManifestFile + ": nothing to roll back here.")
	}
	id := strconv.FormatInt(m.BaaS.ProjectID, 10)
	region := m.BaaS.Region

	if fn, _ := args["function"].(string); fn != "" {
		ver, ok := asInt(args["version"])
		if !ok || ver <= 0 {
			return errorResult("Rolling back a function needs version (see the function's versions with baas_listFunctionVersions).")
		}
		t := s.toolByOperation("baas", "activateFunctionVersion")
		if t == nil {
			return errorResult("This API has no function version endpoint.")
		}
		targs := map[string]any{}
		for _, p := range t.Params {
			switch p.In + ":" + p.Name {
			case "path:id":
				targs[p.Arg] = id
			case "path:name":
				targs[p.Arg] = fn
			case "path:version":
				targs[p.Arg] = strconv.Itoa(ver)
			}
		}
		if region != "" {
			targs[catalog.ArgRegion] = region
		}
		if tok, _ := args[catalog.ArgConfirmToken].(string); tok != "" {
			targs[catalog.ArgConfirmToken] = tok
		}
		return s.runGenerated(ctx, t, targs, false)
	}

	name, _ := args["site"].(string)
	if name == "" && len(m.BaaS.Sites) > 0 {
		name = m.BaaS.Sites[0].Name
	}
	if name == "" {
		return errorResult("The app has no site in " + ManifestFile + ".")
	}
	sitePath := "/projects/" + id + "/sites/" + url.PathEscape(name)
	target, _ := asInt(args["deployment"])
	if target == 0 {
		v, err := s.direct(ctx, "baas", region, "GET", sitePath+"/deployments", nil, nil)
		if err != nil {
			return s.apiErrorResult(&catalog.Tool{Name: "rollback"}, err)
		}
		deps := list(v)
		sort.Slice(deps, func(i, j int) bool { a, _ := num(deps[i]["id"]); b, _ := num(deps[j]["id"]); return a > b })
		seenLive := false
		for _, d := range deps {
			if b, _ := d["live"].(bool); b {
				seenLive = true
				continue
			}
			if seenLive && str(d["status"]) == "ready" {
				f, _ := num(d["id"])
				target = int(f)
				break
			}
		}
		if target == 0 {
			return errorResult("No earlier ready deployment of site " + name + " to roll back to.")
		}
	}
	t := s.sitesTool("promote")
	targs := map[string]any{"id": id, "site": name, "deployment": strconv.Itoa(target)}
	if region != "" {
		targs[catalog.ArgRegion] = region
	}
	if tok, _ := args[catalog.ArgConfirmToken].(string); tok != "" {
		targs[catalog.ArgConfirmToken] = tok
	}
	res = s.runGenerated(ctx, t, targs, false)
	if !res.IsError && res.StructuredContent == nil {
		if st := m.site(name); st != nil {
			st.Deployment = int64(target)
			_ = WriteManifest(s.projectDir(args), m)
		}
	}
	return res
}

// sitesTool is a BaaS Sites operation: from the catalog when the published
// spec has it, else described here, so deploy works as soon as the API
// serves Sites.
func (s *Server) sitesTool(op string) *catalog.Tool {
	ops := map[string]struct {
		opID, method, path, title, class string
		params                           []string
		body                             bool
	}{
		"create":   {"createSite", "POST", "/projects/{id}/sites", "Create a site", catalog.ClassWrite, []string{"id"}, true},
		"get":      {"getSite", "GET", "/projects/{id}/sites/{site}", "Get a site", catalog.ClassRead, []string{"id", "site"}, false},
		"open":     {"createSiteDeployment", "POST", "/projects/{id}/sites/{site}/deployments", "Open a site deployment (upload its files)", catalog.ClassWrite, []string{"id", "site"}, true},
		"finalize": {"finalizeSiteDeployment", "POST", "/projects/{id}/sites/{site}/deployments/{deployment}/finalize", "Finalize a site deployment", catalog.ClassWrite, []string{"id", "site", "deployment"}, true},
		"promote":  {"promoteSiteDeployment", "POST", "/projects/{id}/sites/{site}/deployments/{deployment}/promote", "Make a site deployment live", catalog.ClassWrite, []string{"id", "site", "deployment"}, false},
	}
	d := ops[op]
	if t := s.toolByOperation("baas", d.opID); t != nil {
		return t
	}
	t := &catalog.Tool{Name: catalog.ToolName("baas", d.opID), Product: "baas", OperationID: d.opID, Method: d.method, Path: d.path, Title: d.title, Class: d.class, Scopes: []string{"baas:sites:manage"}}
	for _, p := range d.params {
		t.Params = append(t.Params, catalog.Param{Name: p, Arg: p, In: "path", Required: true})
	}
	if d.body {
		t.Body = &catalog.Body{ContentType: "application/json"}
	}
	return t
}

// ─── misc ────────────────────────────────────────────────────────────────────

func readPublicKey(file string) string {
	candidates := []string{file}
	if file == "" {
		home, _ := os.UserHomeDir()
		candidates = []string{filepath.Join(home, ".ssh", "id_ed25519.pub"), filepath.Join(home, ".ssh", "id_rsa.pub")}
	}
	for _, c := range candidates {
		if c == "" || !strings.HasSuffix(c, ".pub") {
			continue
		}
		b, err := os.ReadFile(c)
		if err == nil {
			k := strings.TrimSpace(string(b))
			if strings.HasPrefix(k, "ssh-") || strings.HasPrefix(k, "ecdsa-") {
				return k
			}
		}
	}
	return ""
}
