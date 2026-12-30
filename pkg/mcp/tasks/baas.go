package tasks

import (
	"archive/tar"
	"bytes"
	"compress/gzip"
	"context"
	"encoding/base64"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"path"
	"sort"
	"strconv"
	"strings"
	"time"

	"github.com/ariaservice/arianet-cli/pkg/mcp/catalog"
	"github.com/ariaservice/arianet-cli/pkg/mcp/engine"
)

// ─── create_baas_project ─────────────────────────────────────────────────────

// projectReadyWait bounds the wait for a new project's provisioning.
var projectReadyWait = 75 * time.Second

func createBaaSProject(e *engine.Engine) *engine.Tool {
	scopes, ok := scopesOf(e, "baas_createProject")
	if !ok {
		return nil
	}
	return &engine.Tool{
		Name:  "create_baas_project",
		Title: "Create a BaaS project",
		Description: "Create an Arianet BaaS project (Postgres database, REST API, auth, storage, functions, sites) and wait until it is ready. " +
			"It costs the plan's price (a free plan costs nothing) and is approved by the user in the Arianet panel. Answers the endpoint " +
			"and the public anon key; the service-role key is never given here (the user finds it in the panel).",
		Schema: schema(map[string]any{
			"name":         map[string]any{"type": "string", "pattern": "^[A-Za-z0-9_-]{1,64}$", "description": "1-64 English letters, digits, dashes or underscores."},
			"plan":         map[string]any{"type": "string", "description": "Plan code from baas_listPlans (default: the free plan)."},
			"workspace_id": map[string]any{"type": "integer"},
			"region":       regionProp,
		}, "name"),
		Class:   catalog.ClassBillable,
		Product: "baas",
		Scopes:  scopes,
		Run: func(ctx context.Context, args map[string]any) *engine.ToolResult {
			name := str(args, "name")
			if name == "" || len(name) > 64 || strings.Trim(name, "abcdefghijklmnopqrstuvwxyzABCDEFGHIJKLMNOPQRSTUVWXYZ0123456789_-") != "" {
				return engine.ErrorResult("name must be 1-64 English letters, digits, dashes or underscores.")
			}
			plans, err := e.Invoke(ctx, "baas_listPlans", regionArgs(args, map[string]any{}), "")
			if err != nil {
				return failed(e, "create_baas_project", err)
			}
			code := str(args, "plan")
			var plan map[string]any
			var codes []string
			for _, it := range list(plans) {
				m, _ := it.(map[string]any)
				c, _ := m["code"].(string)
				codes = append(codes, c)
				if (code != "" && c == code) || (code == "" && plan == nil && m["free"] == true) {
					plan = m
				}
			}
			if plan == nil {
				return engine.ErrorResult("Unknown plan " + strconv.Quote(code) + "; plans: " + strings.Join(codes, ", ") + ".")
			}
			code, _ = plan["code"].(string)
			// amount is the approval wire's price, in Toman by backend
			// contract (daily spend cap); amountRial is what people read.
			amount, ok := engine.PanelPrice(plan)
			amountRial, _ := engine.PanelPriceRial(plan)
			if !ok {
				return engine.ErrorResult("The price of plan " + code + " could not be read; the user can create the project in the panel (" + PanelURL + "/baas).")
			}
			planName := firstStr(plan["name_fa"], plan["name"], code)
			region := str(args, "region")
			where := ""
			if region != "" {
				where = " در منطقهٔ " + region
			}
			priceEn := "free"
			if amount > 0 {
				priceEn = rial(amountRial) + " a month"
			}
			body := map[string]any{"name": name, "plan": code}
			if ws, ok := intArg(args, "workspace_id"); ok && ws > 0 {
				body["workspace_id"] = ws
			}
			c := engine.Confirmation{
				Tool:       "create_baas_project",
				Class:      catalog.ClassBillable,
				Action:     fmt.Sprintf("create_baas_project: POST %s/baas/v1/projects\nname: %s\nplan: %s\nregion: %s", e.Caller().BaseURL(), name, code, firstStr(region, "default")),
				Price:      "plan " + code + ": " + priceEn,
				Title:      "ساخت پروژهٔ BaaS «" + name + "»",
				Summary:    "یک پروژهٔ BaaS (پایگاه داده، احراز هویت، فضای ذخیره‌سازی، توابع و سایت) با نام «" + name + "» و طرح «" + planName + "»" + where + " ساخته می‌شود. هزینه: " + faRial(amountRial) + " در ماه.",
				Amount:     &amount,
				AmountRial: &amountRial,
			}
			ok, key, res := approve(ctx, e, c, args)
			if !ok {
				return res
			}
			created, err := e.Invoke(ctx, "baas_createProject", regionArgs(args, map[string]any{"body": body}), key)
			if err != nil {
				return failed(e, "create_baas_project", err)
			}
			pid := digStr(created, "data.id")
			if pid == "" {
				return engine.ErrorResult("The project was ordered but the API answered no id; see the panel: " + PanelURL + "/baas")
			}
			proj, ready := waitProject(ctx, e, args, pid)
			out := map[string]any{
				"project_id": pid, "name": name, "plan": code, "price": priceEn, "ready": ready,
				"endpoint": dig(proj, "endpoint"), "region": dig(proj, "region"), "state": dig(proj, "state"),
				"panel_url": projectLink(pid),
			}
			note := "The service-role key is never shown to assistants: the user copies it from the panel (" + projectLink(pid) + ") when a server needs it."
			if ready {
				if anon := anonKey(ctx, e, args, pid); anon != "" {
					out["anon_key"] = anon
				} else {
					out["anon_key"] = "see the panel (" + projectLink(pid) + "): this connection cannot read keys"
				}
			} else {
				note = "The project is still being provisioned; check it with baas_getProject or deploy_status. " + note
			}
			out["next"] = "Call get_project_brief {project: " + pid + "} before writing code; deploy with deploy_site."
			return engine.JSONResult(out, note)
		},
	}
}

