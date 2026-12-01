package tasks

import (
	"context"
	"net/http"
	"sort"
	"strings"
	"sync"

	"github.com/ariaservice/arianet-cli/pkg/mcp/catalog"
	"github.com/ariaservice/arianet-cli/pkg/mcp/engine"
)

// Links the model reads for the details.
const (
	// DocsLLMs is the BaaS docs index with the rules for coding assistants.
	DocsLLMs = "https://docs.ariaservice.net/en/baas/llms.txt"
	// DocsLLMsFull is the full BaaS reference in one file.
	DocsLLMsFull = "https://docs.ariaservice.net/en/baas/llms-full.txt"
	// DocsBuildWithAI is the page on building with an AI assistant.
	DocsBuildWithAI = "https://docs.ariaservice.net/en/baas/build-with-ai"
	StarterRepo     = "https://github.com/ariaservice/arianet-baas-starter"
	// StarterAgents is the starter's instructions for coding assistants.
	StarterAgents = StarterRepo + "/blob/main/AGENTS.md"
)

// RepoLayout is how an Arianet BaaS repository is laid out (what a Git
// deployment reads).
const RepoLayout = `arianet/migrations/<timestamp>_<name>.sql   SQL migrations, applied in name order, each once, in one transaction per deploy
arianet/functions/<name>/index.ts            edge functions (one directory each; entrypoint index.ts unless config.toml says otherwise)
arianet/config.toml                          the project's declarative settings (below); never secrets
<site sources>                               the frontend: built with its package manager, the output (dist, build, out or public) is the site`

// ConfigTOML lists the keys of arianet/config.toml (baas-service
// gitdeploy.ParseConfig): unknown keys are refused; what the file does not
// name is left as it is.
const ConfigTOML = `[auth]
site_url = "https://<site>.<region host>"   # where sign-in links return
redirect_urls = ["https://example.com/auth/callback"]
email_enabled = true
phone_enabled = false
anonymous_enabled = false
disable_signup = false
[auth.providers.github]                     # external sign-in; the secret is set in the panel, never in the file
enabled = true
client_id = "..."

[storage.buckets.avatars]
public = true
file_size_limit = 5242880
allowed_mime_types = ["image/png", "image/jpeg"]

[cron.nightly-cleanup]
schedule = "0 3 * * *"
sql = "delete from sessions where expires_at < now()"
enabled = true
# or [cron.<name>.http] url / method / body / timeout_ms / headers

[functions.hello]
verify_jwt = true
entrypoint = "index.ts"`

// BuildGuide is how to build and deploy an app on Arianet BaaS, for the
// server instructions, the build-on-arianet resource and prompt.
const BuildGuide = `# Building on Arianet BaaS

Arianet BaaS gives each project a Postgres database with an auto-generated REST API, auth (email, phone OTP, external providers), storage buckets, edge functions, realtime and static sites. The client library is supabase-js compatible: createClient(ARIANET_BAAS_URL, ARIANET_BAAS_ANON_KEY).

Before writing code for a project, call get_project_brief {project}: it answers the endpoint, region, what is enabled (auth providers, buckets, functions, realtime), the connected repository and branch, this layout and the config.toml keys.

## Repository layout
` + RepoLayout + `

## Build
- The site is built in the deployment: install (npm/pnpm/yarn, detected from the lock file), the build command (default npm run build), then the output directory (first of dist, build, out, public; or the one set when connecting).
- ARIANET_BAAS_URL and ARIANET_BAAS_ANON_KEY are injected into the build environment: read them in the frontend (e.g. import.meta.env with the bundler's public prefix, or process.env at build time). Never put the service-role key in a frontend or a repository; nothing in the repository is secret.
- Single-page apps: keep client-side routing working (the site's spa_fallback).

## Deploy
- Default: the Arianet repository. Every project has a built-in Git repository hosted by Arianet in its region: nothing to create or connect, no GitHub account needed. Write the app with write_files (one commit = one version, each deploys: migrations, functions, config.toml, then the site); read existing code with read_code; list_versions, get_version_diff and rollback_version (an earlier version back, after the user's yes) manage versions; export_code gives a zip download link.
- Optional, when the user asks for it or clearly works with Git: GitHub/GitLab. create_repository moves the code (with its history) to a new repository in the user's account (if their account is not linked it answers a one-click link_url to show, then call it again; never ask them to create a repository by hand); deploy_site with git {repo, branch} connects an existing one. After that every push to the production branch deploys, other branches make previews; when the user works in a repository, commit and push.
- Without any code: deploy_site with files {path: content} (up to 10 MB) uploads an already built site directly.
- Follow a deployment with deploy_status and get_logs; undo a bad release with rollback_site.
- Database changes go in arianet/migrations; try them with run_baas_migrations (dry_run is the default) before applying.

` + BuildRecipe + `

## arianet/config.toml keys
` + ConfigTOML + `

## More
- Docs index and rules for coding assistants: ` + DocsLLMs + `
- Full reference: ` + DocsLLMsFull + `
- Building with an AI assistant: ` + DocsBuildWithAI + `
- A starter repository: ` + StarterRepo + ` (read its AGENTS.md: ` + StarterAgents + `)`

