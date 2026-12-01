package tasks

import (
	"context"
	"fmt"
	"net/http"
	"net/url"
	"regexp"
	"strconv"
	"strings"

	"github.com/ariaservice/arianet-cli/pkg/mcp/catalog"
	"github.com/ariaservice/arianet-cli/pkg/mcp/engine"
)

// The Arianet repository (arianet-infra-tasks#1508): every BaaS project has
// a Git repository hosted by Arianet in its region, its default code source.
// write_files commits to it and every commit deploys; these tools read its
// code, list and compare its versions, restore an earlier one (a new commit
// that deploys) and export it as a zip.

var shaRE = regexp.MustCompile(`^[0-9a-fA-F]{4,40}$`)

var versionProp = map[string]any{"type": "string", "pattern": "^[0-9a-fA-F]{4,40}$", "description": "A version (commit sha or its short form, from list_versions)."}

// codeReadTool is a read-only tool of the Arianet repository.
func codeReadTool(e *engine.Engine, name, title, desc string, props map[string]any, run func(ctx context.Context, args map[string]any, pid string) *engine.ToolResult) *engine.Tool {
	if e.CatalogTool("baas_getProject") == nil {
		return nil
	}
	props["project"], props["region"] = projectProp, regionProp
	return &engine.Tool{
		Name: name, Title: title, Description: desc,
		Schema:  schema(props, "project"),
		Class:   catalog.ClassRead,
		Product: "baas",
		Scopes:  readScopes(e),
		Run: func(ctx context.Context, args map[string]any) *engine.ToolResult {
			pid := id(args, "project")
			if pid == "" {
				return engine.ErrorResult("project must be a BaaS project id (baas_listProjects).")
			}
			return run(ctx, args, pid)
		},
	}
}

func listVersions(e *engine.Engine) *engine.Tool {
	return codeReadTool(e, "list_versions", "List the versions of a BaaS project's code",
		"The versions (commits) of the project's Arianet repository, newest first: sha, message, who made it (a member, an AI assistant, "+
			"a restore), when, how many files changed, its deployment and whether it is the live one. Page with before = next_before.",
		map[string]any{
			"limit":  map[string]any{"type": "integer", "minimum": 1, "maximum": 100, "description": "How many (default 30)."},
			"before": map[string]any{"type": "string", "pattern": "^[0-9a-fA-F]{4,40}$", "description": "Versions older than this sha (next_before of the previous page)."},
		},
		func(ctx context.Context, args map[string]any, pid string) *engine.ToolResult {
			q := url.Values{}
			if n, ok := intArg(args, "limit"); ok && n > 0 {
				q.Set("limit", strconv.FormatInt(min(n, 100), 10))
			}
			if b := str(args, "before"); b != "" {
				if !shaRE.MatchString(b) {
					return engine.ErrorResult("before must be a version sha.")
				}
				q.Set("before", b)
			}
			v, err := e.Direct(ctx, "baas", str(args, "region"), http.MethodGet, "/projects/"+pid+"/code/versions", q, nil)
			if err != nil {
				return codeFailed(e, "list_versions", pid, err)
			}
			out := map[string]any{"project_id": pid, "versions": dig(v, "data"), "next_before": dig(v, "next_before"),
				"panel_url": projectLink(pid) + "/code"}
			return engine.JSONResult(out, "Restore one with rollback_version {project: "+pid+", version: <sha>} (after the user's yes); "+
				"see what changed with get_version_diff.")
		})
}

func getVersionDiff(e *engine.Engine) *engine.Tool {
	return codeReadTool(e, "get_version_diff", "Compare two versions of a BaaS project's code",
		"What changed between two versions of the project's Arianet repository, as a unified diff per file. to defaults to the newest "+
			"version, from to to's parent (so {project} alone is the last change). At most 300 files / 1 MB of patch text.",
		map[string]any{
			"from": map[string]any{"type": "string", "pattern": "^[0-9a-fA-F]{4,40}$", "description": "The older version (default: to's parent)."},
			"to":   map[string]any{"type": "string", "pattern": "^[0-9a-fA-F]{4,40}$", "description": "The newer version (default: the newest)."},
		},
		func(ctx context.Context, args map[string]any, pid string) *engine.ToolResult {
			q := url.Values{}
			for _, k := range []string{"from", "to"} {
				if s := str(args, k); s != "" {
					if !shaRE.MatchString(s) {
						return engine.ErrorResult(k + " must be a version sha (list_versions).")
					}
					q.Set(k, s)
				}
			}
			v, err := e.Direct(ctx, "baas", str(args, "region"), http.MethodGet, "/projects/"+pid+"/code/diff", q, nil)
			if err != nil {
				return codeFailed(e, "get_version_diff", pid, err)
			}
			d, _ := dig(v, "data").(map[string]any)
			return diffResult(pid, d)
		})
}