func firstStr(vals ...any) string {
	for _, v := range vals {
		if s, ok := v.(string); ok && strings.TrimSpace(s) != "" {
			return s
		}
	}
	return ""
}

// waitProject reads the project until it is ready (bounded).
func waitProject(ctx context.Context, e *engine.Engine, args map[string]any, pid string) (map[string]any, bool) {
	ctx, cancel := context.WithTimeout(ctx, projectReadyWait)
	defer cancel()
	var last map[string]any
	for {
		v, err := e.Invoke(ctx, "baas_getProject", regionArgs(args, map[string]any{"id": pid}), "")
		if err == nil {
			last, _ = dig(v, "data").(map[string]any)
			state := strings.ToLower(fmt.Sprint(last["state"]))
			if (state == "active" || state == "ready" || state == "running") && last["running_action"] == nil {
				return last, true
			}
			if state == "failed" || state == "error" {
				return last, false
			}
		}
		select {
		case <-ctx.Done():
			return last, false
		case <-time.After(pollEvery):
		}
	}
}

// anonKey is the project's public anon key, when the connection may read
// keys ("" otherwise).
func anonKey(ctx context.Context, e *engine.Engine, args map[string]any, pid string) string {
	v, err := e.Invoke(ctx, "baas_revealProjectKey", regionArgs(args, map[string]any{"id": pid, "kind": "anon"}), "")
	if err != nil {
		return ""
	}
	if digStr(v, "data.kind") != "anon" {
		return ""
	}
	return digStr(v, "data.key")
}

// ─── run_baas_migrations ─────────────────────────────────────────────────────

func runBaaSMigrations(e *engine.Engine) *engine.Tool {
	scopes, ok := scopesOf(e, "baas_pushProjectMigrations")
	if !ok {
		return nil
	}
	return &engine.Tool{
		Name:  "run_baas_migrations",
		Title: "Run database migrations on a BaaS project",
		Description: "Apply SQL migration files to a BaaS project's database, the ones not applied yet, all in one transaction. dry_run (the default) " +
			"checks them and applies nothing; dry_run false changes the database and needs the user's confirmation. In a Git-connected project " +
			"prefer committing the files to arianet/migrations and pushing.",
		Schema: schema(map[string]any{
			"project": projectProp,
			"migrations": map[string]any{"type": "array", "minItems": 1, "maxItems": 200, "items": map[string]any{
				"type": "object", "required": []string{"name", "sql"},
				"properties": map[string]any{
					"name": map[string]any{"type": "string", "description": "File name, e.g. 20261130120000_create_todos.sql (applied in name order)."},
					"sql":  map[string]any{"type": "string"},
				},
			}},
			"dry_run": map[string]any{"type": "boolean", "default": true, "description": "True (default): check only, change nothing."},
			"region":  regionProp,
		}, "project", "migrations"),
		Class:       catalog.ClassDestructive,
		Destructive: true,
		Product:     "baas",
		Scopes:      scopes,
		Run: func(ctx context.Context, args map[string]any) *engine.ToolResult {
			pid := id(args, "project")
			if pid == "" {
				return engine.ErrorResult("project must be a BaaS project id.")
			}
			raw, _ := args["migrations"].([]any)
			if len(raw) == 0 {
				return engine.ErrorResult("migrations must hold at least one {name, sql}.")
			}
			var names []string
			migs := make([]any, 0, len(raw))
			for _, m := range raw {
				mm, _ := m.(map[string]any)
				n, sql := str(mm, "name"), fmt.Sprint(mm["sql"])
				if n == "" || strings.TrimSpace(sql) == "" || mm["sql"] == nil {
					return engine.ErrorResult("every migration needs a name and its sql.")
				}
				names = append(names, n)
				migs = append(migs, map[string]any{"name": n, "sql": sql})
			}
			dry := boolArg(args, "dry_run", true)
			body := map[string]any{"migrations": migs, "dry_run": dry}
			key := ""
			if !dry {
				c := engine.Confirmation{
					Tool:        "run_baas_migrations",
					Class:       catalog.ClassDestructive,
					Destructive: true,
					Action: fmt.Sprintf("run_baas_migrations: POST %s/baas/v1/projects/%s/migrations (applied for real)\nmigrations: %s",
						e.Caller().BaseURL(), pid, strings.Join(names, ", ")),
					Title:   "اجرای مایگریشن روی پایگاه دادهٔ پروژهٔ " + pid,
					Summary: "این مایگریشن‌ها روی پایگاه دادهٔ پروژه اجرا می‌شوند و ساختار یا داده را تغییر می‌دهند: " + strings.Join(names, "، "),
				}
				var ok bool
				var res *engine.ToolResult
				ok, key, res = approve(ctx, e, c, args)
				if !ok {
					return res
				}
			}
			v, err := e.Invoke(ctx, "baas_pushProjectMigrations", regionArgs(args, map[string]any{"id": pid, "body": body}), key)
			if err != nil {
				return failed(e, "run_baas_migrations", err)
			}
			v, _ = engine.Redact(v)
			note := "Applied."
			if dry {
				note = "Dry run: nothing was changed. To apply, call again with dry_run false (the user confirms it)."
			}
			return engine.JSONResult(map[string]any{"project_id": pid, "dry_run": dry, "result": dig(v, "data")}, note)
		},
	}
}

// ─── deploy_site ─────────────────────────────────────────────────────────────

// MaxSiteBytes bounds the files of one deploy_site upload (decoded).
const MaxSiteBytes = 10 << 20

// maxSiteFiles bounds their number.
const maxSiteFiles = 2000

