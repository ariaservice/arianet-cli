package tasks

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"regexp"
	"sort"
	"strconv"
	"strings"

	"github.com/ariaservice/arianet-cli/pkg/mcp/catalog"
	"github.com/ariaservice/arianet-cli/pkg/mcp/engine"
)

// Building an app from a conversation (arianet-infra-tasks#1497, #1508):
// every project has a built-in Arianet repository (hosted by Arianet in its
// region), the assistant writes the app as commits on it (write_files),
// every commit deploys, deploy_status says honestly how it went. A GitHub or
// GitLab repository is optional (create_repository, deploy_site git).

// BuildRecipe is the order an assistant follows to build and publish an app
// on Arianet BaaS for a user who may know nothing about Git.
const BuildRecipe = `## Recipe: "build me an app/shop and publish it on Arianet"
1. Project: baas_listProjects; create one with create_baas_project when the user has none (it costs money on paid plans: the user confirms).
2. Code: every project has a built-in Arianet repository (hosted by Arianet in its region): nothing to create or connect, no GitHub
   account needed. get_project_brief {project} shows it; read existing code with read_code {project, path?} before changing it.
3. Write the app: write_files {project, message, files: {path: content}, delete?: [paths]} (one commit = one version, up to 200 files /
   900 KB; split bigger apps into several commits). Follow the layout: the site at the repository root (index.html and its assets, or a
   package.json app with a build script), SQL in arianet/migrations/<timestamp>_<name>.sql, functions in arianet/functions/<name>/index.ts,
   settings in arianet/config.toml. A plain HTML/CSS/JS site needs no build. Read the anon key from the panel only when the frontend needs it.
4. Each commit deploys by itself: deploy_status {project, deployment} until it is ready (it answers the site URL) or failed (it
   answers the failing step and the end of the log: fix and write again).
5. Tell the user the URL only when deploy_status says ready and live; never before.
6. Versions: list_versions shows every change, get_version_diff what changed, rollback_version {project, version} brings an earlier
   version back (after the user's yes), export_code gives a zip download link.
7. GitHub/GitLab only when the user asks for it or clearly works with Git: create_repository {project, name} moves the code (with its
   history) to a new repository in their account and deploys from it from then on (if their account is not linked yet the answer has a
   one-click link_url: show it, wait for their approval, call it again; never ask them to create a repository by hand);
   deploy_site {project, git: {repo}} connects an existing repository.`