func readCode(e *engine.Engine) *engine.Tool {
	return codeReadTool(e, "read_code", "Read the code of a BaaS project",
		"Reads the project's Arianet repository so you can change existing code: without path (or with a directory) the list of files "+
			"with their sizes, with a file path its content (text, or base64 for a binary file; up to 1 MB). ref is a version sha "+
			"(default: the newest). Read before you rewrite a file with write_files.",
		map[string]any{
			"path": map[string]any{"type": "string", "description": "A file (e.g. index.html) or a directory (e.g. arianet/functions); default: the whole repository."},
			"ref":  map[string]any{"type": "string", "description": "A version sha or main (default: the newest)."},
		},
		func(ctx context.Context, args map[string]any, pid string) *engine.ToolResult {
			region, p, ref := str(args, "region"), str(args, "path"), str(args, "ref")
			q := url.Values{}
			if ref != "" {
				q.Set("ref", ref)
			}
			if p != "" && p != "/" && p[len(p)-1] != '/' {
				fq := url.Values{"path": {p}}
				if ref != "" {
					fq.Set("ref", ref)
				}
				v, err := e.Direct(ctx, "baas", region, http.MethodGet, "/projects/"+pid+"/code/file", fq, nil)
				if err == nil {
					return fileResult(pid, ref, dig(v, "data"))
				}
				if st, _ := apiCode(err); st != http.StatusNotFound {
					return codeFailed(e, "read_code", pid, err)
				}
				// Not a file: read it as a directory.
			}
			if p != "" && p != "/" {
				q.Set("path", p)
			}
			v, err := e.Direct(ctx, "baas", region, http.MethodGet, "/projects/"+pid+"/code/tree", q, nil)
			if err != nil {
				return codeFailed(e, "read_code", pid, err)
			}
			d, _ := dig(v, "data").(map[string]any)
			note := "Read a file with read_code {project: " + pid + ", path: <file>}."
			if p != "" && len(list(map[string]any{"data": dig(d, "entries")})) == 0 {
				note = "There is no file or directory " + p + " in this version."
			}
			return engine.JSONResult(map[string]any{"project_id": pid, "tree": d}, note)
		})
}

func exportCode(e *engine.Engine) *engine.Tool {
	return codeReadTool(e, "export_code", "Download a BaaS project's code as a zip",
		"A download link (valid for one hour) to a zip of the project's code in the Arianet repository, at a version (default: the "+
			"newest). Give the link to the user; it changes nothing.",
		map[string]any{"ref": map[string]any{"type": "string", "description": "A version sha (default: the newest)."}},
		func(ctx context.Context, args map[string]any, pid string) *engine.ToolResult {
			body := map[string]any{}
			if ref := str(args, "ref"); ref != "" {
				body["ref"] = ref
			}
			v, err := e.Direct(ctx, "baas", str(args, "region"), http.MethodPost, "/projects/"+pid+"/code/export", nil, body)
			if err != nil {
				if _, code := apiCode(err); code == "code_export_not_in_plan" {
					return engine.ErrorResult("The project's plan does not include downloading the code; the user can change the plan in the panel: " + projectLink(pid) + ".")
				}
				return codeFailed(e, "export_code", pid, err)
			}
			d, _ := dig(v, "data").(map[string]any)
			return engine.JSONResult(map[string]any{"project_id": pid, "url": d["url"], "filename": d["filename"], "bytes": d["bytes"],
				"expires_at": d["expires_at"]}, "Give the user this link; it works for one hour.")
		})
}