func deploySite(e *engine.Engine) *engine.Tool {
	scopes, ok := scopesOf(e, "baas_createSiteDeployment")
	if !ok {
		return nil
	}
	if gs, ok := scopesOf(e, "baas_connectGit"); ok {
		scopes = append(scopes, gs...)
	}
	return &engine.Tool{
		Name:  "deploy_site",
		Title: "Deploy a site to a BaaS project",
		Description: "Deploy a website (and, from Git, the backend: migrations, functions, config.toml) to an Arianet BaaS project. " +
			"git {repo: \"owner/name\", branch}: connects the repository once (GitHub needs the Arianet GitHub App installed by the user; the " +
			"answer gives the link when it is missing) and deploys the branch; afterwards every push deploys by itself. Prefer git when the user " +
			"works in a repository; when the repository is empty or lacks the Arianet layout the user is asked to add the template (the " +
			"answer lists its paths: follow that layout). files {path: content}: uploads built files (text, or {\"base64\": \"...\"} for " +
			"binary; at most 10 MB) as a new live deployment of the site; it answers success only once the deployment is ready and live.",
		Schema: schema(map[string]any{
			"project": projectProp,
			"git": map[string]any{"type": "object", "properties": map[string]any{
				"repo":            map[string]any{"type": "string", "description": "owner/name."},
				"branch":          map[string]any{"type": "string", "description": "Production branch (default: the repository's default)."},
				"provider":        map[string]any{"type": "string", "enum": []string{"github", "gitlab"}, "description": "Default github."},
				"root_dir":        map[string]any{"type": "string"},
				"build_command":   map[string]any{"type": "string"},
				"output_dir":      map[string]any{"type": "string"},
				"install_command": map[string]any{"type": "string"},
				"template": map[string]any{"type": "string", "enum": []string{"ask", "skip"}, "description": "The Arianet repository " +
					"template (arianet/config.toml, arianet/migrations, arianet/functions/hello, arianet/README.md, a site root): when the " +
					"repository is empty or has no arianet/ directory the tool asks the user to add its missing files (a commit to their " +
					"repository; existing files are never touched). ask (default) or skip (connect without it, after the user said no)."},
			}, "required": []string{"repo"}},
			"files": map[string]any{"type": "object", "description": "path -> file content (a string), or {\"base64\": \"...\"}.",
				"additionalProperties": map[string]any{"anyOf": []any{map[string]any{"type": "string"}, map[string]any{"type": "object", "properties": map[string]any{"base64": map[string]any{"type": "string"}}}}}},
			"site":         map[string]any{"type": "string", "pattern": "^[a-z0-9][a-z0-9-]{1,38}[a-z0-9]$", "description": "Site name (its hostname label). Default: the connected or only site, else from the project name."},
			"spa_fallback": map[string]any{"type": "boolean", "description": "Serve index.html for unknown paths (single-page apps); for a new site."},
			"region":       regionProp,
		}, "project"),
		Class:   catalog.ClassWrite,
		Product: "baas",
		Scopes:  scopes,
		Run: func(ctx context.Context, args map[string]any) *engine.ToolResult {
			pid := id(args, "project")
			if pid == "" {
				return engine.ErrorResult("project must be a BaaS project id.")
			}
			g, hasGit := args["git"].(map[string]any)
			files, hasFiles := args["files"].(map[string]any)
			switch {
			case hasGit && hasFiles:
				return engine.ErrorResult("Give git or files, not both.")
			case hasGit:
				return deployGit(ctx, e, args, pid, g)
			case hasFiles:
				return deployFiles(ctx, e, args, pid, files)
			}
			return engine.ErrorResult("Give git {repo, branch} (preferred when the user works in a repository) or files {path: content}.")
		},
	}
}

