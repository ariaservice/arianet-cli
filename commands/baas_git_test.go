package commands

import (
	"bytes"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"

	"github.com/ariaservice/arianet-cli/internal/api"
)

// Git deployments and push (arianet-infra-tasks#1373): every command
// against a fake BaaS API that records "METHOD /path?query body".

type gitFake struct {
	mu   sync.Mutex
	got  []string
	git  string   // GET /git data
	logs []string // GET .../logs answers, in order
	dep  string   // GET /git/deployments/31 data
	auth string   // GET auth/settings data
	jobs string   // GET cron/jobs data
	bkts string   // GET storage/buckets data
}

func (f *gitFake) take() []string {
	f.mu.Lock()
	defer f.mu.Unlock()
	got := f.got
	f.got = nil
	return got
}

func newGitFake(t *testing.T) *gitFake {
	old := gitLogPoll
	gitLogPoll = 0
	t.Cleanup(func() { gitLogPoll = old })
	f := &gitFake{
		git: `{"provider":"github","base_url":"https://api.github.com","repo":"acme/shop","production_branch":"main","root_dir":"",
			"site":{"name":"shop","url":"https://shop.site.example","install_command":"","build_command":"npm run build","output_dir":"dist","package_manager":"auto","env":{"A":"1"}},
			"functions_dir":"arianet/functions","migrations_dir":"arianet/migrations","config_path":"arianet/config.toml","previews":true,
			"status":"active","last_error":null,"token_hint":"ab12","webhook":{"url":"https://api.example/git/v1/hooks/k","registered":true},
			"permissions":["baas:sites:manage"],"created_at":"2026-11-29T08:00:00Z","updated_at":"2026-11-29T08:00:00Z"}`,
		dep:  `{"id":31,"kind":"production","status":"ready","branch":"main","commit":{"sha":"abc","message":"m","author":"ana"},"preview_url":null,"error_code":null,"error":null,"steps":{"source":{"files":3},"migrations":{"applied":["0001_init.sql"]}},"console_url":"https://console.example/d/31"}`,
		auth: `{"site_url":"https://old.example","redirect_allowlist":[],"email_enabled":true,"phone_enabled":false,"anonymous_enabled":false,"disable_signup":false,"providers":{"google":{"enabled":false,"client_id":"","scopes":""}}}`,
		jobs: `[{"id":3,"name":"cleanup","schedule":"0 3 * * *","kind":"sql","sql":"select 1","enabled":true}]`,
		bkts: `[{"id":"avatars","name":"avatars","public":true,"file_size_limit":5242880,"allowed_mime_types":["image/png"]}]`,
	}
	productTestServer(t, "table", api.BaaSPrefix, func(w http.ResponseWriter, r *http.Request) {
		path := strings.TrimPrefix(r.URL.Path, api.BaaSPrefix)
		raw, _ := io.ReadAll(r.Body)
		line := r.Method + " " + path
		if r.URL.RawQuery != "" {
			line += "?" + r.URL.RawQuery
		}
		if len(raw) > 0 && strings.HasPrefix(r.Header.Get("Content-Type"), "application/json") {
			var body any
			dec := json.NewDecoder(bytes.NewReader(raw))
			dec.UseNumber()
			if err := dec.Decode(&body); err != nil {
				t.Errorf("%s: body %q: %v", line, raw, err)
			}
			line += " " + fmt.Sprint(body)
		} else if len(raw) > 0 {
			line += " " + r.Header.Get("Content-Type")
		}
		f.mu.Lock()
		f.got = append(f.got, line)
		f.mu.Unlock()
		answer := func(status int, body string) {
			w.WriteHeader(status)
			_, _ = io.WriteString(w, body)
		}
		switch {
		case r.Method == http.MethodGet && path == "/projects/12/git":
			answer(200, `{"data":`+f.git+`,"enabled":true,"builds":true,"limits":{"build_minutes_month":100,"max_concurrent":1,"timeout_seconds":900,"cpu_millis":1000,"memory_mb":2048,"max_previews":5,"hard":true},"usage":{"build_seconds_month":120}}`)
		case r.Method == http.MethodPut && path == "/projects/12/git":
			answer(201, `{"data":`+f.git+`}`)
		case r.Method == http.MethodDelete && path == "/projects/12/git":
			answer(200, `{"data":{"webhook_removed":true}}`)
		case r.Method == http.MethodPost && (path == "/projects/12/git/deployments" || strings.HasSuffix(path, "/redeploy") || strings.HasSuffix(path, "/promote")):
			answer(202, `{"data":{"id":31,"kind":"production","status":"queued","branch":"main"}}`)
		case strings.HasSuffix(path, "/cancel"):
			answer(200, `{"data":{"id":31,"status":"canceled"}}`)
		case strings.HasSuffix(path, "/logs"):
			f.mu.Lock()
			next := `{"data":{"text":"","offset":0,"next_offset":0,"reset":false,"truncated":false,"done":true}}`
			if len(f.logs) > 0 {
				next, f.logs = f.logs[0], f.logs[1:]
			}
			f.mu.Unlock()
			answer(200, next)
		case r.Method == http.MethodGet && path == "/projects/12/git/deployments/31":
			answer(200, `{"data":`+f.dep+`}`)
		case r.Method == http.MethodGet && path == "/projects/12/auth/settings":
			answer(200, `{"data":`+f.auth+`,"meta":{}}`)
		case r.Method == http.MethodGet && path == "/projects/12/cron/jobs":
			answer(200, `{"data":`+f.jobs+`}`)
		case r.Method == http.MethodGet && path == "/projects/12/storage/buckets":
			answer(200, `{"data":`+f.bkts+`}`)
		case r.Method == http.MethodGet && path == "/projects/12/functions":
			answer(200, `{"data":[],"limits":{"bundle_bytes":1048576}}`)
		case r.Method == http.MethodPost && path == "/projects/12/migrations":
			answer(200, `{"data":{"applied":["0001_init.sql"],"skipped":[],"pending":["0001_init.sql"]}}`)
		case strings.HasSuffix(path, "/deploy"):
			answer(201, `{"data":{"name":"hello","version":2,"url":"https://x.example/functions/v1/hello"}}`)
		case r.Method == http.MethodDelete:
			w.WriteHeader(http.StatusNoContent)
		case r.Method == http.MethodGet:
			answer(200, `{"data":[]}`)
		default:
			answer(200, `{"data":{}}`)
		}
	})
	return f
}