func rollbackVersion(e *engine.Engine) *engine.Tool {
	scopes, ok := scopesOf(e, "baas_connectGit")
	if !ok {
		return nil
	}
	return &engine.Tool{
		Name:  "rollback_version",
		Title: "Restore an earlier version of a BaaS project's code",
		Description: "Brings back an earlier version of the project's code (list_versions): a new version is made with exactly that " +
			"version's files and it deploys like any change, so the site, migrations and functions go back to it. Nothing is lost: " +
			"the later versions stay in the list. Only when the code is in the Arianet repository (not GitHub/GitLab). Destructive: " +
			"needs the user's confirmation.",
		Schema:      schema(map[string]any{"project": projectProp, "version": versionProp, "region": regionProp}, "project", "version"),
		Class:       catalog.ClassDestructive,
		Destructive: true,
		Product:     "baas",
		Scopes:      scopes,
		Run: func(ctx context.Context, args map[string]any) *engine.ToolResult {
			pid, sha := id(args, "project"), str(args, "version")
			if pid == "" || !shaRE.MatchString(sha) {
				return engine.ErrorResult("project must be a BaaS project id and version a version sha (list_versions).")
			}
			region := str(args, "region")
			v, err := e.Direct(ctx, "baas", region, http.MethodGet, "/projects/"+pid+"/code/versions/"+sha, nil, nil)
			if err != nil {
				return codeFailed(e, "rollback_version", pid, err)
			}
			ver, _ := dig(v, "data").(map[string]any)
			if ver["live"] == true {
				return engine.TextResult("Version " + firstStr(ver["short_sha"], sha) + " is already the live one; nothing to restore.")
			}
			short := firstStr(ver["short_sha"], sha)
			when := digStr(ver, "created_at")
			msg := digStr(ver, "message")
			c := engine.Confirmation{
				Tool: "rollback_version", Class: catalog.ClassDestructive, Destructive: true,
				Action: fmt.Sprintf("rollback_version: POST %s/baas/v1/projects/%s/code/versions/%s/restore\nRestore version %s (%q, %s) of "+
					"BaaS project %s as a new version and deploy it; the current code stops being live (it stays in the version list).",
					e.Caller().BaseURL(), pid, sha, short, msg, when, pid),
				Title:   "بازگرداندن کد پروژه به نسخهٔ " + short,
				Summary: "نسخهٔ " + short + " (" + when + ") به‌صورت یک نسخهٔ تازه برگردانده و منتشر می‌شود؛ کد فعلی از دسترس خارج می‌شود ولی در فهرست نسخه‌ها می‌ماند.",
			}
			ok, _, res := approve(ctx, e, c, args)
			if !ok {
				return res
			}
			out, err := e.Direct(ctx, "baas", region, http.MethodPost, "/projects/"+pid+"/code/versions/"+sha+"/restore", nil, map[string]any{})
			if err != nil {
				if _, code := apiCode(err); code == "code_not_arianet" {
					return engine.ErrorResult("This project deploys from GitHub/GitLab, not from the Arianet repository: restore an earlier " +
						"commit there (git revert and push), or undo the site release with rollback_site. Nothing was changed.")
				}
				return codeFailed(e, "rollback_version", pid, err)
			}
			d, _ := dig(out, "data").(map[string]any)
			dep := digStr(d, "deployment.id")
			note := "Version " + short + " restored as " + digStr(d, "version.short_sha") + "."
			if dep != "" {
				note += " Deploying (NOT live yet): deploy_status {project: " + pid + ", deployment: " + dep + "} until ready."
			}
			return engine.JSONResult(map[string]any{"project_id": pid, "restored_from": sha, "version": d["version"], "deployment": d["deployment"]}, note)
		},
	}
}

// fileResult shows a file's text as it is (JSON would escape <, > and &
// in HTML), with the file's details as structured content.
func fileResult(pid, ref string, f any) *engine.ToolResult {
	m, _ := f.(map[string]any)
	head := fmt.Sprintf("%s (%s bytes, version %s)", digStr(m, "path"), digStr(m, "size"), firstStr(ref, "newest"))
	var body string
	switch {
	case m["binary"] == true:
		body = "Binary file: its content is base64 in the structured answer (field base64)."
	default:
		body = digStr(m, "content")
	}
	res := engine.TextResult(engine.CapText(head + ":\n\n" + body))
	res.StructuredContent = map[string]any{"project_id": pid, "file": m}
	return res
}

// diffResult shows a diff as unified diff text, file by file.
func diffResult(pid string, d map[string]any) *engine.ToolResult {
	var b strings.Builder
	fmt.Fprintf(&b, "Changes from %s to %s:\n", firstStr(d["from"], "(none)"), firstStr(d["to"], "newest"))
	files := list(map[string]any{"data": d["files"]})
	if len(files) == 0 {
		b.WriteString("\nNo file changed.\n")
	}
	for _, f := range files {
		fmt.Fprintf(&b, "\n=== %s (%s, +%s -%s)\n", digStr(f, "path"), digStr(f, "change"), firstStr(digStr(f, "additions"), "0"), firstStr(digStr(f, "deletions"), "0"))
		switch {
		case dig(f, "binary") == true:
			b.WriteString("(binary file)\n")
		case digStr(f, "patch") != "":
			b.WriteString(digStr(f, "patch"))
			if !strings.HasSuffix(digStr(f, "patch"), "\n") {
				b.WriteString("\n")
			}
			if dig(f, "truncated") == true {
				b.WriteString("… (this file's patch is cut)\n")
			}
		}
	}
	if d["truncated"] == true {
		b.WriteString("\nThe diff is truncated: compare fewer versions or read the files with read_code.\n")
	}
	res := engine.TextResult(engine.CapText(b.String()))
	res.StructuredContent = map[string]any{"project_id": pid, "diff": d}
	return res
}

// codeFailed explains a failed call on the Arianet repository.
func codeFailed(e *engine.Engine, what, pid string, err error) *engine.ToolResult {
	if st, code := apiCode(err); st == http.StatusNotFound && (code == "" || code == "not_found") {
		return engine.ErrorResult(what + ": not found (the project, the version or the path does not exist, or the project has no Arianet " +
			"repository in this region). List versions with list_versions and files with read_code {project: " + pid + "}.")
	}
	return failed(e, what, err)
}