func deployGit(ctx context.Context, e *engine.Engine, args map[string]any, pid string, g map[string]any) *engine.ToolResult {
	repo := strings.Trim(str(g, "repo"), "/")
	repo = strings.TrimSuffix(strings.TrimPrefix(strings.TrimPrefix(repo, "https://github.com/"), "https://gitlab.com/"), ".git")
	if strings.Count(repo, "/") < 1 || strings.ContainsAny(repo, " ?#") {
		return engine.ErrorResult("git.repo must be owner/name.")
	}
	branch := str(g, "branch")
	provider := firstStr(str(g, "provider"), "github")
	gitLink := projectLink(pid) + "/git"

	cur, err := e.Invoke(ctx, "baas_getGit", regionArgs(args, map[string]any{"id": pid}), "")
	if err != nil {
		return failed(e, "deploy_site", err)
	}
	conn, _ := dig(cur, "data").(map[string]any)
	connected := conn != nil && strings.EqualFold(fmt.Sprint(conn["repo"]), repo)
	var template any // the template's plan or result, for the answer

	if connected && str(g, "template") != "skip" {
		// The connected repository may still lack the layout (#1497).
		if plan, err := e.Direct(ctx, "baas", str(args, "region"), http.MethodGet, "/projects/"+pid+"/git/template", nil, nil); err == nil {
			t := dig(plan, "template")
			if needsTemplate(t) {
				res := askTemplate(ctx, e, args, repo, t, func() (any, error) {
					return e.Direct(ctx, "baas", str(args, "region"), http.MethodPost, "/projects/"+pid+"/git/template", nil, map[string]any{})
				})
				if res.result != nil {
					return res.result
				}
				template = res.applied
			}
		}
	}

	if !connected {
		if conn != nil {
			return engine.ErrorResult(fmt.Sprintf("The project is connected to %v; moving it to %s is done in the panel (%s).", conn["repo"], repo, gitLink))
		}
		acct, installURL, res := gitAccount(ctx, e, args, pid, provider)
		if res != nil {
			return res
		}
		site := map[string]any{"name": firstStr(str(args, "site"), siteNameFrom(repo))}
		for _, k := range []string{"build_command", "output_dir", "install_command"} {
			if v := str(g, k); v != "" {
				site[k] = v
			}
		}
		det, derr := e.Direct(ctx, "baas", str(args, "region"), http.MethodGet, "/projects/"+pid+"/git/accounts/"+acct+"/detect",
			url.Values{"repo": {repo}, "branch": {branch}, "root_dir": {str(g, "root_dir")}}, nil)
		if t := dig(det, "template"); derr == nil && str(g, "template") != "skip" && needsTemplate(t) {
			res := askTemplate(ctx, e, args, repo, t, func() (any, error) {
				return e.Direct(ctx, "baas", str(args, "region"), http.MethodPost, "/projects/"+pid+"/git/accounts/"+acct+"/template", nil,
					map[string]any{"repo": repo, "branch": branch, "root_dir": str(g, "root_dir")})
			})
			if res.result != nil {
				return res.result
			}
			template = res.applied
			// The template may have added the site's index.html: read again.
			det, derr = e.Direct(ctx, "baas", str(args, "region"), http.MethodGet, "/projects/"+pid+"/git/accounts/"+acct+"/detect",
				url.Values{"repo": {repo}, "branch": {branch}, "root_dir": {str(g, "root_dir")}}, nil)
		}
		if derr == nil {
			for _, k := range []string{"build_command", "output_dir", "install_command"} {
				if _, set := site[k]; !set {
					if v := digStr(det, k); v != "" {
						site[k] = v
					}
				}
			}
			if pm := digStr(det, "package_manager"); pm == "npm" || pm == "pnpm" || pm == "yarn" {
				site["package_manager"] = pm
			}
			if n := digStr(det, "site_name"); n != "" && str(args, "site") == "" {
				site["name"] = n
			}
		}
		an, _ := strconv.ParseInt(acct, 10, 64)
		body := map[string]any{"provider": provider, "repo": repo, "git_account_id": an, "site": site}
		if branch != "" {
			body["production_branch"] = branch
		}
		if rd := str(g, "root_dir"); rd != "" {
			body["root_dir"] = rd
		}
		if _, err := e.Invoke(ctx, "baas_connectGit", regionArgs(args, map[string]any{"id": pid, "body": body}), ""); err != nil {
			if st, code := apiCode(err); st == 422 && code == "repository_permission" {
				msg := "The Arianet GitHub App cannot reach " + repo + ": the user must install it on that repository (and have admin or maintain on it)"
				if installURL != "" {
					msg += ": " + installURL
				}
				return engine.ErrorResult(msg + ". Then call deploy_site again. Or connect it in the panel: " + gitLink)
			}
			return failed(e, "deploy_site", err)
		}
	}
	dbody := map[string]any{}
	if branch != "" {
		dbody["branch"] = branch
	}
	v, err := e.Invoke(ctx, "baas_createGitDeployment", regionArgs(args, map[string]any{"id": pid, "body": dbody}), "")
	if err != nil {
		return failed(e, "deploy_site", err)
	}
	d, _ := dig(v, "data").(map[string]any)
	out := map[string]any{"project_id": pid, "repo": repo, "connected_now": !connected, "deployment": d, "panel_url": gitLink}
	note := "Deploying from Git (queued, NOT live yet). Follow it with deploy_status {project: " + pid + ", deployment: " + fmt.Sprint(dig(d, "id")) +
		"} until it is ready, and get_logs; tell the user it is deployed only then. From now on every push to the production branch deploys by itself."
	if template != nil {
		out["template"] = template
		out["layout"] = dig(template, "layout")
		note += " The Arianet template was added to the repository (files in template.add): keep that layout when you write code " +
			"(arianet/migrations/*.sql, arianet/functions/<name>/index.ts, arianet/config.toml, the site at the root or a build's output)."
	}
	if now, err := e.Invoke(ctx, "baas_getGit", regionArgs(args, map[string]any{"id": pid}), ""); err == nil && dig(now, "data.site") == nil {
		out["warning"] = "The connection has no site: this deployment builds no website."
		note += " WARNING: the connection has no site, so no website is built; link one in the panel (" + gitLink + ")."
	}
	return engine.JSONResult(out, note)
}

// needsTemplate: the plan says the repository is empty or lacks the
// Arianet layout and the template has files to add.
func needsTemplate(t any) bool {
	needed, _ := dig(t, "needed").(bool)
	return needed && len(list(map[string]any{"data": dig(t, "add")})) > 0
}

type templateAnswer struct {
	result  *engine.ToolResult // ask the user (or a failure): answer with it
	applied any                // the applied template's plan
}

// askTemplate asks the user (TierConfirm: a commit to their repository is a
// write) to add the template's missing files; apply commits them once
// they agreed.
func askTemplate(ctx context.Context, e *engine.Engine, args map[string]any, repo string, t any, apply func() (any, error)) templateAnswer {
	var add, keep []string
	for _, p := range list(map[string]any{"data": dig(t, "add")}) {
		add = append(add, fmt.Sprint(p))
	}
	for _, p := range list(map[string]any{"data": dig(t, "keep")}) {
		keep = append(keep, fmt.Sprint(p))
	}
	action := "Your repository " + repo + " needs the Arianet template so that pushes deploy a site and a backend. These files will be " +
		"committed straight onto its branch " + digStr(t, "branch") + " (nothing existing is changed):\n  " + strings.Join(add, "\n  ")
	if len(keep) > 0 {
		action += "\nKept as they are: " + strings.Join(keep, ", ")
	}
	c := engine.Confirmation{Tool: "deploy_site", Class: catalog.ClassWrite, Action: action, Tier: engine.TierConfirm,
		Title: "افزودن قالب آریانت به مخزن", Summary: "فایل‌های قالب آریانت به مخزن " + repo + " اضافه می‌شود: " + strings.Join(add, "، "),
		Note: "If the user says no, call deploy_site again with the same arguments plus git.template = \"skip\" (it connects without the template)."}
	ok, _, res := e.Approve(ctx, c, args)
	if !ok {
		return templateAnswer{result: res}
	}
	v, err := apply()
	if err != nil {
		if st, code := apiCode(err); st == 422 && code == "repository_write_permission" {
			r := engine.ErrorResult("The template could not be added: Arianet may not write to " + repo + " (GitHub: the user must accept " +
				"the Arianet GitHub App's updated permission Contents: read and write). Nothing was connected. Call deploy_site again with " +
				"git.template = \"skip\" to connect without it, or let the user add the files themselves.")
			return templateAnswer{result: r}
		}
		return templateAnswer{result: failed(e, "deploy_site", err)}
	}
	return templateAnswer{applied: dig(v, "template")}
}

