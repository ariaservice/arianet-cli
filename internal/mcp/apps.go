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
	"github.com/ariaservice/arianet-cli/internal/mcp/catalog"
)

// HTTPDoer sends a request outside the API (a site's signed upload URL).
type HTTPDoer interface {
	Do(*http.Request) (*http.Response, error)
}

func schema(props map[string]any, required ...string) json.RawMessage {
	s := map[string]any{"type": "object", "properties": props, "additionalProperties": false}
	if len(required) > 0 {
		s["required"] = required
	}
	b, _ := json.Marshal(s)
	return b
}

var pathProp = map[string]any{"type": "string", "description": "The project directory (default: the directory the MCP server was started in)."}

func (s *Server) appTools() []*tool {
	return []*tool{
		{
			name:  "analyze",
			title: "Analyze a project directory",
			description: "Inspect a local project (read-only): frontend frameworks (package.json), backend runtimes, Dockerfiles and compose " +
				"services, databases, migrations, mobile apps (Flutter, React Native, Android, iOS) and the environment variable NAMES the code reads " +
				"(never their values). Start here, then call plan.",
			schema: schema(map[string]any{"path": pathProp}),
			class:  catalog.ClassRead,
			run:    (*Server).runAnalyze,
		},
		{
			name:  "plan",
			title: "Plan the app's infrastructure with prices",
			description: "Map each part of the analyzed project to an Arianet product (static/SPA frontend: BaaS Sites; database, auth, files, " +
				"SMS: a BaaS project; API, server, Docker or SSR app: a Cloud or VPS server; domain: Domains) using the real plans and " +
				"prices from the APIs, with an estimated monthly cost. Creates NOTHING. Show the plan to the user; deploy runs it after they agree.",
			schema: schema(map[string]any{
				"path":         pathProp,
				"name":         map[string]any{"type": "string", "description": "Name for the project and its resources (default: the app's name)."},
				"location":     map[string]any{"type": "string", "enum": []string{"iran", "europe"}, "description": "Where servers run: iran (VPS, iran-1) or europe (Arianet Cloud). Default iran."},
				"baas_region":  map[string]any{"type": "string", "description": "BaaS region (default: the product's default region)."},
				"baas_plan":    map[string]any{"type": "string", "description": "BaaS plan code (default: the free plan, else the cheapest)."},
				"server_plan":  map[string]any{"type": "integer", "description": "Server plan id (default: the cheapest that fits)."},
				"domain":       map[string]any{"type": "string", "description": "A domain for the app (default: one found in the project, e.g. CNAME)."},
				"ssh_key_file": map[string]any{"type": "string", "description": "Public SSH key installed on a Cloud server (default ~/.ssh/id_ed25519.pub or id_rsa.pub when present)."},
			}),
			class: catalog.ClassRead,
			run:   (*Server).runPlan,
		},
		{
			name:  "deploy",
			title: "Deploy an approved plan",
			description: "Run a plan from the plan tool step by step: create the BaaS project, write the app's config (endpoint and anon key only, " +
				"never service keys) and arianet.toml, create and deploy Sites, apply SQL migrations, create servers. Every step that creates, " +
				"changes or costs money is confirmed by the user first (paid steps show the price). Call again after each confirmation or build until it reports done.",
			schema: schema(map[string]any{
				"plan_id":       map[string]any{"type": "string", "description": "The id the plan tool returned."},
				"confirm_token": map[string]any{"type": "string", "description": "Only after the user approved the step the last answer showed: its token."},
			}, "plan_id"),
			class: catalog.ClassBillable,
			run:   (*Server).runDeploy,
		},
		{
			name:        "status",
			title:       "Status of the app's resources",
			description: "Read arianet.toml in the project and show the live state of each resource: the BaaS project, its Sites and their live deployments, servers. Read-only.",
			schema:      schema(map[string]any{"path": pathProp}),
			class:       catalog.ClassRead,
			run:         (*Server).runStatus,
		},
		{
			name:        "logs",
			title:       "Logs of the app",
			description: "Recent logs of the app from arianet.toml: the BaaS project's request logs, an edge function's logs, or a site's deployments. Read-only.",
			schema: schema(map[string]any{
				"path":     pathProp,
				"source":   map[string]any{"type": "string", "enum": []string{"project", "function", "site"}, "description": "Default project."},
				"function": map[string]any{"type": "string", "description": "Function name (source=function)."},
				"site":     map[string]any{"type": "string", "description": "Site name (source=site; default the first)."},
				"level":    map[string]any{"type": "string", "description": "Project logs: only this level, e.g. error."},
				"limit":    map[string]any{"type": "integer", "minimum": 1, "maximum": 200, "description": "Default 50."},
			}),
			class: catalog.ClassRead,
			run:   (*Server).runLogs,
		},
		{
			name:  "rollback",
			title: "Roll back a site or function",
			description: "Make an earlier deployment of a site live again (instant), or an earlier version of an edge function active. " +
				"Without a target it picks the deployment before the live one. Needs the user's confirmation.",
			schema: schema(map[string]any{
				"path":          pathProp,
				"site":          map[string]any{"type": "string", "description": "Site name (default the first in arianet.toml)."},
				"deployment":    map[string]any{"type": "integer", "description": "Site deployment id to make live (default: the one before the live one)."},
				"function":      map[string]any{"type": "string", "description": "Roll back this edge function instead of a site."},
				"version":       map[string]any{"type": "integer", "description": "Function version to activate (required with function)."},
				"confirm_token": map[string]any{"type": "string", "description": "Only after the user approved the rollback the last answer showed: its token."},
			}),
			class: catalog.ClassDestructive,
			run:   (*Server).runRollback,
		},
		{
			name:        "connect-git",
			title:       "Connect a Git repository (coming soon)",
			description: "Connect a GitHub or GitLab repository so every push builds and deploys. Coming soon (Git connections); until then use deploy.",
			schema:      schema(map[string]any{"path": pathProp, "repository": map[string]any{"type": "string"}}),
			class:       catalog.ClassRead,
			run: func(s *Server, ctx context.Context, args map[string]any) *ToolResult {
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

func jsonResult(v any, note string) *ToolResult {
	text := render(v)
	if note != "" {
		text += "\n\n" + note
	}
	r := textResult(text)
	r.StructuredContent = v
	return r
}

// ─── API helpers ─────────────────────────────────────────────────────────────

// direct calls a product API without a catalog entry (an operation the
// published spec does not list yet, such as a new Sites endpoint).
func (s *Server) direct(ctx context.Context, product, region, method, path string, query url.Values, body any) (any, error) {
	prod, ok := s.prods[product]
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
	default:
		return errorResult("source must be project, function or site.")
	}
	v, err := s.direct(ctx, "baas", m.BaaS.Region, "GET", path, q, nil)
	if err != nil {
		return apiErrorResult(&catalog.Tool{Name: "logs", Scopes: []string{"baas:projects:read"}}, err)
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
			return apiErrorResult(&catalog.Tool{Name: "rollback"}, err)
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

func (s *Server) toolByOperation(product, opID string) *catalog.Tool {
	for i := range s.cat.Tools {
		if s.cat.Tools[i].Product == product && s.cat.Tools[i].OperationID == opID {
			return &s.cat.Tools[i]
		}
	}
	return nil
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

// ─── Meta tools ──────────────────────────────────────────────────────────────

func (s *Server) searchTool() *tool {
	return &tool{
		name:  "search_api",
		title: "Find Arianet API tools",
		description: "Search the Arianet API tools (every operation of every product) by words, e.g. \"create server\", \"baas keys\", " +
			"\"invoice\". Answers each match's tool name, product, safety class and the token scope it needs.",
		schema: schema(map[string]any{
			"query":   map[string]any{"type": "string"},
			"product": map[string]any{"type": "string", "description": "Only this product: " + strings.Join(s.productKeys(), ", ")},
			"class":   map[string]any{"type": "string", "enum": []string{"read", "write", "destructive", "billable"}},
			"limit":   map[string]any{"type": "integer", "minimum": 1, "maximum": 100, "description": "Default 20."},
		}, "query"),
		class: catalog.ClassRead,
		run:   (*Server).runSearch,
	}
}

func (s *Server) productKeys() []string {
	keys := make([]string, 0, len(s.cat.Products))
	for _, p := range s.cat.Products {
		keys = append(keys, p.Key)
	}
	return keys
}

func (s *Server) runSearch(ctx context.Context, args map[string]any) *ToolResult {
	q, _ := args["query"].(string)
	product, _ := args["product"].(string)
	class, _ := args["class"].(string)
	limit := 20
	if n, ok := asInt(args["limit"]); ok && n > 0 {
		limit = min(n, 100)
	}
	words := strings.Fields(strings.ToLower(q))
	type hit struct {
		score int
		t     *catalog.Tool
	}
	var hits []hit
	for i := range s.cat.Tools {
		t := &s.cat.Tools[i]
		if (product != "" && t.Product != product) || (class != "" && t.Class != class) {
			continue
		}
		if s.opts.ReadOnly && t.Class != catalog.ClassRead {
			continue
		}
		name := strings.ToLower(t.Name + " " + strings.ReplaceAll(t.Path, "/", " ") + " " + splitWords(t.OperationID))
		text := strings.ToLower(t.Title + " " + t.Description)
		score := 0
		for _, w := range words {
			switch {
			case strings.Contains(name, w):
				score += 3
			case strings.Contains(text, w):
				score++
			}
		}
		if score > 0 || len(words) == 0 {
			hits = append(hits, hit{score, t})
		}
	}
	sort.SliceStable(hits, func(i, j int) bool { return hits[i].score > hits[j].score })
	if len(hits) > limit {
		hits = hits[:limit]
	}
	out := make([]map[string]any, 0, len(hits))
	for _, h := range hits {
		out = append(out, map[string]any{
			"tool": h.t.Name, "title": h.t.Title, "class": h.t.Class, "api": h.t.Method + " " + s.prods[h.t.Product].Prefix + h.t.Path,
			"scopes": h.t.Scopes, "served": s.tools[h.t.Name] != nil,
		})
	}
	note := ""
	if s.opts.Tools == "meta" {
		note = "Call describe_api for a tool's arguments, then call_api to run it."
	} else if len(s.opts.Products) > 0 {
		note = "Tools with served=false are not loaded in this session (--products); restart the server with their product to call them."
	}
	return jsonResult(map[string]any{"matches": out}, note)
}

func splitWords(s string) string {
	var b strings.Builder
	for i, r := range s {
		if i > 0 && r >= 'A' && r <= 'Z' {
			b.WriteByte(' ')
		}
		b.WriteRune(r)
	}
	return b.String()
}

func (s *Server) metaTools() []*tool {
	callClass := catalog.ClassBillable
	if s.opts.ReadOnly {
		callClass = catalog.ClassRead
	}
	return []*tool{
		s.searchTool(),
		{
			name:        "describe_api",
			title:       "Describe an Arianet API tool",
			description: "The full description and input schema of one API tool found with search_api.",
			schema:      schema(map[string]any{"tool": map[string]any{"type": "string"}}, "tool"),
			class:       catalog.ClassRead,
			run: func(s *Server, ctx context.Context, args map[string]any) *ToolResult {
				name, _ := args["tool"].(string)
				t := s.catalogTool(name)
				if t == nil {
					return errorResult("Unknown tool " + name + ": find it with search_api.")
				}
				return jsonResult(map[string]any{"tool": t.Name, "description": t.Description, "class": t.Class, "scopes": t.Scopes, "input_schema": t.InputSchema}, "")
			},
		},
		{
			name:  "call_api",
			title: "Call an Arianet API tool",
			description: "Run one API tool found with search_api with its arguments. The same rules as the tool itself apply: changes and " +
				"paid actions need the user's confirmation (confirm_token goes next to tool and arguments).",
			schema: schema(map[string]any{
				"tool":          map[string]any{"type": "string"},
				"arguments":     map[string]any{"type": "object"},
				"confirm_token": map[string]any{"type": "string", "description": "Only after the user approved the exact action the last answer showed: its token."},
			}, "tool"),
			class:       callClass,
			destructive: true,
			run: func(s *Server, ctx context.Context, args map[string]any) *ToolResult {
				name, _ := args["tool"].(string)
				t := s.catalogTool(name)
				if t == nil {
					return errorResult("Unknown tool " + name + ": find it with search_api.")
				}
				if s.opts.ReadOnly && t.Class != catalog.ClassRead {
					return errorResult(name + " changes state; this server runs read-only.")
				}
				inner, _ := args["arguments"].(map[string]any)
				if inner == nil {
					inner = map[string]any{}
				}
				if tok, ok := args[catalog.ArgConfirmToken]; ok {
					inner[catalog.ArgConfirmToken] = tok
				}
				return s.runGenerated(ctx, t, inner, false)
			},
		},
	}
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