func projectBrief(e *engine.Engine) *engine.Tool {
	scopes, ok := scopesOf(e, "baas_getProject")
	if !ok {
		return nil
	}
	return &engine.Tool{
		Name:  "get_project_brief",
		Title: "Brief of a BaaS project for building on it",
		Description: "Everything needed to write code for an Arianet BaaS project, before writing it: its endpoint and region, what is enabled " +
			"(auth providers, storage buckets, edge functions, realtime), where its code lives (the built-in Arianet repository, or a connected GitHub/GitLab one), the expected repository " +
			"layout and the keys of arianet/config.toml, and where the docs are. Never returns secrets.",
		Schema:  schema(map[string]any{"project": projectProp, "region": regionProp}, "project"),
		Class:   catalog.ClassRead,
		Product: "baas",
		Scopes:  scopes,
		Run: func(ctx context.Context, args map[string]any) *engine.ToolResult {
			pid := id(args, "project")
			if pid == "" {
				return engine.ErrorResult("project must be a BaaS project id (find it with baas_listProjects).")
			}
			p, err := e.Invoke(ctx, "baas_getProject", regionArgs(args, map[string]any{"id": pid}), "")
			if err != nil {
				return failed(e, "get_project_brief", err)
			}
			proj, _ := dig(p, "data").(map[string]any)
			out := map[string]any{
				"project": map[string]any{
					"id": pid, "name": proj["name"], "ref": proj["ref"], "region": proj["region"], "plan": proj["plan"],
					"state": proj["state"], "endpoint": proj["endpoint"],
				},
				"environment": map[string]any{
					"ARIANET_BAAS_URL":      proj["endpoint"],
					"ARIANET_BAAS_ANON_KEY": "injected into Git builds; the public anon key is in the panel (" + projectLink(pid) + ") — never use the service-role key in code",
				},
			}

			var mu sync.Mutex
			var wg sync.WaitGroup
			caps := map[string]any{}
			fetch := func(key, tool string, shape func(any) any) {
				if e.CatalogTool(tool) == nil {
					return
				}
				wg.Add(1)
				go func() {
					defer wg.Done()
					v, err := e.Invoke(ctx, tool, regionArgs(args, map[string]any{"id": pid}), "")
					mu.Lock()
					defer mu.Unlock()
					if err != nil {
						caps[key] = map[string]any{"unavailable": err.Error()}
						return
					}
					v, _ = engine.Redact(v)
					caps[key] = shape(v)
				}()
			}
			fetch("auth", "baas_getAuthSettings", authSummary)
			fetch("storage_buckets", "baas_listBuckets", namesOf("name", "public"))
			fetch("functions", "baas_listFunctions", namesOf("name", "status", "verify_jwt"))
			fetch("realtime", "baas_getProjectRealtime", func(v any) any { return dig(v, "data") })
			var code any
			wg.Add(1)
			go func() {
				defer wg.Done()
				v, err := e.Direct(ctx, "baas", str(args, "region"), http.MethodGet, "/projects/"+pid+"/code", nil, nil)
				if err != nil {
					return // an older API without the Arianet repository
				}
				d, _ := dig(v, "data").(map[string]any)
				mu.Lock()
				defer mu.Unlock()
				code = map[string]any{"source": d["source"], "repository": d["repository"], "limits": d["limits"]}
			}()
			var git any
			wg.Add(1)
			go func() {
				defer wg.Done()
				v, err := e.Invoke(ctx, "baas_getGit", regionArgs(args, map[string]any{"id": pid}), "")
				mu.Lock()
				defer mu.Unlock()
				if err != nil {
					git = map[string]any{"unavailable": err.Error()}
					return
				}
				d, _ := dig(v, "data").(map[string]any)
				if d == nil {
					git = nil
					return
				}
				git = map[string]any{
					"provider": d["provider"], "repo": d["repo"], "production_branch": d["production_branch"], "root_dir": d["root_dir"],
					"site": d["site"], "migrations_dir": d["migrations_dir"], "functions_dir": d["functions_dir"], "config_path": d["config_path"],
					"previews": d["previews"], "status": d["status"],
				}
			}()
			wg.Wait()
			out["enabled"] = caps
			out["repository"] = git
			out["repository_layout"] = RepoLayout
			out["config_toml_keys"] = ConfigTOML
			out["recipe"] = BuildRecipe
			out["links"] = map[string]any{"docs_index_for_ai": DocsLLMs, "docs_full_reference": DocsLLMsFull, "build_with_ai": DocsBuildWithAI,
				"starter_repository": StarterRepo, "agents_md": StarterAgents, "panel": projectLink(pid)}
			note := "Code: the project's built-in Arianet repository. Write with write_files {project: " + pid + "} (each commit is a version " +
				"and deploys); read code with read_code, versions with list_versions / rollback_version. No GitHub needed."
			if code != nil {
				out["code"] = code
			}
			switch src := digStr(code, "source"); {
			case src == "github" || src == "gitlab":
				note = "Code: the connected " + src + " repository " + digStr(git, "repo") + ": a push to its production branch deploys; " +
					"write_files commits there too."
			case src == "" && git != nil && digStr(git, "provider") != "arianet" && digStr(git, "provider") != "":
				note = "Code: the connected repository " + digStr(git, "repo") + ": a push to its production branch deploys; write_files commits there too."
			}
			return engine.JSONResult(out, note)
		},
	}
}