// gitAccount is the user's linked identity of provider in the project's
// account, or the answer telling them to link one.
func gitAccount(ctx context.Context, e *engine.Engine, args map[string]any, pid, provider string) (string, string, *engine.ToolResult) {
	region := str(args, "region")
	installURL, linkURL := "", ""
	if pv, err := e.Direct(ctx, "baas", region, http.MethodGet, "/projects/"+pid+"/git/providers", nil, nil); err == nil {
		for _, p := range list(map[string]any{"data": dig(pv, "providers")}) {
			m, _ := p.(map[string]any)
			if m["provider"] == provider {
				installURL, _ = m["install_url"].(string)
				linkURL, _ = m["link_url"].(string)
			}
		}
	}
	v, err := e.Direct(ctx, "baas", region, http.MethodGet, "/projects/"+pid+"/git/accounts", nil, nil)
	if err != nil {
		return "", installURL, failed(e, "deploy_site", err)
	}
	stale := false
	for _, a := range list(map[string]any{"data": dig(v, "accounts")}) {
		m, _ := a.(map[string]any)
		if m["provider"] != provider {
			continue
		}
		if m["status"] == "needs_reauth" {
			stale = true
			continue
		}
		return digStr(m, "id"), installURL, nil
	}
	return "", installURL, linkRequired(pid, provider, linkURL, installURL, stale)
}

// gitLinkURL is the panel page that links the user's git host identity in
// one click (#1507): the region's link_url when it gives one.
func gitLinkURL(pid, provider, given string) string {
	if given != "" {
		return given
	}
	return projectLink(pid) + "/git?link=" + url.QueryEscape(provider)
}

// linkRequired is the answer when the user's Arianet account is not linked
// to their git host (#1507): one link to show, then the same call again.
// Never a repository made by hand.
func linkRequired(pid, provider, linkURL, installURL string, reauth bool) *engine.ToolResult {
	name := map[string]string{"github": "GitHub", "gitlab": "GitLab"}[provider]
	if name == "" {
		name = provider
	}
	link := gitLinkURL(pid, provider, linkURL)
	why := "is not linked to " + name + " yet"
	if reauth {
		why = "must approve its " + name + " link again"
	}
	msg := "ACTION REQUIRED, show this to the user: their Arianet account " + why + ". Give them this link as a clickable link: " + link +
		" . It opens their Arianet panel; they click «اتصال با " + name + "», approve Arianet on " + name +
		" and come back (one click, nothing else to do). Ask them to tell you when done, then call this tool again with the same arguments. " +
		"Do not ask the user to create a repository or copy anything by hand."
	res := engine.TextResult(msg)
	res.StructuredContent = map[string]any{"action_required": "link_git_account", "provider": provider, "link_url": link,
		"panel_url": projectLink(pid) + "/git", "install_url": installURL, "retry": "call the same tool again after the user approved"}
	return res
}

func siteNameFrom(s string) string {
	s = strings.ToLower(path.Base(s))
	var b strings.Builder
	for _, r := range s {
		switch {
		case r >= 'a' && r <= 'z', r >= '0' && r <= '9':
			b.WriteRune(r)
		case r == '-' || r == '_' || r == '.' || r == ' ':
			b.WriteByte('-')
		}
	}
	n := strings.Trim(b.String(), "-")
	if len(n) > 40 {
		n = strings.Trim(n[:40], "-")
	}
	for len(n) < 3 {
		n += "-site"
		n = strings.Trim(n, "-")
	}
	return n
}

