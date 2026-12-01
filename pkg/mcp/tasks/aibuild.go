package tasks

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"regexp"
	"strings"

	"github.com/ariaservice/arianet-cli/pkg/mcp/catalog"
	"github.com/ariaservice/arianet-cli/pkg/mcp/engine"
)

// Building an app from a conversation (arianet-infra-tasks#1497): a user
// without a repository gets one in their own git account (create_repository),
// the assistant writes the app as commits on it (write_files), every commit
// deploys, deploy_status says honestly how it went.

// BuildRecipe is the order an assistant follows to build and publish an app
// on Arianet BaaS for a user who may know nothing about Git.
const BuildRecipe = `## Recipe: "build me an app/shop and publish it on Arianet"
1. Project: baas_listProjects; create one with create_baas_project when the user has none (it costs money on paid plans: the user confirms).
2. Repository: get_project_brief {project}. No repository connected:
   - the user wants their own GitHub/GitLab repository connected: deploy_site {project, git: {repo}} (it offers the Arianet template
     when the layout is missing);
   - only when the user asks for a new GitHub (or GitLab) repository: create_repository {project, name} makes a private one in their
     account after their yes, with the template, connected and deployed. If their account is not linked yet the answer has a one-click
     link_url: show it to the user, wait for them to approve, then call create_repository again. Never ask the user to create a
     repository by hand.
3. Write the app: write_files {project, message, files: {path: content}} (one commit, up to 200 files / 900 KB; split bigger apps
   into several commits). Follow the layout: the site at the repository root (index.html and its assets, or a package.json app with a
   build script), SQL in arianet/migrations/<timestamp>_<name>.sql, functions in arianet/functions/<name>/index.ts, settings in
   arianet/config.toml. A plain HTML/CSS/JS site needs no build. Read the anon key from the panel only when the frontend needs it.
4. Each commit deploys by itself: deploy_status {project, deployment} until it is ready (it answers the site URL) or failed (it
   answers the failing step and the end of the log: fix and write again).
5. Tell the user the URL only when deploy_status says ready and live; never before.`