func writeFile(t *testing.T, name, content string) string {
	t.Helper()
	if err := os.MkdirAll(filepath.Dir(name), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(name, []byte(content), 0o600); err != nil {
		t.Fatal(err)
	}
	return name
}

func TestBaaSGitRequests(t *testing.T) {
	f := newGitFake(t)
	token := writeFile(t, filepath.Join(t.TempDir(), "token.txt"), "github_pat_123\n")

	cases := []struct {
		args []string
		want []string
	}{
		{[]string{"git", "status", "12"}, []string{"GET /projects/12/git"}},
		{[]string{"git", "connect", "12", "--provider", "GitHub", "--repo", "acme/shop", "--token-file", token, "--site", "shop",
			"--build-command", "pnpm build", "--package-manager", "pnpm", "--env", "API=https://a.example", "--production-branch", "main", "--previews=false"},
			[]string{"PUT /projects/12/git map[previews:false production_branch:main provider:github repo:acme/shop " +
				"site:map[build_command:pnpm build env:map[API:https://a.example] name:shop package_manager:pnpm] token:github_pat_123]"}},
		{[]string{"git", "connect", "12", "--provider", "gitlab", "--repo", "acme/web/shop", "--token-file", token, "--no-site", "--root-dir", "apps/shop"},
			[]string{"PUT /projects/12/git map[no_site:true provider:gitlab repo:acme/web/shop root_dir:apps/shop token:github_pat_123]"}},
		{[]string{"git", "update", "12", "--build-command", "npm run build:prod"}, []string{
			"GET /projects/12/git",
			"PUT /projects/12/git map[site:map[build_command:npm run build:prod env:map[A:1] install_command: name:shop output_dir:dist package_manager:auto]]"}},
		{[]string{"git", "update", "12", "--server-preset", "Next-Server"}, []string{
			"GET /projects/12/git",
			"PUT /projects/12/git map[site:map[build_command:npm run build env:map[A:1] install_command: name:shop output_dir:dist package_manager:auto server_preset:next-server]]"}},
		{[]string{"git", "update", "12", "--site", "web", "--server-preset", "node", "--start-entry", "server.mjs"},
			[]string{"PUT /projects/12/git map[site:map[name:web server_preset:node start_entry:server.mjs]]"}},
		{[]string{"git", "update", "12", "--token-file", token, "--functions-dir", "fn"},
			[]string{"PUT /projects/12/git map[functions_dir:fn token:github_pat_123]"}},
		{[]string{"git", "disconnect", "12", "--yes"}, []string{"DELETE /projects/12/git"}},
		{[]string{"git", "deploy", "12"}, []string{"POST /projects/12/git/deployments"}},
		{[]string{"git", "deploy", "12", "--branch", "feature/x"}, []string{"POST /projects/12/git/deployments map[branch:feature/x]"}},
		{[]string{"git", "deployments", "12", "--kind", "preview", "--status", "failed", "--limit", "5"},
			[]string{"GET /projects/12/git/deployments?kind=preview&limit=5&status=failed"}},
		{[]string{"git", "deployment", "12", "31"}, []string{"GET /projects/12/git/deployments/31"}},
		{[]string{"git", "redeploy", "12", "31"}, []string{"POST /projects/12/git/deployments/31/redeploy"}},
		{[]string{"git", "cancel", "12", "31", "--yes"}, []string{"POST /projects/12/git/deployments/31/cancel"}},
		{[]string{"git", "promote", "12", "34", "--yes"}, []string{"POST /projects/12/git/deployments/34/promote"}},
		{[]string{"git", "previews", "12"}, []string{"GET /projects/12/git/previews"}},
		{[]string{"git", "previews", "rm", "12", "feature-x", "--yes"}, []string{"DELETE /projects/12/git/previews/feature-x"}},
	}
	for _, c := range cases {
		f.take()
		runCaptured(t, newBaaSCmd(), c.args...)
		if got := f.take(); strings.Join(got, "\n") != strings.Join(c.want, "\n") {
			t.Errorf("%s\n got: %q\nwant: %q", strings.Join(c.args, " "), got, c.want)
		}
	}
}

func TestBaaSGitStatusShowsTheConnectionAndMinutes(t *testing.T) {
	newGitFake(t)
	out := runCaptured(t, newBaaSCmd(), "git", "status", "12")
	for _, want := range []string{"acme/shop", "main", "ab12", "https://api.example/git/v1/hooks/k", "Build minutes this month 2.0 of 100",
		"builds stop when they are used up", "5 preview(s)"} {
		if !strings.Contains(out, want) {
			t.Errorf("status misses %q:\n%s", want, out)
		}
	}
}

func TestBaaSGitConnectTokenFromStdin(t *testing.T) {
	f := newGitFake(t)
	r, w, err := os.Pipe()
	if err != nil {
		t.Fatal(err)
	}
	_, _ = io.WriteString(w, "glpat-xyz\n")
	_ = w.Close()
	old := os.Stdin
	os.Stdin = r
	t.Cleanup(func() { os.Stdin = old })
	runCaptured(t, newBaaSCmd(), "git", "connect", "12", "--provider", "gitlab", "--repo", "acme/shop", "--token-file", "-")
	got := f.take()
	if len(got) != 1 || !strings.Contains(got[0], "token:glpat-xyz") {
		t.Errorf("sent %q", got)
	}
}

func TestBaaSGitRefusals(t *testing.T) {
	f := newGitFake(t)
	token := writeFile(t, filepath.Join(t.TempDir(), "token.txt"), "tok")
	empty := writeFile(t, filepath.Join(t.TempDir(), "empty.txt"), "\n")
	// Tests run without a terminal on stdin: no prompt, an error.
	devNull, _ := os.Open(os.DevNull)
	old := os.Stdin
	os.Stdin = devNull
	t.Cleanup(func() { os.Stdin = old })
	for _, c := range []struct {
		args []string
		want string
	}{
		{[]string{"git", "connect", "12", "--provider", "github", "--repo", "acme/shop"}, "the repository token is required"},
		{[]string{"git", "connect", "12", "--repo", "acme/shop", "--token-file", token}, "--repo is required, with --provider"},
		{[]string{"git", "connect", "12", "--git-connection", "17"}, "--repo is required"},
		{[]string{"git", "connect", "12", "--repo", "a/b", "--git-connection", "17", "--token-file", token}, "not both"},
		{[]string{"git", "connect", "12", "--repo", "a/b", "--git-connection", "x"}, "invalid git connection ID"},
		{[]string{"git", "connect", "12", "--provider", "bitbucket", "--repo", "acme/shop", "--token-file", token}, "github or gitlab"},
		{[]string{"git", "connect", "12", "--provider", "github", "--repo", "shop", "--token-file", token}, "expected owner/name"},
		{[]string{"git", "connect", "12", "--provider", "github", "--repo", "a/b", "--token-file", token, "--token", "x"}, "not both"},
		{[]string{"git", "connect", "12", "--provider", "github", "--repo", "a/b", "--token-file", empty}, "token is empty"},
		{[]string{"git", "connect", "12", "--provider", "github", "--repo", "a/b", "--token-file", token, "--site", "s", "--package-manager", "bun"}, "auto, npm, pnpm or yarn"},
		{[]string{"git", "connect", "12", "--provider", "github", "--repo", "a/b", "--token-file", token, "--site", "s", "--no-site"}, "cannot be combined"},
		{[]string{"git", "connect", "12", "--provider", "github", "--repo", "a/b", "--token-file", token, "--site", "s", "--env", "NOVALUE"}, "expected NAME=VALUE"},
		{[]string{"git", "connect", "12", "--provider", "github", "--repo", "a/b", "--token-file", token, "--root-dir", "../x"}, "a path inside the repository"},
		{[]string{"git", "update", "12"}, "nothing to change"},
		{[]string{"git", "update", "12", "--site", "web", "--server-preset", "rails"}, "--server-preset is static or one of"},
		{[]string{"git", "update", "12", "--site", "web", "--server-preset", "node"}, "needs --start-entry"},
		{[]string{"git", "update", "12", "--site", "web", "--server-preset", "node", "--start-entry", "/abs.js"}, "--start-entry"},
		{[]string{"git", "logs", "12", "x"}, "invalid deployment ID"},
		{[]string{"git", "cancel", "12", "x", "--yes"}, "invalid deployment ID"},
	} {
		f.take()
		if err := baasRunErr(t, c.args...); err == nil || !strings.Contains(err.Error(), c.want) {
			t.Errorf("%s: err = %v, want %q", strings.Join(c.args, " "), err, c.want)
		}
		// Only the listing that names a usable git connection may be read.
		for _, line := range f.take() {
			if line != "GET /git/connections" {
				t.Errorf("%s: sent %q", strings.Join(c.args, " "), line)
			}
		}
	}
	f.git = `{"provider":"github","repo":"acme/shop","site":null}`
	if err := baasRunErr(t, "git", "update", "12", "--output-dir", "out"); err == nil || !strings.Contains(err.Error(), "--site is required") {
		t.Errorf("site flags without a site: %v", err)
	}
}

func TestBaaSGitLogsFollowsOffsets(t *testing.T) {
	f := newGitFake(t)
	f.logs = []string{
		`{"data":{"text":"step source\n","offset":0,"next_offset":12,"reset":false,"truncated":false,"done":false}}`,
		`{"data":{"text":"","offset":12,"next_offset":12,"reset":false,"truncated":false,"done":false}}`,
		`{"data":{"text":"again from the start\n","offset":0,"next_offset":21,"reset":true,"truncated":true,"done":false}}`,
		`{"data":{"text":"built\n","offset":21,"next_offset":27,"reset":false,"truncated":false,"done":true}}`,
	}
	out := runCaptured(t, newBaaSCmd(), "git", "logs", "12", "31", "--follow")
	if !strings.Contains(out, "step source\nagain from the start\nbuilt\n") || !strings.Contains(out, "Deployment #31 (production of main) is ready.") {
		t.Errorf("logs --follow printed:\n%s", out)
	}
	want := []string{
		"GET /projects/12/git/deployments/31/logs?offset=0",
		"GET /projects/12/git/deployments/31/logs?offset=12",
		"GET /projects/12/git/deployments/31/logs?offset=12",
		"GET /projects/12/git/deployments/31/logs?offset=21",
		"GET /projects/12/git/deployments/31",
	}
	if got := f.take(); strings.Join(got, "\n") != strings.Join(want, "\n") {
		t.Errorf("requests\n got: %q\nwant: %q", got, want)
	}

	// Without --follow: what is there, and stop when nothing new comes.
	f.logs = []string{
		`{"data":{"text":"a\n","offset":0,"next_offset":2,"reset":false,"truncated":false,"done":false}}`,
		`{"data":{"text":"","offset":2,"next_offset":2,"reset":false,"truncated":false,"done":false}}`,
	}
	out = runCaptured(t, newBaaSCmd(), "git", "logs", "12", "31")
	if out != "a\n" {
		t.Errorf("logs printed %q", out)
	}
	if got := f.take(); len(got) != 2 {
		t.Errorf("logs without --follow sent %q", got)
	}
}

func TestBaaSGitDeployFollowFails(t *testing.T) {
	f := newGitFake(t)
	f.dep = `{"id":31,"kind":"preview","status":"failed","branch":"feature/x","error_code":"build_failed","error":"npm run build exited with 1"}`
	err := baasRunErr(t, "git", "deploy", "12", "--branch", "feature/x", "--follow")
	if err == nil || !strings.Contains(err.Error(), "deployment #31 failed: build_failed: npm run build exited with 1") {
		t.Errorf("deploy --follow of a failed one: %v", err)
	}
}

func TestBaaSGitDeploymentShowsSteps(t *testing.T) {
	newGitFake(t)
	out := runCaptured(t, newBaaSCmd(), "git", "deployment", "12", "31")
	for _, want := range []string{"ready", "abc", "source", `{"files":3}`, "0001_init.sql", "https://console.example/d/31"} {
		if !strings.Contains(out, want) {
			t.Errorf("deployment misses %q:\n%s", want, out)
		}
	}
}

// ─── push ────────────────────────────────────────────────────────────────────

const pushConfig = `
[auth]
site_url = "https://shop.example.com"
redirect_urls = ["https://shop.example.com/*"]
email_enabled = true

[auth.providers.google]
enabled = true
client_id = "1234.apps.example"

[storage.buckets.avatars]
public = true
file_size_limit = 5242880
allowed_mime_types = ["image/png", "image/jpeg"]

[storage.buckets.docs]

[cron.cleanup]
schedule = "0  3 * * *"
sql = "select 1"

[cron.ping]
schedule = "*/15 * * * *"
http = { url = "https://shop.example.com/api/ping", method = "post" }

[functions.hello]
verify_jwt = false
`

func pushDir(t *testing.T) string {
	dir := t.TempDir()
	writeFile(t, filepath.Join(dir, "arianet", "config.toml"), pushConfig)
	writeFile(t, filepath.Join(dir, "arianet", "migrations", "0001_init.sql"), "create table t (id int);")
	writeFile(t, filepath.Join(dir, "arianet", "functions", "hello", "index.ts"), "Deno.serve(() => new Response('hi'))")
	writeFile(t, filepath.Join(dir, "arianet", "functions", "_shared", "x.ts"), "export const x = 1")
	return dir
}

func TestBaaSPushAppliesTheBackend(t *testing.T) {
	f := newGitFake(t)
	dir := pushDir(t)
	out := runCaptured(t, newBaaSCmd(), "push", "12", "--dir", dir)
	want := []string{
		"GET /projects/12/functions",
		"POST /projects/12/migrations map[dry_run:false migrations:[map[name:0001_init.sql sql:create table t (id int);]]]",
		"GET /projects/12/auth/settings",
		"GET /projects/12/storage/buckets",
		"GET /projects/12/cron/jobs",
		"PUT /projects/12/auth/settings map[providers:map[google:map[client_id:1234.apps.example enabled:true scopes:]] " +
			"redirect_allowlist:[https://shop.example.com/*] site_url:https://shop.example.com]",
		"PUT /projects/12/storage/buckets/avatars map[allowed_mime_types:[image/png image/jpeg] file_size_limit:5242880 public:true]",
		"POST /projects/12/storage/buckets map[name:docs public:false]",
		"POST /projects/12/cron/jobs map[enabled:true http:map[body: headers:map[] method:POST timeout_ms:5000 url:https://shop.example.com/api/ping] kind:http name:ping schedule:*/15 * * * *]",
		"POST /projects/12/functions/hello/deploy?entrypoint=hello%2Findex.ts&verify_jwt=false application/zip",
	}
	if got := f.take(); strings.Join(got, "\n") != strings.Join(want, "\n") {
		t.Errorf("push\n got: %q\nwant: %q", got, want)
	}
	for _, s := range []string{"Applied 4 config change(s).", "cleanup", "unchanged", "Deployed hello version 2"} {
		if !strings.Contains(out, s) {
			t.Errorf("push output misses %q:\n%s", s, out)
		}
	}
}

func TestBaaSPushDryRunChangesNothing(t *testing.T) {
	f := newGitFake(t)
	dir := pushDir(t)
	out := runCaptured(t, newBaaSCmd(), "push", "12", "--dir", dir, "--dry-run", "--skip-migrations")
	for _, line := range f.take() {
		if !strings.HasPrefix(line, "GET ") {
			t.Errorf("dry run sent %q", line)
		}
	}
	if !strings.Contains(out, "Would deploy function hello") || !strings.Contains(out, "nothing was changed") {
		t.Errorf("dry run printed:\n%s", out)
	}
}

func TestBaaSPushRefusesABadConfigFirst(t *testing.T) {
	f := newGitFake(t)
	dir := pushDir(t)
	writeFile(t, filepath.Join(dir, "arianet", "config.toml"), "[auth]\nsite_url = \"x\"\ncolor = \"red\"\n")
	if err := baasRunErr(t, "push", "12", "--dir", dir); err == nil || !strings.Contains(err.Error(), "unknown setting auth.color") {
		t.Errorf("bad config: %v", err)
	}
	if got := f.take(); len(got) != 0 {
		t.Errorf("a refused config still sent %q", got)
	}
}

func TestParseBaaSConfig(t *testing.T) {
	cfg, err := parseBaaSConfig([]byte(pushConfig + "\n[functions.other]\nentrypoint = \"main.ts\"\n"))
	if err != nil {
		t.Fatal(err)
	}
	if *cfg.Auth.SiteURL != "https://shop.example.com" || len(cfg.Buckets) != 2 || len(cfg.Cron) != 2 || cfg.Cron[1].HTTP == nil ||
		*cfg.Functions["hello"].VerifyJWT || cfg.Functions["other"].Entrypoint != "main.ts" || *cfg.Buckets[0].FileSizeLimit != 5242880 {
		t.Errorf("parsed %+v", cfg)
	}
	for src, want := range map[string]string{
		"[auth]\nsite_url = 1\n":                                                            "auth.site_url must be a string",
		"[auth.providers.google]\nenabled = true\nsecret = \"s\"\n":                         "secrets never go in the repository",
		"[storage.buckets._x]\n":                                                            "a bucket name is",
		"[storage.buckets.a]\nfile_size_limit = -1\n":                                       "must not be negative",
		"[cron.a]\nsql = \"select 1\"\n":                                                    "cron.a.schedule is required",
		"[cron.a]\nschedule = \"* * * * *\"\n":                                              "exactly one of sql",
		"[cron.a]\nschedule = \"* * * * *\"\nsql = \"x\"\nhttp = { url = \"https://x\" }\n": "exactly one of sql",
		"[functions.Bad]\n":                                                                 "not a function name",
		"[database]\n":                                                                      "unknown setting database",
		"[auth\n":                                                                           "line 1",
		"[storage.buckets.a]\nallowed_mime_types = [1]\n":                                   "array of strings",
	} {
		if _, err := parseBaaSConfig([]byte(src)); err == nil || !strings.Contains(err.Error(), want) {
			t.Errorf("%q: err = %v, want %q", src, err, want)
		}
	}
	if _, err := parseBaaSConfig([]byte("project_id = \"abc\"\n")); err != nil {
		t.Errorf("project_id is allowed: %v", err)
	}
}

func TestDiffAuthRefusesAProviderWithoutClientID(t *testing.T) {
	on := true
	_, err := diffAuth("12", map[string]any{"providers": map[string]any{}}, &authConfig{Providers: map[string]providerConfig{"github": {Enabled: &on}}})
	if err == nil || !strings.Contains(err.Error(), "set its client_id") {
		t.Errorf("err = %v", err)
	}
}