func deployFiles(ctx context.Context, e *engine.Engine, args map[string]any, pid string, files map[string]any) *engine.ToolResult {
	archive, count, err := packFiles(files)
	if err != nil {
		return engine.ErrorResult("files: " + err.Error())
	}
	region := str(args, "region")
	site := str(args, "site")
	if site == "" {
		sites, err := e.Invoke(ctx, "baas_listSites", regionArgs(args, map[string]any{"id": pid}), "")
		if err != nil {
			return failed(e, "deploy_site", err)
		}
		if l := list(sites); len(l) == 1 {
			site = digStr(l[0], "name")
		} else if len(l) > 1 {
			var names []string
			for _, s := range l {
				names = append(names, digStr(s, "name"))
			}
			return engine.ErrorResult("The project has several sites (" + strings.Join(names, ", ") + "): name one with site.")
		}
	}
	if site == "" {
		p, err := e.Invoke(ctx, "baas_getProject", regionArgs(args, map[string]any{"id": pid}), "")
		if err != nil {
			return failed(e, "deploy_site", err)
		}
		site = siteNameFrom(digStr(p, "data.name"))
	}
	if _, err := e.Invoke(ctx, "baas_getSite", regionArgs(args, map[string]any{"id": pid, "site": site}), ""); err != nil {
		if st, _ := apiCode(err); st != 404 {
			return failed(e, "deploy_site", err)
		}
		body := map[string]any{"name": site, "spa_fallback": boolArg(args, "spa_fallback", true)}
		if _, err := e.Invoke(ctx, "baas_createSite", regionArgs(args, map[string]any{"id": pid, "body": body}), ""); err != nil {
			return failed(e, "deploy_site", err)
		}
	}
	v, err := e.Invoke(ctx, "baas_createSiteDeployment", regionArgs(args, map[string]any{"id": pid, "site": site, "body": map[string]any{"source": "cli"}}), "")
	if err != nil {
		return failed(e, "deploy_site", err)
	}
	dep := digStr(v, "data.deployment.id")
	upURL := digStr(v, "data.upload.url")
	if dep == "" || upURL == "" {
		return engine.ErrorResult("The API did not answer an upload URL.")
	}
	if max, ok := engine.AsInt(dig(v, "data.upload.max_bytes")); ok && max > 0 && len(archive) > max {
		return engine.ErrorResult(fmt.Sprintf("The site is %d bytes packed, over the plan's %d.", len(archive), max))
	}
	if max, ok := engine.AsInt(dig(v, "data.upload.max_files")); ok && max > 0 && count > max {
		return engine.ErrorResult(fmt.Sprintf("The site has %d files, over the plan's %d.", count, max))
	}
	depPath := "/projects/" + pid + "/sites/" + site + "/deployments/" + dep
	// Never leave an empty deployment behind (#1497: #24/#25 stayed
	// "uploading" with 0 files while the assistant reported success).
	abandon := func(why string) *engine.ToolResult {
		_, _ = e.Direct(context.WithoutCancel(ctx), "baas", region, http.MethodDelete, depPath, nil, nil)
		return engine.ErrorResult("NOT deployed: " + why + " Nothing changed on the site; do not tell the user it is deployed.")
	}
	if err := upload(ctx, upURL, firstStr(digStr(v, "data.upload.method"), http.MethodPut), dig(v, "data.upload.headers"), archive); err != nil {
		// The project's endpoint may be unreachable from here (the hosted
		// server abroad): the same archive through the API instead.
		if len(archive) > maxRelayArchive {
			return abandon("the upload failed (" + err.Error() + ") and the site is too large to send through the API (" +
				strconv.Itoa(len(archive)) + " bytes packed). Deploy it from Git instead.")
		}
		if _, aerr := e.Direct(ctx, "baas", region, http.MethodPut, depPath+"/archive", nil,
			map[string]any{"archive_base64": base64.StdEncoding.EncodeToString(archive)}); aerr != nil {
			return abandon("the upload failed (" + err.Error() + "; through the API: " + aerr.Error() + ").")
		}
	}
	fin, err := e.Invoke(ctx, "baas_finalizeSiteDeployment", regionArgs(args, map[string]any{"id": pid, "site": site, "deployment": dep, "body": map[string]any{"promote": true}}), "")
	if err != nil {
		if st, code := apiCode(err); st == 409 && code == "deployment_held" {
			return engine.ErrorResult("NOT live: the deployment is held for review by Arianet support (deployment_held); it goes live once " +
				"released. Tell the user exactly this.")
		}
		res := failed(e, "deploy_site", err)
		res.IsError = true
		return res
	}
	if live, _ := dig(fin, "data.live").(bool); digStr(fin, "data.status") != "ready" || !live {
		return engine.ErrorResult(fmt.Sprintf("NOT confirmed live: deployment %s is %q and not the live one. Check with deploy_status "+
			"before telling the user anything.", dep, digStr(fin, "data.status")))
	}
	st, _ := e.Invoke(ctx, "baas_getSite", regionArgs(args, map[string]any{"id": pid, "site": site}), "")
	return engine.JSONResult(map[string]any{
		"project_id": pid, "site": site, "url": dig(st, "data.url"), "deployment_id": dep, "files": count, "bytes": len(archive),
		"deployment": dig(fin, "data"),
	}, "Deployed and live (the deployment is ready and the site serves it). Roll back with rollback_site if needed.")
}

// maxRelayArchive bounds an archive sent through the API (base64 in JSON
// over the region link, which carries 1 MiB).
const maxRelayArchive = 700 << 10

// packFiles turns {path: content} into a .tar.gz.
func packFiles(files map[string]any) ([]byte, int, error) {
	if len(files) == 0 {
		return nil, 0, fmt.Errorf("no files")
	}
	if len(files) > maxSiteFiles {
		return nil, 0, fmt.Errorf("%d files, at most %d", len(files), maxSiteFiles)
	}
	names := make([]string, 0, len(files))
	for n := range files {
		names = append(names, n)
	}
	sort.Strings(names)
	var buf bytes.Buffer
	gz := gzip.NewWriter(&buf)
	tw := tar.NewWriter(gz)
	total := 0
	now := time.Now()
	hasIndex := false
	for _, n := range names {
		clean := path.Clean("/" + strings.ReplaceAll(n, "\\", "/"))[1:]
		if clean == "" || clean == "." || strings.HasPrefix(clean, "..") || strings.Contains(n, "..") {
			return nil, 0, fmt.Errorf("invalid path %q", n)
		}
		var data []byte
		switch v := files[n].(type) {
		case string:
			data = []byte(v)
		case map[string]any:
			b64, _ := v["base64"].(string)
			d, err := base64.StdEncoding.DecodeString(strings.TrimSpace(b64))
			if err != nil {
				return nil, 0, fmt.Errorf("%s: invalid base64", n)
			}
			data = d
		default:
			return nil, 0, fmt.Errorf("%s: a file is a string or {\"base64\": \"...\"}", n)
		}
		total += len(data)
		if total > MaxSiteBytes {
			return nil, 0, fmt.Errorf("more than %d MB", MaxSiteBytes>>20)
		}
		if clean == "index.html" {
			hasIndex = true
		}
		if err := tw.WriteHeader(&tar.Header{Name: clean, Mode: 0o644, Size: int64(len(data)), ModTime: now, Typeflag: tar.TypeReg}); err != nil {
			return nil, 0, err
		}
		if _, err := tw.Write(data); err != nil {
			return nil, 0, err
		}
	}
	if !hasIndex {
		return nil, 0, fmt.Errorf("a site needs index.html at its root")
	}
	if err := tw.Close(); err != nil {
		return nil, 0, err
	}
	if err := gz.Close(); err != nil {
		return nil, 0, err
	}
	return buf.Bytes(), len(names), nil
}

