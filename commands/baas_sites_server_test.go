package commands

import (
	"os"
	"path/filepath"
	"regexp"
	"sort"
	"strings"
	"testing"
	"time"

	"github.com/ariaservice/arianet-cli/internal/api"
	"github.com/ariaservice/arianet-cli/internal/sitebundle"
)

// Site servers (server-side rendering, arianet-infra-tasks#5796): runtime,
// environment variables and deploys that carry a server bundle.

const webSite = `{"name":"web","url":"https://web.site.example","hostname":"web.site.example","runtime":"node","has_env":true,
	"live_deployment":{"id":46,"status":"ready","live":true,"server":{"entry":"server.js","sha256":"ab","bytes":2048}}}`

// nextApp is a Next.js app after `next build` with output: "standalone".
func nextApp(t *testing.T) string {
	t.Helper()
	dir := t.TempDir()
	for name, content := range map[string]string{
		"package.json":                       `{"dependencies":{"next":"15.1.0"}}`,
		".next/standalone/server.js":         "require('next')",
		".next/standalone/package.json":      "{}",
		".next/standalone/node_modules/x.js": "module.exports = 1",
		".next/static/chunks/main-abc.js":    "console.log(1)",
		"public/logo.svg":                    "<svg/>",
		"src/app/page.tsx":                   "export default function Page() {}",
	} {
		p := filepath.Join(dir, filepath.FromSlash(name))
		if err := os.MkdirAll(filepath.Dir(p), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(p, []byte(content), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	return dir
}

var sha256Query = regexp.MustCompile(`sha256=[0-9a-f]{64}`)

func TestBaaSSitesServerDeploy(t *testing.T) {
	f := newSitesFake(t)
	f.sites = "[" + webSite + "]"
	app := nextApp(t)
	out := runCaptured(t, newBaaSCmd(), "sites", "deploy", "12", app, "--site", "web")
	got := f.take()
	for i := range got {
		got[i] = sha256Query.ReplaceAllString(got[i], "sha256=<sum>")
	}
	want := []string{
		"GET /projects/12/sites",
		"POST /projects/12/sites/web/deployments map[server:true source:cli]",
		"PUT /sites/v1/upload/45/server?entry=server.js&sha256=<sum>&token=v1.abc application/gzip",
		"PUT /sites/v1/upload/45?token=v1.abc application/gzip",
		"POST /projects/12/sites/web/deployments/45/finalize map[promote:true]",
	}
	if strings.Join(got, "\n") != strings.Join(want, "\n") {
		t.Fatalf("requests\n got: %q\nwant: %q", got, want)
	}
	if !strings.Contains(out, "Deployment #45 of web is live (server: next-server, starts server.js).") {
		t.Errorf("deploy output:\n%s", out)
	}
	bundle := strings.Join(f.byPath["/sites/v1/upload/45/server"], "\n")
	for _, want := range []string{"server.js 0", "node_modules/x.js 0", ".next/static/chunks/main-abc.js 0", "public/logo.svg 0"} {
		if !strings.Contains(bundle, want) {
			t.Errorf("the server bundle lacks %s:\n%s", want, bundle)
		}
	}
	if strings.Contains(bundle, "page.tsx") {
		t.Errorf("the bundle holds the app's sources:\n%s", bundle)
	}
	static := f.byPath["/sites/v1/upload/45"]
	sort.Strings(static)
	if strings.Join(static, "\n") != "_next/static/chunks/main-abc.js 0 14\nlogo.svg 0 6" {
		t.Errorf("static part: %q", static)
	}
}

func TestBaaSSitesServerDeployVariants(t *testing.T) {
	f := newSitesFake(t)
	f.sites = "[" + webSite + "]"

	// Any Node.js server with its start file; the static part may be empty.
	apiDir := t.TempDir()
	if err := os.WriteFile(filepath.Join(apiDir, "server.mjs"), []byte("import http from 'node:http'"), 0o644); err != nil {
		t.Fatal(err)
	}
	runCaptured(t, newBaaSCmd(), "sites", "deploy", "12", apiDir, "--site", "web", "--server", "node", "--entry", "server.mjs")
	got := f.take()
	if len(got) != 5 || !strings.HasPrefix(got[2], "PUT /sites/v1/upload/45/server?entry=server.mjs&sha256=") {
		t.Fatalf("node preset requests: %q", got)
	}
	if b := f.byPath["/sites/v1/upload/45/server"]; len(b) != 1 || !strings.HasPrefix(b[0], "server.mjs") {
		t.Errorf("node bundle %q", b)
	}

	// A prebuilt bundle: checked, then sent as it is beside the files.
	var bundle string
	{
		dir := nextApp(t)
		bundle = filepath.Join(t.TempDir(), "server.tar.gz")
		runCaptured(t, newBaaSCmd(), "sites", "deploy", "12", dir, "--site", "web")
		f.take()
		// Rebuild the same bundle locally to deploy it prebuilt.
		srv, err := planSiteServer(dir, "", "", "")
		if err != nil {
			t.Fatal(err)
		}
		fh, err := os.Create(bundle)
		if err != nil {
			t.Fatal(err)
		}
		if _, err := sitebundle.WriteBundle(fh, srv.layout); err != nil {
			t.Fatal(err)
		}
		_ = fh.Close()
	}
	runCaptured(t, newBaaSCmd(), "sites", "deploy", "12", siteDir(t), "--site", "web", "--server-bundle", bundle, "--entry", "server.js")
	if got := f.take(); len(got) != 5 || !strings.Contains(got[2], "/server?entry=server.js&sha256=") {
		t.Fatalf("prebuilt bundle requests: %q", got)
	}

	// --create with a server build makes a node site.
	f.sites = "[]"
	runCaptured(t, newBaaSCmd(), "sites", "deploy", "12", nextApp(t), "--site", "docs", "--create")
	if got := f.take(); len(got) < 2 || got[1] != "POST /projects/12/sites map[name:docs runtime:node]" {
		t.Fatalf("create: %q", got)
	}
}

func TestBaaSSitesServerRefusals(t *testing.T) {
	f := newSitesFake(t)
	app := nextApp(t)
	static := siteDir(t)
	f.sites = `[{"name":"shop","runtime":"static"},` + webSite + `]`
	for _, c := range []struct {
		args []string
		want string
		sent []string
	}{
		{[]string{"sites", "deploy", "12", app, "--site", "shop"}, "--runtime node", []string{"GET /projects/12/sites"}},
		{[]string{"sites", "deploy", "12", static, "--site", "web"}, "holds no server build", []string{"GET /projects/12/sites"}},
		{[]string{"sites", "deploy", "12", static, "--site", "web", "--server", "auto"}, "holds no server build", nil},
		{[]string{"sites", "deploy", "12", static, "--site", "web", "--server", "deno"}, "--server is auto, none or one of", nil},
		{[]string{"sites", "deploy", "12", static, "--site", "web", "--server", "node"}, "--entry", nil},
		{[]string{"sites", "deploy", "12", static, "--site", "web", "--server", "node", "--entry", "../x.js"}, "start file", nil},
		{[]string{"sites", "deploy", "12", static, "--site", "web", "--server-bundle", "x.tar.gz"}, "needs --entry", nil},
		{[]string{"sites", "deploy", "12", static, "--site", "web", "--server-bundle", filepath.Join(static, "index.html"), "--entry", "a.js"},
			"gzip", nil},
		{[]string{"sites", "create", "12", "--name", "x", "--runtime", "deno"}, "--runtime is static or node", nil},
		{[]string{"sites", "env", "set", "12", "--site", "web", "ARIANET_KEY=1"}, "reserved", nil},
		{[]string{"sites", "env", "set", "12", "--site", "web", "PORT=3000"}, "set by the site runtime", nil},
		{[]string{"sites", "env", "set", "12", "--site", "web", "1BAD=x"}, "invalid variable name", nil},
		{[]string{"sites", "env", "set", "12", "--site", "web"}, "no variables given", nil},
		{[]string{"sites", "env", "set", "12", "--site", "web", "NOEQUALS"}, "not NAME=VALUE", nil},
	} {
		f.take()
		if err := baasRunErr(t, c.args...); err == nil || !strings.Contains(err.Error(), c.want) {
			t.Errorf("%s: err = %v, want %q", strings.Join(c.args, " "), err, c.want)
		}
		if got := f.take(); strings.Join(got, "\n") != strings.Join(c.sent, "\n") {
			t.Errorf("%s: sent %q, want %q", strings.Join(c.args, " "), got, c.sent)
		}
	}

	// The plan has no site servers: refused before a deployment is opened.
	f.servers = `{"enabled":true,"max_server_sites":0,"memory_mb":512,"cpu_millis":500,"max_replicas":2,"request_timeout_ms":30000,"compute_seconds_month":0}`
	if err := baasRunErr(t, "sites", "deploy", "12", app, "--site", "web"); err == nil || !strings.Contains(err.Error(), "plan does not include site servers") {
		t.Errorf("no site servers in the plan: %v", err)
	}
	f.servers = `{"enabled":false,"max_server_sites":0,"memory_mb":0,"cpu_millis":0,"max_replicas":0,"request_timeout_ms":0,"compute_seconds_month":0}`
	if err := baasRunErr(t, "sites", "deploy", "12", app, "--site", "web"); err == nil || !strings.Contains(err.Error(), "not available in this region") {
		t.Errorf("site servers off: %v", err)
	}
	// --server none deploys the directory as static files even with a server build in it.
	f.take()
	runCaptured(t, newBaaSCmd(), "sites", "deploy", "12", static, "--site", "shop", "--server", "none")
	if got := f.take(); len(got) != 4 || got[1] != "POST /projects/12/sites/shop/deployments map[source:cli]" {
		t.Errorf("--server none: %q", got)
	}
}

func TestBaaSSitesRuntimeAndEnvRequests(t *testing.T) {
	f := newSitesFake(t)
	f.sites = "[" + webSite + "]"
	envFile := filepath.Join(t.TempDir(), ".env")
	if err := os.WriteFile(envFile, []byte("# comment\nexport API_KEY=\"k1\"\nMODE=prod\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	for _, c := range []struct {
		args []string
		want []string
	}{
		{[]string{"sites", "create", "12", "--name", "web", "--runtime", "node"}, []string{"POST /projects/12/sites map[name:web runtime:node]"}},
		{[]string{"sites", "update", "12", "web", "--runtime", "STATIC"}, []string{"PATCH /projects/12/sites/web map[runtime:static]"}},
		{[]string{"sites", "env", "list", "12", "--site", "web"}, []string{"GET /projects/12/sites/web/env"}},
		{[]string{"sites", "env", "list", "12"}, []string{"GET /projects/12/sites", "GET /projects/12/sites/web/env"}},
		{[]string{"sites", "env", "set", "12", "--site", "web", "API_KEY=k2", "EMPTY="},
			[]string{"PUT /projects/12/sites/web/env map[env:map[API_KEY:k2 EMPTY:]]"}},
		{[]string{"sites", "env", "set", "12", "--site", "web", "--from-file", envFile, "MODE=dev"},
			[]string{"PUT /projects/12/sites/web/env map[env:map[API_KEY:k1 MODE:dev]]"}},
		{[]string{"sites", "env", "unset", "12", "API_KEY", "MODE", "--site", "web", "--yes"},
			[]string{"DELETE /projects/12/sites/web/env/API_KEY", "DELETE /projects/12/sites/web/env/MODE"}},
		{[]string{"sites", "env", "clear", "12", "--site", "web", "--yes"}, []string{"DELETE /projects/12/sites/web/env"}},
		{[]string{"sites", "deployments", "get", "12", "46", "--site", "web"}, []string{"GET /projects/12/sites/web/deployments/46"}},
	} {
		f.take()
		runCaptured(t, newBaaSCmd(), c.args...)
		if got := f.take(); strings.Join(got, "\n") != strings.Join(c.want, "\n") {
			t.Errorf("%s\n got: %q\nwant: %q", strings.Join(c.args, " "), got, c.want)
		}
	}
}

func TestBaaSSitesServerOutput(t *testing.T) {
	f := newSitesFake(t)
	f.sites = "[" + webSite + "]"
	out := runCaptured(t, newBaaSCmd(), "sites", "deployments", "get", "12", "46", "--site", "web")
	for _, want := range []string{"server.js", strings.Repeat("ab", 32), "2048"} {
		if !strings.Contains(out, want) {
			t.Errorf("deployment get misses %q:\n%s", want, out)
		}
	}
	out = runCaptured(t, newBaaSCmd(), "sites", "list", "12")
	if !strings.Contains(out, "node") || !strings.Contains(out, "Site servers 1 of 1") || !strings.Contains(out, "512 MB") {
		t.Errorf("list misses the runtime or the site servers:\n%s", out)
	}
	out = runCaptured(t, newBaaSCmd(), "sites", "env", "list", "12", "--site", "web")
	if !strings.Contains(out, "API_KEY") || !strings.Contains(out, strings.Repeat("cd", 32)) {
		t.Errorf("env list:\n%s", out)
	}
	f.servers = `{"enabled":true,"max_server_sites":0,"memory_mb":512,"cpu_millis":500,"max_replicas":2,"request_timeout_ms":30000,"compute_seconds_month":0}`
	if out := runCaptured(t, newBaaSCmd(), "sites", "list", "12"); !strings.Contains(out, "not included in the project's plan") {
		t.Errorf("list without site servers:\n%s", out)
	}
}

func TestServerRuntimeUnavailableMessage(t *testing.T) {
	msg, hints := describeError(&api.APIError{Code: "server_runtime_unavailable", Message: "Site servers are not available.", Status: 403})
	if !strings.Contains(msg, "plan does not include them") || len(hints) == 0 {
		t.Errorf("message %q, hints %q", msg, hints)
	}
}

func TestBaaSSitesLogs(t *testing.T) {
	f := newSitesFake(t)
	f.sites = "[" + webSite + "]"
	page := `{"data":[
		{"id":12,"at":"2026-12-29T10:00:02Z","kind":"request","deployment_id":46,"method":"GET","path":"/products","status":200,"duration_ms":31,"cold_start":true,"request_id":"r1"},
		{"id":11,"at":"2026-12-29T10:00:01Z","kind":"log","deployment_id":46,"level":"error","message":"boom\u001b[31m","code":"crash"}]}`
	f.logs = []string{page}
	out := runCaptured(t, newBaaSCmd(), "sites", "logs", "12", "--site", "web", "--kind", "request", "--limit", "2")
	if got := f.take(); strings.Join(got, "\n") != "GET /projects/12/sites/web/logs?kind=request&limit=2" {
		t.Errorf("requests %q", got)
	}
	lines := strings.Split(strings.TrimSpace(out), "\n")
	if len(lines) < 2 || !strings.Contains(lines[0], "ERROR boom") || !strings.Contains(lines[0], "[crash]") ||
		!strings.Contains(lines[1], "GET /products 200 31ms cold-start id=r1") || strings.Contains(out, "\x1b") {
		t.Errorf("output (oldest first, no control characters):\n%s", out)
	}
	if !strings.Contains(out, "--before 2026-12-29T10:00:01Z") {
		t.Errorf("a full page points to older records:\n%s", out)
	}

	// --follow prints only what is new, oldest first.
	old := siteLogPoll
	siteLogPoll = time.Millisecond
	reads := 0
	siteLogFollowDone = func() bool { reads++; return reads >= 1 }
	t.Cleanup(func() { siteLogPoll, siteLogFollowDone = old, nil })
	f.logs = []string{page, `{"data":[{"id":13,"at":"2026-12-29T10:00:03Z","kind":"log","deployment_id":46,"level":"info","message":"ready"},` +
		strings.TrimPrefix(strings.TrimSpace(page), `{"data":[`)}
	f.take()
	out = runCaptured(t, newBaaSCmd(), "sites", "logs", "12", "--site", "web", "--follow")
	if strings.Count(out, "boom") != 1 || strings.Count(out, "ready") != 1 || strings.Index(out, "boom") > strings.Index(out, "ready") {
		t.Errorf("follow output:\n%s", out)
	}
	if got := f.take(); len(got) != 2 || got[1] != "GET /projects/12/sites/web/logs?limit=500" {
		t.Errorf("follow requests %q", got)
	}

	for _, c := range []struct {
		args []string
		want string
	}{
		{[]string{"sites", "logs", "12", "--site", "web", "--kind", "debug"}, "--kind is request or log"},
		{[]string{"sites", "logs", "12", "--site", "web", "--limit", "0"}, "--limit is 1 to 500"},
		{[]string{"sites", "logs", "12", "--site", "web", "--before", "yesterday"}, "RFC 3339"},
		{[]string{"sites", "logs", "12", "--site", "web", "--before", "2026-12-29T10:00:00Z", "--follow"}, "cannot be combined"},
	} {
		if err := baasRunErr(t, c.args...); err == nil || !strings.Contains(err.Error(), c.want) {
			t.Errorf("%s: %v, want %q", strings.Join(c.args, " "), err, c.want)
		}
	}
}