// authSummary keeps what is switched on in the auth settings.
func authSummary(v any) any {
	d, _ := dig(v, "data").(map[string]any)
	if d == nil {
		d, _ = v.(map[string]any)
	}
	out := map[string]any{}
	var providers []string
	for k, x := range d {
		lk := strings.ToLower(k)
		switch t := x.(type) {
		case bool:
			if strings.Contains(lk, "enabled") || strings.HasPrefix(lk, "disable") || strings.HasPrefix(lk, "external_") || strings.HasPrefix(lk, "mailer_autoconfirm") {
				out[k] = t
				if t && strings.HasPrefix(lk, "external_") && strings.HasSuffix(lk, "_enabled") {
					providers = append(providers, strings.TrimSuffix(strings.TrimPrefix(lk, "external_"), "_enabled"))
				}
			}
		case string:
			if lk == "site_url" {
				out[k] = t
			}
		case map[string]any:
			if lk == "providers" || lk == "external" {
				for name, pv := range t {
					if pm, ok := pv.(map[string]any); ok && pm["enabled"] == true {
						providers = append(providers, name)
					} else if pv == true {
						providers = append(providers, name)
					}
				}
			}
		}
	}
	sort.Strings(providers)
	out["external_providers_enabled"] = providers
	return out
}

// namesOf keeps a few fields of each item of a list answer.
func namesOf(fields ...string) func(any) any {
	return func(v any) any {
		items := list(v)
		out := make([]map[string]any, 0, len(items))
		for _, it := range items {
			m, _ := it.(map[string]any)
			row := map[string]any{}
			for _, f := range fields {
				if x, ok := m[f]; ok {
					row[f] = x
				}
			}
			out = append(out, row)
		}
		return out
	}
}