func upload(ctx context.Context, target, method string, headers any, archive []byte) error {
	u, err := url.Parse(target)
	if err != nil || (u.Scheme != "https" && !(allowPlainHTTP && u.Scheme == "http")) || u.Host == "" {
		return fmt.Errorf("the upload URL is not https")
	}
	req, err := http.NewRequestWithContext(ctx, method, target, bytes.NewReader(archive))
	if err != nil {
		return err
	}
	req.ContentLength = int64(len(archive))
	req.Header.Set("Content-Type", "application/gzip")
	if h, ok := headers.(map[string]any); ok {
		for k, v := range h {
			req.Header.Set(k, fmt.Sprint(v))
		}
	}
	resp, err := HTTPClient.Do(req)
	if err != nil {
		return fmt.Errorf("upload: %w", err)
	}
	body, _ := io.ReadAll(io.LimitReader(resp.Body, 16<<10))
	_ = resp.Body.Close()
	if resp.StatusCode >= 300 {
		return fmt.Errorf("upload answered HTTP %d: %s", resp.StatusCode, strings.TrimSpace(string(body)))
	}
	return nil
}

// ─── deploy_status / get_logs ───────────────────────────────────────────────

func readScopes(e *engine.Engine) []string {
	s, _ := scopesOf(e, "baas_getProject")
	return s
}

func deployStatus(e *engine.Engine) *engine.Tool {
	if e.CatalogTool("baas_listGitDeployments") == nil {
		return nil
	}
	return &engine.Tool{
		Name:  "deploy_status",
		Title: "Status of a BaaS project's deployments",
		Description: "The state of a BaaS project's deployments: one Git deployment with its steps (deployment id), or the latest Git deployments " +
			"and every site's live deployment.",
		Schema: schema(map[string]any{
			"project":    projectProp,
			"deployment": map[string]any{"type": "string", "pattern": "^[0-9]+$", "description": "A Git deployment id (from deploy_site or the list)."},
			"region":     regionProp,
		}, "project"),
		Class:   catalog.ClassRead,
		Product: "baas",
		Scopes:  readScopes(e),
		Run: func(ctx context.Context, args map[string]any) *engine.ToolResult {
			pid := id(args, "project")
			if pid == "" {
				return engine.ErrorResult("project must be a BaaS project id.")
			}
			if dep := id(args, "deployment"); dep != "" {
				v, err := e.Invoke(ctx, "baas_getGitDeployment", regionArgs(args, map[string]any{"id": pid, "deployment": dep}), "")
				if err != nil {
					return failed(e, "deploy_status", err)
				}
				v, _ = engine.Redact(v)
				d := dig(v, "data")
				out := map[string]any{"project_id": pid, "deployment": d}
				switch strings.ToLower(digStr(d, "status")) {
				case "ready":
					// The site's address, only when it is live (#1497).
					if live, _ := dig(d, "steps.site.live").(bool); live {
						out["site_url"] = dig(d, "steps.site.url")
					} else if u := digStr(d, "preview_url"); u != "" {
						out["preview_url"] = u
					}
				case "failed":
					out["failed_step"] = firstOf(dig(d, "stage"), dig(d, "error_code"))
					out["log_excerpt"] = logTail(ctx, e, args, pid, dep, 3000)
				}
				return engine.JSONResult(out, statusNote(d, pid, dep))
			}
			out := map[string]any{"project_id": pid}
			if v, err := e.Invoke(ctx, "baas_listGitDeployments", regionArgs(args, map[string]any{"id": pid}), ""); err == nil {
				l := list(v)
				if len(l) > 5 {
					l = l[:5]
				}
				out["git_deployments"] = l
			} else if st, _ := apiCode(err); st != 404 && st != 503 {
				out["git_deployments_error"] = err.Error()
			}
			if v, err := e.Invoke(ctx, "baas_listSites", regionArgs(args, map[string]any{"id": pid}), ""); err == nil {
				var sites []map[string]any
				for _, s := range list(v) {
					sites = append(sites, map[string]any{"name": dig(s, "name"), "url": dig(s, "url"), "live_deployment": dig(s, "live_deployment")})
				}
				out["sites"] = sites
			}
			return engine.JSONResult(out, "Details of one Git deployment: deploy_status with deployment; its build log: get_logs with deployment.")
		},
	}
}

func statusNote(d any, pid, dep string) string {
	st := strings.ToLower(digStr(d, "status"))
	switch st {
	case "queued", "running", "building", "pending", "deploying":
		return "Still running: ask again in a little while, or read the log with get_logs {project: " + pid + ", deployment: " + dep + "}."
	case "failed", "error", "canceled", "superseded":
		return "It did not finish (" + digStr(d, "error_code") + "): log_excerpt has the end of its log (more with get_logs {project: " + pid +
			", deployment: " + dep + "}). Fix the cause, write the files again, and do not tell the user it is published."
	case "ready":
		if w := list(map[string]any{"data": dig(d, "warnings")}); len(w) > 0 {
			return "Ready WITH WARNINGS (tell the user; do not call it a successful site deploy): " + digStr(w[0], "message")
		}
		if digStr(d, "site") == "" {
			return "Ready, but this deployment built no website (the connection has no site)."
		}
		if u := digStr(d, "steps.site.url"); u != "" {
			return "Ready and live at " + u + "."
		}
		return "Ready."
	}
	return ""
}

