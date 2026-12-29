package mcp

import (
	"archive/tar"
	"bytes"
	"compress/gzip"
	"errors"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func copyTree(t *testing.T, src, dst string) {
	t.Helper()
	err := filepath.Walk(src, func(p string, info os.FileInfo, err error) error {
		if err != nil {
			return err
		}
		rel, _ := filepath.Rel(src, p)
		target := filepath.Join(dst, rel)
		if info.IsDir() {
			return os.MkdirAll(target, 0o755)
		}
		b, err := os.ReadFile(p)
		if err != nil {
			return err
		}
		return os.WriteFile(target, b, 0o644)
	})
	if err != nil {
		t.Fatal(err)
	}
}

func tarNames(t *testing.T, gz []byte) []string {
	t.Helper()
	zr, err := gzip.NewReader(bytes.NewReader(gz))
	if err != nil {
		t.Fatal(err)
	}
	tr := tar.NewReader(zr)
	var names []string
	for {
		h, err := tr.Next()
		if err == io.EOF {
			return names
		}
		if err != nil {
			t.Fatal(err)
		}
		names = append(names, h.Name)
	}
}

// TestPlanAndDeploy runs analyze, plan and deploy for a Vite SPA with SQL
// migrations against a fake API, confirming each step with a token.
func TestPlanAndDeploy(t *testing.T) {
	old := pollEvery
	pollEvery = 10 * time.Millisecond
	t.Cleanup(func() { pollEvery = old })

	dir := t.TempDir()
	copyTree(t, filepath.Join("analyze", "testdata", "vite-spa"), dir)

	f := newFakeAPI(t)
	f.json("GET /baas/v1/plans", 200, `{"data":[{"code":"pro","price_monthly":2500000,"currency":"IRR","free":false},{"code":"free","price_monthly":0,"currency":"IRR","free":true}]}`)
	f.json("GET /sms/v1/prices", 200, `{"data":{"per_message":120,"currency":"IRR"}}`)
	projects := 0
	f.routes["POST /baas/v1/projects"] = func(w http.ResponseWriter, r *http.Request, body string) {
		projects++
		if !strings.Contains(body, `"plan":"free"`) || r.Header.Get("Idempotency-Key") == "" {
			t.Errorf("project order: %s", body)
		}
		w.WriteHeader(202)
		_, _ = w.Write([]byte(`{"data":{"id":12,"ref":"abc","state":"provisioning"},"action":{"id":1}}`))
	}
	polls := 0
	f.routes["GET /baas/v1/projects/12"] = func(w http.ResponseWriter, r *http.Request, _ string) {
		polls++
		state := "provisioning"
		if polls > 1 {
			state = "active"
		}
		_, _ = w.Write([]byte(`{"data":{"id":12,"state":"` + state + `","endpoint":"https://abc.baas.test"}}`))
	}
	f.json("POST /baas/v1/projects/12/keys/anon/reveal", 200, `{"data":{"kind":"anon","kid":"k","key":"anon-123"}}`)
	f.json("POST /baas/v1/projects/12/sites", 201, `{"data":{"name":"todo-app","url":"https://todo-app.sites.test"}}`)
	f.json("POST /baas/v1/projects/12/sites/todo-app/deployments", 201,
		`{"data":{"deployment":{"id":7,"status":"uploading"},"upload":{"url":"`+f.srv.URL+`/upload/7","method":"PUT","headers":{"X-Upload":"1"},"max_bytes":1000000,"max_files":100}}}`)
	var uploaded []byte
	f.routes["PUT /upload/7"] = func(w http.ResponseWriter, r *http.Request, body string) {
		if r.Header.Get("Authorization") != "" || r.Header.Get("X-Upload") != "1" {
			t.Error("the upload URL gets its own headers and never the API token")
		}
		uploaded = []byte(body)
		w.WriteHeader(200)
	}
	f.json("POST /baas/v1/projects/12/sites/todo-app/deployments/7/finalize", 200, `{"data":{"id":7,"status":"ready","live":true}}`)
	var migrationBodies []string
	f.routes["POST /baas/v1/projects/12/migrations"] = func(w http.ResponseWriter, r *http.Request, body string) {
		migrationBodies = append(migrationBodies, body)
		_, _ = w.Write([]byte(`{"data":{"applied":[{"name":"0001_todos"}]}}`))
	}

	c, _ := startServer(t, f, Options{Dir: dir}, nil)

	r := c.call("analyze", nil)
	if !strings.Contains(r.text(), `"framework": "react"`) {
		t.Fatalf("analyze: %s", r.text())
	}
	r = c.call("plan", nil)
	planID, _ := r.Structured["plan_id"].(string)
	if planID == "" || projects != 0 || !strings.Contains(r.text(), "Nothing was created") {
		t.Fatalf("plan: %s", r.text())
	}
	for _, want := range []string{"free plan", "todo.example.com", "arianet/migrations", "VITE_BAAS", "Per-message prices"} {
		if !strings.Contains(r.text(), want) {
			t.Errorf("plan lacks %q:\n%s", want, r.text())
		}
	}

	step := func(wantInConfirmation string) {
		t.Helper()
		r := c.call("deploy", map[string]any{"plan_id": planID})
		tok, _ := r.Structured["confirm_token"].(string)
		if tok == "" || !strings.Contains(r.text(), wantInConfirmation) {
			t.Fatalf("expected a confirmation about %q: %s", wantInConfirmation, r.text())
		}
		r = c.call("deploy", map[string]any{"plan_id": planID, "confirm_token": tok})
		if r.IsError {
			t.Fatalf("step failed: %s", r.text())
		}
	}

	step("COSTS MONEY") // the project
	if projects != 1 {
		t.Fatalf("projects ordered: %d", projects)
	}
	env, err := os.ReadFile(filepath.Join(dir, ".env.production.local"))
	if err != nil || !strings.Contains(string(env), "VITE_BAAS_ANON_KEY=anon-123") || !strings.Contains(string(env), "VITE_BAAS_URL=https://abc.baas.test") {
		t.Fatalf("app config: %s %v", env, err)
	}

	// The site is created, then deploy waits for the build.
	r = c.call("deploy", map[string]any{"plan_id": planID})
	tok := r.Structured["confirm_token"].(string)
	r = c.call("deploy", map[string]any{"plan_id": planID, "confirm_token": tok})
	if !strings.Contains(r.text(), "run `pnpm build`") || f.called("POST /baas/v1/projects/12/sites") != 1 {
		t.Fatalf("waiting for the build: %s", r.text())
	}
	r = c.call("deploy", map[string]any{"plan_id": planID})
	if r.Structured != nil || !strings.Contains(r.text(), "[waiting]") {
		t.Fatalf("no confirmation before the build exists: %s", r.text())
	}

	// "Build" the site, with a file that must never be uploaded.
	_ = os.MkdirAll(filepath.Join(dir, "dist", "assets"), 0o755)
	_ = os.WriteFile(filepath.Join(dir, "dist", "index.html"), []byte("<html>"), 0o644)
	_ = os.WriteFile(filepath.Join(dir, "dist", "assets", "app.js"), []byte("x"), 0o644)
	_ = os.WriteFile(filepath.Join(dir, "dist", ".env"), []byte("SECRET=1"), 0o644)
	step("Upload dist")
	if names := strings.Join(tarNames(t, uploaded), ","); names != "assets/app.js,index.html" {
		t.Errorf("uploaded %s", names)
	}

	step("DESTRUCTIVE") // the migrations, after a dry run
	if len(migrationBodies) != 2 || !strings.Contains(migrationBodies[0], `"dry_run":true`) || strings.Contains(migrationBodies[1], "dry_run") {
		t.Fatalf("migrations: %v", migrationBodies)
	}

	r = c.call("deploy", map[string]any{"plan_id": planID})
	if !strings.Contains(r.text(), "Deploy finished") {
		t.Fatalf("done: %s", r.text())
	}
	m, err := ReadManifest(dir)
	if err != nil || m == nil || m.BaaS == nil || m.BaaS.ProjectID != 12 || len(m.BaaS.Sites) != 1 || m.BaaS.Sites[0].Deployment != 7 ||
		m.BaaS.Sites[0].URL != "https://todo-app.sites.test" || m.BaaS.Migrations != "arianet/migrations" {
		t.Fatalf("manifest: %+v %v", m, err)
	}
	raw, _ := os.ReadFile(filepath.Join(dir, ManifestFile))
	if strings.Contains(string(raw), "anon-123") {
		t.Error("arianet.toml holds no keys")
	}

	// Planning again reuses what arianet.toml lists.
	r = c.call("plan", nil)
	if !strings.Contains(r.text(), "existing BaaS project #12") {
		t.Errorf("replan: %s", r.text())
	}

	// status reads the manifest.
	f.json("GET /baas/v1/projects/12/sites/todo-app", 200, `{"data":{"url":"https://todo-app.sites.test","live_deployment":{"id":7,"status":"ready"}}}`)
	if r := c.call("status", nil); !strings.Contains(r.text(), `"state": "active"`) || !strings.Contains(r.text(), `"id": 7`) {
		t.Errorf("status: %s", r.text())
	}

	// rollback: the ready deployment before the live one.
	f.json("GET /baas/v1/projects/12/sites/todo-app/deployments", 200, `{"data":[{"id":7,"status":"ready","live":true},{"id":6,"status":"failed"},{"id":5,"status":"ready"}]}`)
	f.json("POST /baas/v1/projects/12/sites/todo-app/deployments/5/promote", 200, `{"data":{"id":5,"live":true}}`)
	r = c.call("rollback", nil)
	if !strings.Contains(r.text(), "deployments/5/promote") {
		t.Fatalf("rollback confirmation: %s", r.text())
	}
	r = c.call("rollback", map[string]any{"confirm_token": r.Structured["confirm_token"]})
	if r.IsError || f.called("POST /baas/v1/projects/12/sites/todo-app/deployments/5/promote") != 1 {
		t.Fatalf("rollback: %s", r.text())
	}
	if m, _ := ReadManifest(dir); m.BaaS.Sites[0].Deployment != 5 {
		t.Errorf("rollback recorded: %+v", m.BaaS.Sites[0])
	}

	// logs.
	f.json("GET /baas/v1/projects/12/logs", 200, `{"data":[{"id":1,"status":500,"path":"/rest/v1/todos"}]}`)
	if r := c.call("logs", map[string]any{"limit": 10}); !strings.Contains(r.text(), "/rest/v1/todos") {
		t.Errorf("logs: %s", r.text())
	}
	if r := c.call("connect-git", nil); !strings.Contains(r.text(), "coming soon") {
		t.Errorf("connect-git: %s", r.text())
	}
}

func TestPlanServer(t *testing.T) {
	dir := t.TempDir()
	copyTree(t, filepath.Join("analyze", "testdata", "fullstack"), dir)
	f := newFakeAPI(t)
	f.json("GET /baas/v1/plans", 200, `{"data":[{"code":"free","price_monthly":0,"currency":"IRR","free":true}]}`)
	f.json("GET /vps/v1/plans", 200, `{"data":[
		{"id":1,"name":"tiny","ram_mb":512,"cpu_cores":1,"disk_gb":10,"datacenters":["thr"],"billing":[{"mode":"monthly","price":{"amount":"500000","currency":"IRR"}}]},
		{"id":2,"name":"small","ram_mb":2048,"cpu_cores":1,"disk_gb":40,"datacenters":["thr","tbz"],"sold_out_datacenters":["thr"],"billing":[{"mode":"monthly","price":{"amount":"1500000","currency":"IRR"}}]},
		{"id":3,"name":"big","ram_mb":8192,"cpu_cores":4,"disk_gb":160,"datacenters":["thr"],"billing":[{"mode":"monthly","price":{"amount":"6000000","currency":"IRR"}}]}]}`)
	f.json("GET /vps/v1/images", 200, `{"data":[{"image":"debian-12","name":"Debian"},{"image":"ubuntu-22.04","name":"Ubuntu 22.04"},{"image":"ubuntu-24.04","name":"Ubuntu 24.04"}]}`)
	f.json("GET /cloud/v1/plans", 200, `{"data":[{"id":9,"name":"c2","ram_mb":4096,"vcpu":2,"monthly_price":3000000,"currency":"IRR","is_active":true,"datacenter":"ovh","availability":{"available":true,"known":true}}]}`)
	c, _ := startServer(t, f, Options{Dir: dir}, nil)
	r := c.call("plan", map[string]any{"location": "iran"})
	text := r.text()
	for _, want := range []string{"vps server", "small", "tbz", "ubuntu-24.04", "1,500,000 IRR per month", "cloud plan c2", "renders on a server"} {
		if !strings.Contains(text, want) {
			t.Errorf("plan lacks %q:\n%s", want, text)
		}
	}
	if got := r.Structured["estimated_monthly"]; got != 1500000.0 {
		t.Errorf("estimated monthly %v", got)
	}
}

func TestMergeDotenv(t *testing.T) {
	fp := filepath.Join(t.TempDir(), ".env")
	_ = os.WriteFile(fp, []byte("# mine\nFOO=1\nVITE_BAAS_URL=old\n"), 0o644)
	b, err := mergeDotenv(fp, [][2]string{{"VITE_BAAS_URL", "new"}, {"VITE_BAAS_ANON_KEY", "k"}})
	if err != nil {
		t.Fatal(err)
	}
	if got := string(b); !strings.HasPrefix(got, "# mine\nFOO=1\nVITE_BAAS_URL=new\n") || !strings.HasSuffix(got, "VITE_BAAS_ANON_KEY=k\n") {
		t.Errorf("merged:\n%s", got)
	}
}

// TestPlanAndDeploySiteServer runs a Next.js app with ssr baas: a BaaS site
// with runtime node whose deployment carries the standalone server bundle
// (arianet-infra-tasks#5796).
func TestPlanAndDeploySiteServer(t *testing.T) {
	old := pollEvery
	pollEvery = 10 * time.Millisecond
	t.Cleanup(func() { pollEvery = old })

	dir := t.TempDir()
	write := func(rel, content string) {
		p := filepath.Join(dir, filepath.FromSlash(rel))
		_ = os.MkdirAll(filepath.Dir(p), 0o755)
		if err := os.WriteFile(p, []byte(content), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	write("package.json", `{"name":"shop","scripts":{"build":"next build"},"dependencies":{"next":"15.1.0","react":"19.0.0"}}`)
	write("app/page.tsx", "export default function Page() { return null }")

	f := newFakeAPI(t)
	f.json("GET /baas/v1/plans", 200, `{"data":[{"code":"pro","price_monthly":2500000,"currency":"IRR","free":false}]}`)
	f.routes["POST /baas/v1/projects"] = func(w http.ResponseWriter, r *http.Request, body string) {
		w.WriteHeader(202)
		_, _ = w.Write([]byte(`{"data":{"id":12,"ref":"abc","state":"active","endpoint":"https://abc.baas.test"},"action":{"id":1}}`))
	}
	f.json("GET /baas/v1/projects/12", 200, `{"data":{"id":12,"state":"active","endpoint":"https://abc.baas.test"}}`)
	f.json("POST /baas/v1/projects/12/keys/anon/reveal", 200, `{"data":{"kind":"anon","kid":"k","key":"anon-123"}}`)
	var siteBody string
	f.routes["POST /baas/v1/projects/12/sites"] = func(w http.ResponseWriter, r *http.Request, body string) {
		siteBody = body
		w.WriteHeader(201)
		_, _ = w.Write([]byte(`{"data":{"name":"shop","url":"https://shop.sites.test","runtime":"node"}}`))
	}
	var openBody string
	f.routes["POST /baas/v1/projects/12/sites/shop/deployments"] = func(w http.ResponseWriter, r *http.Request, body string) {
		openBody = body
		w.WriteHeader(201)
		_, _ = w.Write([]byte(`{"data":{"deployment":{"id":7,"status":"uploading"},"upload":{"url":"` + f.srv.URL + `/upload/7","method":"PUT",
			"headers":{},"max_bytes":1000000,"max_files":100,
			"server":{"url":"` + f.srv.URL + `/upload/7/server?token=t","method":"PUT","headers":{},"max_bytes":1000000}}}}`))
	}
	var order []string
	var bundle, files []byte
	var serverQuery string
	f.routes["PUT /upload/7/server"] = func(w http.ResponseWriter, r *http.Request, body string) {
		order = append(order, "server")
		bundle, serverQuery = []byte(body), r.URL.RawQuery
		w.WriteHeader(201)
	}
	f.routes["PUT /upload/7"] = func(w http.ResponseWriter, r *http.Request, body string) {
		order = append(order, "files")
		files = []byte(body)
		w.WriteHeader(201)
	}
	f.json("POST /baas/v1/projects/12/sites/shop/deployments/7/finalize", 200, `{"data":{"id":7,"status":"ready","live":true}}`)

	c, _ := startServer(t, f, Options{Dir: dir}, nil)
	r := c.call("plan", nil)
	if !strings.Contains(r.text(), "renders on a server") || !strings.Contains(r.text(), "ssr baas") {
		t.Fatalf("default plan: %s", r.text())
	}
	r = c.call("plan", map[string]any{"ssr": "baas"})
	planID, _ := r.Structured["plan_id"].(string)
	if planID == "" || !strings.Contains(r.text(), "runtime node") || strings.Contains(r.text(), "vps server") {
		t.Fatalf("plan with ssr baas: %s", r.text())
	}

	advance := func() callResult {
		t.Helper()
		r := c.call("deploy", map[string]any{"plan_id": planID})
		if tok, _ := r.Structured["confirm_token"].(string); tok != "" {
			r = c.call("deploy", map[string]any{"plan_id": planID, "confirm_token": tok})
		}
		if r.IsError {
			t.Fatalf("deploy: %s", r.text())
		}
		return r
	}
	for i := 0; i < 4 && !strings.Contains(r.text(), "standalone"); i++ {
		r = advance()
	}
	if !strings.Contains(r.text(), `output: \"standalone\"`) && !strings.Contains(r.text(), `output: "standalone"`) {
		t.Fatalf("waiting for the standalone build: %s", r.text())
	}
	if !strings.Contains(siteBody, `"runtime":"node"`) {
		t.Errorf("site created as %s", siteBody)
	}

	// "next build" with output: "standalone".
	write(".next/standalone/server.js", "require('next')")
	write(".next/standalone/node_modules/next/index.js", "x")
	write(".next/static/chunks/main.js", "chunk")
	write("public/favicon.ico", "ico")
	advance()
	if !strings.Contains(openBody, `"server":true`) || strings.Join(order, ",") != "server,files" {
		t.Fatalf("open %s, uploads %v", openBody, order)
	}
	if !strings.Contains(serverQuery, "entry=server.js") || !strings.Contains(serverQuery, "sha256=") {
		t.Errorf("server query %q", serverQuery)
	}
	if names := strings.Join(tarNames(t, bundle), ","); !strings.Contains(names, "server.js") || !strings.Contains(names, ".next/static/chunks/main.js") {
		t.Errorf("bundle %s", names)
	}
	if names := strings.Join(tarNames(t, files), ","); names != "_next/static/chunks/main.js,favicon.ico" {
		t.Errorf("static files %s", names)
	}
	for i := 0; i < 3; i++ {
		if r = c.call("deploy", map[string]any{"plan_id": planID}); strings.Contains(r.text(), "Deploy finished") {
			break
		}
		if tok, _ := r.Structured["confirm_token"].(string); tok != "" {
			c.call("deploy", map[string]any{"plan_id": planID, "confirm_token": tok})
		}
	}
	m, err := ReadManifest(dir)
	if err != nil || m == nil || m.BaaS == nil || len(m.BaaS.Sites) != 1 || m.BaaS.Sites[0].Runtime != "node" ||
		m.BaaS.Sites[0].Server != "next-server" || m.BaaS.Sites[0].Deployment != 7 {
		t.Fatalf("manifest: %+v %v", m, err)
	}

	// logs of the site server.
	f.json("GET /baas/v1/projects/12/sites/shop/logs", 200, `{"data":[{"id":1,"at":"2026-12-29T10:00:00Z","kind":"log","deployment_id":7,"level":"error","message":"boom"}]}`)
	if r := c.call("logs", map[string]any{"source": "site_server", "limit": 5}); !strings.Contains(r.text(), "boom") {
		t.Errorf("site server logs: %s", r.text())
	}
}

func TestSiteServerErr(t *testing.T) {
	err := siteServerErr(errors.New("HTTP 403 server_runtime_unavailable: Site servers are not available."))
	if !strings.Contains(err.Error(), "does not include site servers") {
		t.Errorf("%v", err)
	}
	if siteServerErr(nil) != nil {
		t.Error("nil stays nil")
	}
}