var repoNameRE = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9._-]{0,99}$`)

func createRepository(e *engine.Engine) *engine.Tool {
	scopes, ok := scopesOf(e, "baas_connectGit")
	if !ok {
		return nil
	}
	return &engine.Tool{
		Name:  "create_repository",
		Title: "Move a BaaS project's code to a new GitHub/GitLab repository",
		Description: "Optional: only when the user asks for GitHub/GitLab or clearly works with Git. Every project already has a built-in " +
			"Arianet repository that write_files uses, so an app needs no repository of its own. This creates a new private repository in " +
			"the user's own GitHub (or GitLab) account through their linked Arianet authorization, pushes the project's code with its " +
			"history (or the Arianet template on an older project) and deploys from that repository from then on. Asks the user first. " +
			"Call it even when no GitHub account is linked yet: it then answers action_required with a one-click link_url; show that link " +
			"to the user, wait until they approved, and call it again. Never ask the user to create a repository by hand.",
		Schema: schema(map[string]any{
			"project":  projectProp,
			"name":     map[string]any{"type": "string", "pattern": "^[A-Za-z0-9][A-Za-z0-9._-]{0,99}$", "description": "Repository name, e.g. my-shop."},
			"provider": map[string]any{"type": "string", "enum": []string{"github", "gitlab"}, "description": "Default github."},
			"private":  map[string]any{"type": "boolean", "description": "Default true."},
			"region":   regionProp,
		}, "project", "name"),
		Class:   catalog.ClassWrite,
		Product: "baas",
		Scopes:  scopes,
		Run: func(ctx context.Context, args map[string]any) *engine.ToolResult {
			pid := id(args, "project")
			name := str(args, "name")
			if pid == "" || !repoNameRE.MatchString(name) {
				return engine.ErrorResult("project must be a BaaS project id and name a repository name (letters, digits, . _ -).")
			}
			region := str(args, "region")
			provider := firstStr(str(args, "provider"), "github")
			acct, _, res := gitAccount(ctx, e, args, pid, provider)
			if res != nil {
				return res
			}
			private := boolArg(args, "private", true)
			vis := "private"
			if !private {
				vis = "public"
			}
			// The project's code is in its Arianet repository: move it with its
			// history instead of starting from the template (#1508).
			move := false
			if cv, err := e.Direct(ctx, "baas", region, http.MethodGet, "/projects/"+pid+"/code", nil, nil); err == nil {
				if digStr(cv, "data.source") != "arianet" {
					return engine.ErrorResult("Project " + pid + " already deploys from " + digStr(cv, "data.connection.repo") +
						" (" + digStr(cv, "data.source") + "): commit there or with write_files; nothing was created.")
				}
				move = digStr(cv, "data.repository.head") != ""
			}
			action := fmt.Sprintf("Create a new %s repository %q in your %s account, add the Arianet template to it, connect it to "+
				"BaaS project %s with a site, and deploy it.", vis, name, provider, pid)
			summary := fmt.Sprintf("یک Repository %s با نام %s در حساب %s شما ساخته، قالب آریانت به آن اضافه و به پروژه وصل و منتشر می‌شود.", faVisibility(private), name, provider)
			if move {
				action = fmt.Sprintf("Create a new %s repository %q in your %s account, push the code of BaaS project %s with all its kept "+
					"versions to it, and deploy from that repository from now on (instead of the Arianet repository).", vis, name, provider, pid)
				summary = fmt.Sprintf("یک Repository %s با نام %s در حساب %s شما ساخته می‌شود، کد پروژه با همهٔ نسخه‌هایش به آن منتقل و از این پس از آن منتشر می‌شود.", faVisibility(private), name, provider)
			}
			c := engine.Confirmation{Tool: "create_repository", Class: catalog.ClassWrite, Tier: engine.TierConfirm,
				Action: action, Title: "انتقال کد پروژه به Repository تازه", Summary: summary}
			ok, _, ares := e.Approve(ctx, c, args)
			if !ok {
				return ares
			}
			var v any
			var err error
			if move {
				gid, _ := strconv.ParseInt(acct, 10, 64)
				v, err = e.Direct(ctx, "baas", region, http.MethodPost, "/projects/"+pid+"/code/github", nil,
					map[string]any{"git_account_id": gid, "repo": name, "create": true, "private": private})
			} else {
				v, err = e.Direct(ctx, "baas", region, http.MethodPost, "/projects/"+pid+"/git/accounts/"+acct+"/repositories", nil,
					map[string]any{"name": name, "private": private})
			}
			if err != nil {
				var api *engine.APIError
				if errors.As(err, &api) {
					var body map[string]any
					_ = json.Unmarshal(api.Body, &body)
					link, _ := body["link_url"].(string)
					install, _ := body["install_url"].(string)
					switch strings.ToLower(api.Code) {
					case "git_account_required", "git_reauth_required", "git_account_not_found":
						return linkRequired(pid, provider, link, install, true)
					case "repository_not_empty":
						return engine.ErrorResult("A repository named " + name + " already exists in the user's " + provider + " account and is not " +
							"empty: choose another name. Nothing was changed; the code stays in the Arianet repository.")
					case "repository_create_permission":
						if provider == "github" {
							res := engine.TextResult("ACTION REQUIRED, show this to the user: Arianet is not installed on their GitHub account yet, so it " +
								"cannot create the repository. Give them this link as a clickable link: " + gitLinkURL(pid, provider, link) +
								" ; there they click «نصب Arianet روی GitHub», pick their account (All repositories, or this new one later), click " +
								"Install and come back. Then call create_repository again with the same arguments. Do not ask them to create the " +
								"repository by hand.")
							res.StructuredContent = map[string]any{"action_required": "install_github_app", "link_url": gitLinkURL(pid, provider, link),
								"install_url": install}
							return res
						}
						return engine.ErrorResult("GitLab refused creating a project in the user's account (their account may not create projects). " +
							"Tell the user; they can ask their GitLab admin, or connect an existing project with deploy_site {git: {repo}}. " +
							"Until then the code stays in the Arianet repository and keeps deploying.")
					}
				}
				return failed(e, "create_repository", err)
			}
			d, _ := dig(v, "data").(map[string]any)
			if move {
				return engine.JSONResult(map[string]any{"project_id": pid, "repo": d["repo"], "web_url": d["web_url"], "pushed": d["pushed"],
					"connection": d["connection"], "panel_url": projectLink(pid) + "/code"},
					"The code (with "+digStr(d, "pushed")+" versions) is now in "+digStr(d, "repo")+" and deploys from there: a push to its "+
						"production branch deploys. write_files keeps working (it commits to that repository).")
			}
			dep := digStr(d, "deployment.id")
			note := "Repository " + digStr(d, "repo") + " created, templated and connected. Now write the app with write_files {project: " + pid +
				"} following template.layout; each commit deploys."
			if dep != "" {
				note += " The template's first deploy is " + dep + ": deploy_status {project: " + pid + ", deployment: " + dep + "}."
			}
			return engine.JSONResult(map[string]any{"project_id": pid, "repo": d["repo"], "web_url": d["web_url"], "template": d["template"],
				"deployment": d["deployment"], "panel_url": projectLink(pid) + "/git"}, note)
		},
	}
}

func faVisibility(private bool) string {
	if private {
		return "خصوصی"
	}
	return "عمومی"
}

func writeFiles(e *engine.Engine) *engine.Tool {
	scopes, ok := scopesOf(e, "baas_connectGit")
	if !ok {
		return nil
	}
	return &engine.Tool{
		Name:  "write_files",
		Title: "Write the project's code (one version, deploys)",
		Description: "Writes files (created or replaced) and deletes files in the BaaS project's code as one commit (one version) and " +
			"starts its deploy. Works on any project at once: the code lives in the project's built-in Arianet repository (made on first " +
			"use), or in its connected GitHub/GitLab repository when it has one. Up to 200 files and 900 KB a call; split bigger apps. " +
			"Paths are relative to the repository: the site at the root (index.html...), arianet/migrations/<timestamp>_<name>.sql, " +
			"arianet/functions/<name>/index.ts, arianet/config.toml. Read existing files with read_code first. Then follow deploy_status " +
			"with the deployment id; list_versions / rollback_version undo a bad change.",
		Schema: schema(map[string]any{
			"project": projectProp,
			"message": map[string]any{"type": "string", "description": "The commit message, e.g. \"Add the product list\"."},
			"files": map[string]any{"type": "object", "description": "path -> file content (text), or {\"base64\": \"...\"} for binary.",
				"additionalProperties": map[string]any{"anyOf": []any{map[string]any{"type": "string"}, map[string]any{"type": "object",
					"properties": map[string]any{"base64": map[string]any{"type": "string"}}}}}},
			"delete": map[string]any{"type": "array", "items": map[string]any{"type": "string"}, "maxItems": 200,
				"description": "Paths of files to remove in the same commit."},
			"region": regionProp,
		}, "project"),
		Class:   catalog.ClassWrite,
		Product: "baas",
		Scopes:  scopes,
		Run: func(ctx context.Context, args map[string]any) *engine.ToolResult {
			pid := id(args, "project")
			files, _ := args["files"].(map[string]any)
			var deletes []string
			if raw, ok := args["delete"].([]any); ok {
				for _, d := range raw {
					if s, ok := d.(string); ok && strings.TrimSpace(s) != "" {
						deletes = append(deletes, strings.TrimSpace(s))
					}
				}
			}
			if pid == "" || len(files)+len(deletes) == 0 {
				return engine.ErrorResult("project must be a BaaS project id, with files a {path: content} object and/or delete a list of paths.")
			}
			names := make([]string, 0, len(files)+len(deletes))
			for n := range files {
				names = append(names, n)
			}
			sort.Strings(names)
			for _, d := range deletes {
				names = append(names, "-"+d)
			}
			if len(names) > 12 {
				names = append(names[:12], fmt.Sprintf("… (%d files)", len(files)+len(deletes)))
			}
			c := engine.Confirmation{Tool: "write_files", Class: catalog.ClassWrite,
				Action:  "Commit to the code of BaaS project " + pid + " (one new version; it deploys): " + strings.Join(names, ", "),
				Title:   "نوشتن کد پروژه",
				Summary: "فایل‌ها در یک نسخهٔ تازه از کد پروژه نوشته و منتشر می‌شوند: " + strings.Join(names, "، ")}
			ok, _, ares := approve(ctx, e, c, args)
			if !ok {
				return ares
			}
			body := map[string]any{"message": str(args, "message"), "files": files}
			if files == nil {
				body["files"] = map[string]any{}
			}
			if len(deletes) > 0 {
				body["delete"] = deletes
			}
			v, err := e.Direct(ctx, "baas", str(args, "region"), http.MethodPost, "/projects/"+pid+"/git/commits", nil, body)
			if err != nil {
				switch _, code := apiCode(err); code {
				case "repository_write_permission":
					return engine.ErrorResult("Arianet may not write to this repository: the user must accept the Arianet GitHub app's " +
						"updated permission (Contents: read and write) on GitHub, or connect with a token that can write. Nothing was committed.")
				case "code_repo_full":
					return engine.ErrorResult("The project's repository would be larger than its plan allows (" + errMessage(err) + "). " +
						"Nothing was committed: write smaller files (images belong in a storage bucket), delete unused ones, or the user " +
						"upgrades the plan in the panel: " + projectLink(pid) + ".")
				}
				return failed(e, "write_files", err)
			}
			d, _ := dig(v, "data").(map[string]any)
			dep := digStr(d, "deployment.id")
			sha := firstStr(digStr(d, "version.sha"), digStr(d, "commit"))
			short := firstStr(digStr(d, "version.short_sha"), shortSHA(sha))
			note := "Committed version " + short
			if b := digStr(d, "branch"); b != "" {
				note += " on " + b
			}
			note += "."
			if dep != "" {
				note += " Deploying (NOT live yet): deploy_status {project: " + pid + ", deployment: " + dep + "} until ready."
			}
			return engine.JSONResult(map[string]any{"project_id": pid, "version": map[string]any{"sha": sha, "short_sha": short},
				"commit": d["commit"], "branch": d["branch"], "files": d["files"], "deployment": d["deployment"]}, note)
		},
	}
}

func shortSHA(s string) string {
	if len(s) > 7 {
		return s[:7]
	}
	return s
}

// errMessage is the message of a failed API call.
func errMessage(err error) string {
	var api *engine.APIError
	if errors.As(err, &api) && api.Message != "" {
		return api.Message
	}
	return err.Error()
}

// logTail is the end of a Git deployment's log (at most max bytes).
func logTail(ctx context.Context, e *engine.Engine, args map[string]any, pid, dep string, max int) string {
	var b strings.Builder
	offset := 0
	for i := 0; i < 20; i++ {
		v, err := e.Direct(ctx, "baas", str(args, "region"), http.MethodGet, "/projects/"+pid+"/git/deployments/"+dep+"/logs",
			map[string][]string{"offset": {fmt.Sprint(offset)}}, nil)
		if err != nil {
			break
		}
		t := digStr(v, "data.text")
		b.WriteString(t)
		next, ok := engine.AsInt(dig(v, "data.next_offset"))
		if !ok || next <= offset || t == "" {
			break
		}
		offset = next
	}
	s := b.String()
	if len(s) > max {
		s = "…" + s[len(s)-max:]
	}
	return s
}