func getLogs(e *engine.Engine) *engine.Tool {
	if e.CatalogTool("baas_getProjectLogs") == nil {
		return nil
	}
	return &engine.Tool{
		Name:  "get_logs",
		Title: "Logs of a BaaS project",
		Description: "A Git deployment's build log (deployment, from offset), or the project's request logs of the last 7 days (gateway, auth, " +
			"storage, rest, sql, functions, realtime), newest first, filtered by source, level, status and time.",
		Schema: schema(map[string]any{
			"project":    projectProp,
			"deployment": map[string]any{"type": "string", "pattern": "^[0-9]+$", "description": "A Git deployment id: its build log."},
			"offset":     map[string]any{"type": "integer", "minimum": 0, "description": "Build log: read from here (next_offset of the last answer)."},
			"source":     map[string]any{"type": "string", "description": "Request logs: comma-separated gateway, auth, storage, rest, sql, functions, realtime."},
			"level":      map[string]any{"type": "string", "enum": []string{"error", "warning", "info"}},
			"status":     map[string]any{"type": "integer", "minimum": 2, "maximum": 599},
			"from":       map[string]any{"type": "string", "format": "date-time"},
			"limit":      map[string]any{"type": "integer", "minimum": 1, "maximum": 200, "description": "Default 50."},
			"region":     regionProp,
		}, "project"),
		Class:   catalog.ClassRead,
		Product: "baas",
		Scopes:  readScopes(e),
		Run: func(ctx context.Context, args map[string]any) *engine.ToolResult {
			pid := id(args, "project")
			if pid == "" {
				return engine.ErrorResult("project must be a BaaS project id.")
			}
			if dep := id(args, "deployment"); dep != "" {
				a := regionArgs(args, map[string]any{"id": pid, "deployment": dep})
				if off, ok := intArg(args, "offset"); ok && off > 0 {
					a["offset"] = off
				}
				v, err := e.Invoke(ctx, "baas_getGitDeploymentLogs", a, "")
				if err != nil {
					return failed(e, "get_logs", err)
				}
				text := digStr(v, "data.text")
				if text == "" {
					text = digStr(v, "text")
				}
				text, _ = engine.RedactText(text)
				res := engine.TextResult(engine.CapText(text) + fmt.Sprintf("\n\n(next_offset %v, done %v)", firstOf(dig(v, "data.next_offset"), dig(v, "next_offset")), firstOf(dig(v, "data.done"), dig(v, "done"))))
				return res
			}
			a := regionArgs(args, map[string]any{"id": pid, "limit": 50})
			for _, k := range []string{"source", "level", "from"} {
				if s := str(args, k); s != "" {
					a[k] = s
				}
			}
			if n, ok := intArg(args, "status"); ok {
				a["status"] = n
			}
			if n, ok := intArg(args, "limit"); ok && n > 0 {
				a["limit"] = min(n, 200)
			}
			v, err := e.Invoke(ctx, "baas_getProjectLogs", a, "")
			if err != nil {
				return failed(e, "get_logs", err)
			}
			v, _ = engine.Redact(v)
			v, hint := engine.TruncateList(v, nil)
			return engine.JSONResult(v, hint)
		},
	}
}

func firstOf(vals ...any) any {
	for _, v := range vals {
		if v != nil {
			return v
		}
	}
	return nil
}

// ─── rollback_site ───────────────────────────────────────────────────────────

func rollbackSite(e *engine.Engine) *engine.Tool {
	scopes, ok := scopesOf(e, "baas_promoteSiteDeployment")
	if !ok {
		return nil
	}
	return &engine.Tool{
		Name:  "rollback_site",
		Title: "Roll a site back to an earlier deployment",
		Description: "Make an earlier ready deployment of a BaaS site live again, at once (default: the one before the live one). Destructive: " +
			"the current release stops being served; needs the user's confirmation.",
		Schema: schema(map[string]any{
			"project":    projectProp,
			"site":       map[string]any{"type": "string", "description": "Site name (default: the only site)."},
			"deployment": map[string]any{"type": "string", "pattern": "^[0-9]+$", "description": "The site deployment to make live (default: the previous ready one)."},
			"region":     regionProp,
		}, "project"),
		Class:       catalog.ClassDestructive,
		Destructive: true,
		Product:     "baas",
		Scopes:      scopes,
		Run: func(ctx context.Context, args map[string]any) *engine.ToolResult {
			pid := id(args, "project")
			if pid == "" {
				return engine.ErrorResult("project must be a BaaS project id.")
			}
			site := str(args, "site")
			if site == "" {
				v, err := e.Invoke(ctx, "baas_listSites", regionArgs(args, map[string]any{"id": pid}), "")
				if err != nil {
					return failed(e, "rollback_site", err)
				}
				l := list(v)
				if len(l) != 1 {
					return engine.ErrorResult(fmt.Sprintf("The project has %s: name one with site.", plural(len(l), "site", "sites")))
				}
				site = digStr(l[0], "name")
			}
			v, err := e.Invoke(ctx, "baas_listSiteDeployments", regionArgs(args, map[string]any{"id": pid, "site": site}), "")
			if err != nil {
				return failed(e, "rollback_site", err)
			}
			deps := list(v)
			target, live := id(args, "deployment"), ""
			for _, d := range deps {
				if dig(d, "live") == true {
					live = digStr(d, "id")
				}
			}
			if target == "" {
				passedLive := false
				for _, d := range deps { // newest first
					did := digStr(d, "id")
					if did == live {
						passedLive = true
						continue
					}
					if passedLive && strings.EqualFold(digStr(d, "status"), "ready") {
						target = did
						break
					}
				}
				if target == "" {
					return engine.ErrorResult("No earlier ready deployment of " + site + " to roll back to.")
				}
			}
			if target == live {
				return engine.TextResult("Deployment " + target + " is already live; nothing to do.")
			}
			args["deployment"], args["site"] = target, site // the approval is for this exact target
			c := engine.Confirmation{
				Tool: "rollback_site", Class: catalog.ClassDestructive, Destructive: true,
				Action: fmt.Sprintf("rollback_site: POST %s/baas/v1/projects/%s/sites/%s/deployments/%s/promote\nlive now: %s", e.Caller().BaseURL(), pid, site, target, firstStr(live, "none")),
				Title:  "بازگرداندن سایت «" + site + "» به نسخهٔ " + target, Summary: "نسخهٔ " + target + " سایت «" + site + "» دوباره منتشر می‌شود و نسخهٔ فعلی (" + firstStr(live, "-") + ") دیگر نمایش داده نمی‌شود.",
			}
			ok, key, res := approve(ctx, e, c, args)
			if !ok {
				return res
			}
			out, err := e.Invoke(ctx, "baas_promoteSiteDeployment", regionArgs(args, map[string]any{"id": pid, "site": site, "deployment": target}), key)
			if err != nil {
				return failed(e, "rollback_site", err)
			}
			return engine.JSONResult(map[string]any{"project_id": pid, "site": site, "live_deployment": target, "previous": live, "result": dig(out, "data")}, "Rolled back.")
		},
	}
}