var repoNameRE = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9._-]{0,99}$`)

func createRepository(e *engine.Engine) *engine.Tool {
	scopes, ok := scopesOf(e, "baas_connectGit")
	if !ok {
		return nil
	}
	return &engine.Tool{
		Name:  "create_repository",
		Title: "Create a Git repository for a BaaS project",
		Description: "Only when the user wants their app in their own GitHub (or GitLab) account: creates a new private repository there " +
			"through their linked Arianet authorization, adds the Arianet template (arianet/config.toml, migrations, functions/hello, README, " +
			"index.html) as its first commit, connects it to the project with a site and starts the first deploy. Asks the user first. " +
			"Call it even when no GitHub account is linked yet: it then answers action_required with a one-click link_url; show that link " +
			"to the user, wait until they approved, and call it again. Never ask the user to create a repository by hand. Then write the " +
			"app with write_files.",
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
			c := engine.Confirmation{Tool: "create_repository", Class: catalog.ClassWrite, Tier: engine.TierConfirm,
				Action: fmt.Sprintf("Create a new %s repository %q in your %s account, add the Arianet template to it, connect it to "+
					"BaaS project %s with a site, and deploy it.", vis, name, provider, pid),
				Title:   "ساخت Repository تازه برای پروژه",
				Summary: fmt.Sprintf("یک Repository %s با نام %s در حساب %s شما ساخته، قالب آریانت به آن اضافه و به پروژه وصل و منتشر می‌شود.", map[bool]string{true: "خصوصی", false: "عمومی"}[private], name, provider)}
			ok, _, ares := e.Approve(ctx, c, args)
			if !ok {
				return ares
			}
			v, err := e.Direct(ctx, "baas", str(args, "region"), http.MethodPost, "/projects/"+pid+"/git/accounts/"+acct+"/repositories", nil,
				map[string]any{"name": name, "private": private})
			if err != nil {
				var api *engine.APIError
				if errors.As(err, &api) {
					var body map[string]any
					_ = json.Unmarshal(api.Body, &body)
					link, _ := body["link_url"].(string)
					install, _ := body["install_url"].(string)
					switch strings.ToLower(api.Code) {
					case "git_account_required", "git_reauth_required":
						return linkRequired(pid, provider, link, install, true)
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
							"Tell the user; they can ask their GitLab admin, or connect an existing project with deploy_site {git: {repo}}.")
					}
				}
				return failed(e, "create_repository", err)
			}
			d, _ := dig(v, "data").(map[string]any)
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

func writeFiles(e *engine.Engine) *engine.Tool {
	scopes, ok := scopesOf(e, "baas_connectGit")
	if !ok {
		return nil
	}
	return &engine.Tool{
		Name:  "write_files",
		Title: "Write files to the project's repository (one commit, deploys)",
		Description: "Writes files (created or replaced) to the BaaS project's connected repository as one commit on its production branch " +
			"and starts the deploy of that commit. Up to 200 files and 900 KB a call; split bigger apps. Paths are relative to the " +
			"repository (its root_dir): the site at the root (index.html...), arianet/migrations/<timestamp>_<name>.sql, " +
			"arianet/functions/<name>/index.ts, arianet/config.toml. Then follow deploy_status with the deployment id.",
		Schema: schema(map[string]any{
			"project": projectProp,
			"message": map[string]any{"type": "string", "description": "The commit message, e.g. \"Add the product list\"."},
			"files": map[string]any{"type": "object", "description": "path -> file content (text), or {\"base64\": \"...\"} for binary.",
				"additionalProperties": map[string]any{"anyOf": []any{map[string]any{"type": "string"}, map[string]any{"type": "object",
					"properties": map[string]any{"base64": map[string]any{"type": "string"}}}}}},
			"region": regionProp,
		}, "project", "files"),
		Class:   catalog.ClassWrite,
		Product: "baas",
		Scopes:  scopes,
		Run: func(ctx context.Context, args map[string]any) *engine.ToolResult {
			pid := id(args, "project")
			files, _ := args["files"].(map[string]any)
			if pid == "" || len(files) == 0 {
				return engine.ErrorResult("project must be a BaaS project id and files a {path: content} object.")
			}
			names := make([]string, 0, len(files))
			for n := range files {
				names = append(names, n)
			}
			if len(names) > 12 {
				names = append(names[:12], fmt.Sprintf("… (%d files)", len(files)))
			}
			c := engine.Confirmation{Tool: "write_files", Class: catalog.ClassWrite,
				Action:  "Commit to the repository of BaaS project " + pid + " (production branch; it deploys): " + strings.Join(names, ", "),
				Title:   "نوشتن فایل در Repository پروژه",
				Summary: "فایل‌ها در یک Commit روی Branch اصلی نوشته و منتشر می‌شوند: " + strings.Join(names, "، ")}
			ok, _, ares := approve(ctx, e, c, args)
			if !ok {
				return ares
			}
			v, err := e.Direct(ctx, "baas", str(args, "region"), http.MethodPost, "/projects/"+pid+"/git/commits", nil,
				map[string]any{"message": str(args, "message"), "files": files})
			if err != nil {
				if _, code := apiCode(err); code == "repository_write_permission" {
					return engine.ErrorResult("Arianet may not write to this repository: the user must accept the Arianet GitHub app's " +
						"updated permission (Contents: read and write) on GitHub, or connect with a token that can write. Nothing was committed.")
				}
				if st, _ := apiCode(err); st == 404 {
					return engine.ErrorResult("No repository is connected to project " + pid + ": connect one with deploy_site {git} or create one with create_repository.")
				}
				return failed(e, "write_files", err)
			}
			d, _ := dig(v, "data").(map[string]any)
			dep := digStr(d, "deployment.id")
			note := "Committed " + digStr(d, "commit") + " on " + digStr(d, "branch") + "."
			if dep != "" {
				note += " Deploying (NOT live yet): deploy_status {project: " + pid + ", deployment: " + dep + "} until ready."
			}
			return engine.JSONResult(map[string]any{"project_id": pid, "commit": d["commit"], "branch": d["branch"], "files": d["files"],
				"deployment": d["deployment"]}, note)
		},
	}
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
