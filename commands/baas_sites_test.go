package commands

import (
	"archive/tar"
	"bytes"
	"compress/gzip"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"sync"
	"testing"

	"github.com/ariaservice/arianet-cli/internal/api"
)

// Sites (arianet-infra-tasks#1373): every command against a fake BaaS API
// and a fake upload server, and the archive packer on its own.

// sitesFake answers like the BaaS API (under /baas/v1) and the sites upload
// server, and records each request as "METHOD /path?query body".
type sitesFake struct {
	mu       sync.Mutex
	got      []string
	entries  []string // the uploaded archive's entries, as "name typeflag size"
	contents map[string]string
	upload   *httptest.Server
	limits   string              // GET /sites limits
	sites    string              // GET /sites data
	site     string              // GET /sites/shop data
	servers  string              // GET /sites servers (site servers, #5796)
	byPath   map[string][]string // each upload's entries, by URL path
	logs     []string            // GET /sites/{site}/logs answers, in turn (the last repeats)
}

func (f *sitesFake) record(t *testing.T, r *http.Request, prefix string) {
	raw, _ := io.ReadAll(r.Body)
	line := r.Method + " " + strings.TrimPrefix(r.URL.Path, prefix)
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
		before := len(f.entries)
		f.readArchive(t, raw)
		f.mu.Lock()
		if f.byPath == nil {
			f.byPath = map[string][]string{}
		}
		f.byPath[r.URL.Path] = append([]string(nil), f.entries[before:]...)
		f.mu.Unlock()
	}
	f.mu.Lock()
	f.got = append(f.got, line)
	f.mu.Unlock()
}

func (f *sitesFake) readArchive(t *testing.T, raw []byte) {
	zr, err := gzip.NewReader(bytes.NewReader(raw))
	if err != nil {
		t.Errorf("upload is not gzip: %v", err)
		return
	}
	tr := tar.NewReader(zr)
	f.contents = map[string]string{}
	for {
		h, err := tr.Next()
		if err == io.EOF {
			return
		}
		if err != nil {
			t.Errorf("upload is not a tar: %v", err)
			return
		}
		b, _ := io.ReadAll(tr)
		f.entries = append(f.entries, fmt.Sprintf("%s %c %d", h.Name, h.Typeflag, h.Size))
		f.contents[h.Name] = string(b)
	}
}

func newSitesFake(t *testing.T) *sitesFake {
	f := &sitesFake{
		limits: `{"max_sites":3,"deployment_bytes":1048576,"deployment_files":100,"storage_bytes":5242880,"egress_bytes_month":1073741824,"hard":true}`,
		sites:  `[{"name":"shop","url":"https://shop.site.example","hostname":"shop.site.example","spa_fallback":true,"clean_urls":false,"headers":[],"redirects":[],"live_deployment":{"id":42,"status":"ready","live":true}}]`,
		site: `{"name":"shop","url":"https://shop.site.example","hostname":"shop.site.example","live_deployment":{"id":42,"status":"ready","live":true},
			"deployments":[{"id":44,"status":"failed","live":false},{"id":43,"status":"ready","live":false},{"id":42,"status":"ready","live":true},
			{"id":41,"status":"uploading","live":false},{"id":40,"status":"ready","live":false},{"id":39,"status":"ready","live":false}],"domains":[]}`,
		servers: `{"enabled":true,"max_server_sites":1,"memory_mb":512,"cpu_millis":500,"max_replicas":2,"request_timeout_ms":30000,"compute_seconds_month":0}`,
	}
	f.upload = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("Authorization") != "" || r.Header.Get(api.RegionHeader) != "" {
			t.Errorf("the upload carries the API's headers: %v", r.Header)
		}
		f.record(t, r, "")
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusCreated)
		if strings.HasSuffix(r.URL.Path, "/server") {
			_, _ = io.WriteString(w, `{"deployment_id":45,"server":{"entry":"server.js","sha256":"x","bytes":1,"node":"22"}}`)
			return
		}
		_, _ = io.WriteString(w, `{"deployment_id":45,"file_count":3,"bytes":30}`)
	}))
	t.Cleanup(f.upload.Close)
	productTestServer(t, "table", api.BaaSPrefix, func(w http.ResponseWriter, r *http.Request) {
		path := strings.TrimPrefix(r.URL.Path, api.BaaSPrefix)
		f.record(t, r, api.BaaSPrefix)
		answer := func(status int, body string) {
			w.WriteHeader(status)
			_, _ = io.WriteString(w, body)
		}
		switch {
		case r.Method == http.MethodGet && path == "/projects/12/sites":
			answer(200, `{"data":`+f.sites+`,"limits":`+f.limits+`,"servers":`+f.servers+`,"usage":{"storage_bytes":1024,"egress_bytes_month":2048},"domain":"site.example","enabled":true}`)
		case r.Method == http.MethodPost && path == "/projects/12/sites":
			answer(201, `{"data":{"name":"docs","url":"https://docs.site.example","live_deployment":null}}`)
		case r.Method == http.MethodGet && path == "/projects/12/sites/web/deployments/46":
			answer(200, `{"data":{"id":46,"status":"ready","live":true,"source":"cli","file_count":2,"bytes":20,
				"server":{"entry":"server.js","sha256":"`+strings.Repeat("ab", 32)+`","bytes":2048}}}`)
		case r.Method == http.MethodGet && strings.HasSuffix(path, "/logs"):
			f.mu.Lock()
			body := `{"data":[]}`
			if len(f.logs) > 0 {
				body = f.logs[0]
				if len(f.logs) > 1 {
					f.logs = f.logs[1:]
				}
			}
			f.mu.Unlock()
			answer(200, body)
		case r.Method == http.MethodGet && strings.HasSuffix(path, "/env"):
			answer(200, `{"data":[{"name":"API_KEY","digest":"`+strings.Repeat("cd", 32)+`","updated_at":"2026-12-29T10:00:00Z"}]}`)
		case r.Method == http.MethodPut && strings.HasSuffix(path, "/env"):
			answer(200, `{"data":[{"name":"API_KEY","digest":"`+strings.Repeat("cd", 32)+`","updated_at":"2026-12-29T10:00:00Z"}]}`)
		case r.Method == http.MethodGet && path == "/projects/12/sites/shop":
			answer(200, `{"data":`+f.site+`}`)
		case r.Method == http.MethodPost && strings.HasSuffix(path, "/deployments"):
			server := ""
			if strings.Contains(f.lastLine(), "server:true") {
				server = `,"server":{"url":"` + f.upload.URL + `/sites/v1/upload/45/server?token=v1.abc","method":"PUT",
					"headers":{"Content-Type":"application/gzip"},"max_bytes":1048576}`
			}
			answer(201, `{"data":{"deployment":{"id":45,"status":"uploading"},"upload":{"url":"`+f.upload.URL+`/sites/v1/upload/45?token=v1.abc",
				"method":"PUT","headers":{"Content-Type":"application/gzip"},"expires_at":"2026-11-29T10:00:00Z","max_bytes":1048576,"max_files":100`+server+`}}}`)
		case strings.HasSuffix(path, "/finalize"):
			answer(200, `{"data":{"id":45,"status":"ready","live":true,"file_count":3,"bytes":30}}`)
		case strings.HasSuffix(path, "/promote"):
			answer(200, `{"data":{"name":"shop","url":"https://shop.site.example","live_deployment":{"id":43}}}`)
		case r.Method == http.MethodDelete:
			w.WriteHeader(http.StatusNoContent)
		case r.Method == http.MethodGet:
			answer(200, `{"data":[]}`)
		default:
			answer(200, `{"data":{"id":7,"hostname":"www.example.com","state":"pending","records":[]}}`)
		}
	})
	return f
}

func (f *sitesFake) lastLine() string {
	f.mu.Lock()
	defer f.mu.Unlock()
	if len(f.got) == 0 {
		return ""
	}
	return f.got[len(f.got)-1]
}

func (f *sitesFake) take() []string {
	f.mu.Lock()
	defer f.mu.Unlock()
	got := f.got
	f.got = nil
	return got
}

// siteDir is a small build output.
func siteDir(t *testing.T) string {
	t.Helper()
	dir := t.TempDir()
	for name, content := range map[string]string{
		"index.html":             "<h1>hi</h1>",
		"assets/app-1a2b3c4d.js": "console.log(1)",
		"assets/app.js.map":      "{}",
		"about/index.html":       "<p>about</p>",
	} {
		p := filepath.Join(dir, filepath.FromSlash(name))
		if err := os.MkdirAll(filepath.Dir(p), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(p, []byte(content), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	if err := os.WriteFile(filepath.Join(dir, siteIgnoreFile), []byte("# maps stay home\n*.map\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	return dir
}

func TestBaaSSitesRequests(t *testing.T) {
	f := newSitesFake(t)
	dir := siteDir(t)
	upload := "PUT /sites/v1/upload/45?token=v1.abc application/gzip"

	cases := []struct {
		args []string
		want []string
	}{
		{[]string{"sites", "list", "12"}, []string{"GET /projects/12/sites"}},
		{[]string{"sites", "get", "12", "shop"}, []string{"GET /projects/12/sites/shop"}},
		{[]string{"sites", "create", "12", "--name", "docs", "--spa-fallback", "--header", "/assets/* Cache-Control: public, max-age=600",
			"--redirect", "/old/* /new 308", "--redirect", "/a /b"},
			[]string{"POST /projects/12/sites map[headers:[map[name:Cache-Control path:/assets/* value:public, max-age=600]] name:docs " +
				"redirects:[map[from:/old/* status:308 to:/new] map[from:/a to:/b]] spa_fallback:true]"}},
		{[]string{"sites", "update", "12", "shop", "--name", "store", "--clean-urls", "--spa-fallback=false", "--clear-redirects"},
			[]string{"PATCH /projects/12/sites/shop map[clean_urls:true name:store redirects:[] spa_fallback:false]"}},
		{[]string{"sites", "delete", "12", "shop", "--yes"}, []string{"DELETE /projects/12/sites/shop"}},
		{[]string{"sites", "deploy", "12", dir, "--site", "shop"}, []string{
			"GET /projects/12/sites",
			"POST /projects/12/sites/shop/deployments map[source:cli]",
			upload,
			"POST /projects/12/sites/shop/deployments/45/finalize map[promote:true]"}},
		{[]string{"sites", "deploy", "12", dir, "--site", "shop", "--no-promote"}, []string{
			"GET /projects/12/sites",
			"POST /projects/12/sites/shop/deployments map[source:cli]",
			upload,
			"POST /projects/12/sites/shop/deployments/45/finalize map[promote:false]"}},
		{[]string{"sites", "deploy", "12", dir, "--site", "docs", "--create"}, []string{
			"GET /projects/12/sites",
			"POST /projects/12/sites map[name:docs]",
			"POST /projects/12/sites/docs/deployments map[source:cli]",
			upload,
			"POST /projects/12/sites/docs/deployments/45/finalize map[promote:true]"}},
		{[]string{"sites", "deployments", "12", "--site", "shop"}, []string{"GET /projects/12/sites/shop/deployments"}},
		{[]string{"sites", "deployments", "12"}, []string{"GET /projects/12/sites", "GET /projects/12/sites/shop/deployments"}},
		{[]string{"sites", "deployments", "get", "12", "43", "--site", "shop"}, []string{"GET /projects/12/sites/shop/deployments/43"}},
		{[]string{"sites", "deployments", "delete", "12", "43", "--site", "shop", "--yes"}, []string{"DELETE /projects/12/sites/shop/deployments/43"}},
		{[]string{"sites", "rollback", "12", "--site", "shop"},
			[]string{"GET /projects/12/sites/shop", "POST /projects/12/sites/shop/deployments/40/promote"}},
		{[]string{"sites", "rollback", "12", "43", "--site", "shop"}, []string{"POST /projects/12/sites/shop/deployments/43/promote"}},
		{[]string{"sites", "promote", "12", "43", "--site", "shop"}, []string{"POST /projects/12/sites/shop/deployments/43/promote"}},
		{[]string{"sites", "domains", "add", "12", "www.example.com", "--site", "shop"},
			[]string{"POST /projects/12/domains map[hostname:www.example.com site:shop]"}},
	}
	for _, c := range cases {
		f.take()
		runCaptured(t, newBaaSCmd(), c.args...)
		if got := f.take(); strings.Join(got, "\n") != strings.Join(c.want, "\n") {
			t.Errorf("%s\n got: %q\nwant: %q", strings.Join(c.args, " "), got, c.want)
		}
	}
}

func TestBaaSSitesDeployUploadsTheDirectory(t *testing.T) {
	f := newSitesFake(t)
	dir := siteDir(t)
	out := runCaptured(t, newBaaSCmd(), "sites", "deploy", "12", dir, "--site", "shop")
	if !strings.Contains(out, "Deployment #45 of shop is live.") || !strings.Contains(out, "https://shop.site.example") {
		t.Errorf("deploy prints the live URL:\n%s", out)
	}
	sort.Strings(f.entries)
	want := []string{"about/index.html 0 12", "assets/app-1a2b3c4d.js 0 14", "index.html 0 11"}
	if strings.Join(f.entries, "\n") != strings.Join(want, "\n") {
		t.Errorf("archive entries\n got: %q\nwant: %q", f.entries, want)
	}
	if f.contents["index.html"] != "<h1>hi</h1>" {
		t.Errorf("index.html = %q", f.contents["index.html"])
	}
}

func TestBaaSSitesLinkedProject(t *testing.T) {
	f := newSitesFake(t)
	dir := inTempDir(t)
	if err := os.MkdirAll(filepath.Join(dir, "arianet", ".baas"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "arianet", ".baas", "project.json"), []byte(`{"project_id":"12","name":"shop"}`), 0o644); err != nil {
		t.Fatal(err)
	}
	site := siteDir(t)
	for _, c := range []struct {
		args []string
		want string
	}{
		{[]string{"sites", "list"}, "GET /projects/12/sites"},
		{[]string{"sites", "get", "shop"}, "GET /projects/12/sites/shop"},
		{[]string{"sites", "deploy", site, "--site", "shop"}, "GET /projects/12/sites"},
		{[]string{"sites", "rollback", "43", "--site", "shop"}, "POST /projects/12/sites/shop/deployments/43/promote"},
		{[]string{"sites", "domains", "add", "www.example.com", "--site", "shop"}, "POST /projects/12/domains map[hostname:www.example.com site:shop]"},
	} {
		f.take()
		runCaptured(t, newBaaSCmd(), c.args...)
		if got := f.take(); len(got) == 0 || got[0] != c.want {
			t.Errorf("%s: got %q, want first %q", strings.Join(c.args, " "), got, c.want)
		}
	}
}

func TestBaaSSitesListShowsTheLimits(t *testing.T) {
	newSitesFake(t)
	out := runCaptured(t, newBaaSCmd(), "sites", "list", "12")
	for _, want := range []string{"shop", "https://shop.site.example", "42", "Sites 1 of 3", "1.0 MiB", "100 files"} {
		if !strings.Contains(out, want) {
			t.Errorf("list misses %q:\n%s", want, out)
		}
	}
}

func TestBaaSSitesRefusals(t *testing.T) {
	f := newSitesFake(t)
	dir := siteDir(t)
	f.limits = `{"deployment_bytes":10,"deployment_files":100}`
	for _, c := range []struct {
		args []string
		want string
		sent []string
	}{
		{[]string{"sites", "deploy", "12", dir}, "--site is required", nil},
		{[]string{"sites", "deploy", "12", filepath.Join(dir, "missing"), "--site", "shop"}, "no such file", nil},
		{[]string{"sites", "deploy", "12", filepath.Join(dir, "index.html"), "--site", "shop"}, "not a directory", nil},
		{[]string{"sites", "deploy", "12", t.TempDir(), "--site", "shop"}, "nothing to deploy", nil},
		{[]string{"sites", "deploy", "12", dir, "--site", "shop"}, "the plan allows 10 B", []string{"GET /projects/12/sites"}},
		{[]string{"sites", "rollback", "12"}, "--site is required", nil},
		{[]string{"sites", "rollback", "12", "x", "--site", "shop"}, "invalid deployment ID", nil},
		{[]string{"sites", "deployments", "delete", "12", "x", "--site", "shop", "--yes"}, "invalid deployment ID", nil},
		{[]string{"sites", "domains", "add", "12", "www.example.com"}, "--site is required", nil},
		{[]string{"sites", "create", "12", "--name", "x", "--header", "nocolon"}, "expected '<path> <Name>: <value>'", nil},
		{[]string{"sites", "create", "12", "--name", "x", "--redirect", "/only"}, "expected '<from> <to> [status]'", nil},
		{[]string{"sites", "update", "12", "shop", "--header", "/* X-A: 1", "--clear-headers"}, "cannot be combined", nil},
	} {
		f.take()
		if err := baasRunErr(t, c.args...); err == nil || !strings.Contains(err.Error(), c.want) {
			t.Errorf("%s: err = %v, want %q", strings.Join(c.args, " "), err, c.want)
		}
		if got := f.take(); strings.Join(got, "\n") != strings.Join(c.sent, "\n") {
			t.Errorf("%s: sent %q, want %q", strings.Join(c.args, " "), got, c.sent)
		}
	}

	f.limits = `{"deployment_bytes":1048576,"deployment_files":100}`
	if err := baasRunErr(t, "sites", "deploy", "12", dir, "--site", "blog"); err == nil || !strings.Contains(err.Error(), "--create") {
		t.Errorf("unknown site without --create: %v", err)
	}
	f.site = `{"name":"shop","live_deployment":{"id":40,"status":"ready","live":true},"deployments":[{"id":41,"status":"ready"},{"id":40,"status":"ready","live":true}]}`
	if err := baasRunErr(t, "sites", "rollback", "12", "--site", "shop"); err == nil || !strings.Contains(err.Error(), "no ready deployment older") {
		t.Errorf("rollback without an earlier one: %v", err)
	}
	f.site = `{"name":"shop","live_deployment":null,"deployments":[]}`
	if err := baasRunErr(t, "sites", "rollback", "12", "--site", "shop"); err == nil || !strings.Contains(err.Error(), "no live deployment") {
		t.Errorf("rollback without a live one: %v", err)
	}
}

// ─── the packer ──────────────────────────────────────────────────────────────

func TestScanSiteSkipsLinksAndIgnoredPaths(t *testing.T) {
	dir := t.TempDir()
	write := func(name, content string) {
		p := filepath.Join(dir, filepath.FromSlash(name))
		if err := os.MkdirAll(filepath.Dir(p), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(p, []byte(content), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	write("index.html", "home")
	write("a/b/c.txt", "deep")
	write("app.js.map", "map")
	write("private/secret.txt", "no")
	write("sub/private/kept.txt", "yes")
	write("drafts/x.md", "no")
	write(".git/config", "no")
	write(".well-known/security.txt", "yes")
	write(".DS_Store", "no")
	write(siteIgnoreFile, "# comment\n\n*.map\n/private/\ndrafts/\n")
	if err := os.Symlink("index.html", filepath.Join(dir, "link.html")); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(filepath.Join(dir, "a"), filepath.Join(dir, "linkdir")); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink("/etc/passwd", filepath.Join(dir, "passwd")); err != nil {
		t.Fatal(err)
	}

	pk, err := scanSite(dir)
	if err != nil {
		t.Fatal(err)
	}
	var paths []string
	for _, f := range pk.Files {
		paths = append(paths, f.Path)
	}
	want := []string{".well-known/security.txt", "a/b/c.txt", "index.html", "sub/private/kept.txt"}
	if strings.Join(paths, ",") != strings.Join(want, ",") {
		t.Errorf("files %q, want %q", paths, want)
	}
	sort.Strings(pk.Skipped)
	if strings.Join(pk.Skipped, ",") != "link.html,linkdir,passwd" {
		t.Errorf("skipped %q", pk.Skipped)
	}
	if pk.Bytes != int64(len("yes")+len("deep")+len("home")+len("yes")) {
		t.Errorf("bytes %d", pk.Bytes)
	}

	var buf bytes.Buffer
	if err := writeSiteArchive(&buf, pk); err != nil {
		t.Fatal(err)
	}
	zr, err := gzip.NewReader(&buf)
	if err != nil {
		t.Fatal(err)
	}
	tr := tar.NewReader(zr)
	var names []string
	for {
		h, err := tr.Next()
		if err == io.EOF {
			break
		}
		if err != nil {
			t.Fatal(err)
		}
		if h.Typeflag != tar.TypeReg || h.Mode != 0o644 || h.Uid != 0 || h.Uname != "" {
			t.Errorf("%s: type %c mode %o uid %d uname %q", h.Name, h.Typeflag, h.Mode, h.Uid, h.Uname)
		}
		if strings.HasPrefix(h.Name, "/") || strings.Contains("/"+h.Name+"/", "/../") || strings.HasPrefix(h.Name, "./") {
			t.Errorf("unsafe entry %q", h.Name)
		}
		names = append(names, h.Name)
	}
	if strings.Join(names, ",") != strings.Join(want, ",") {
		t.Errorf("entries %q", names)
	}

	// The same files give the same archive.
	var again bytes.Buffer
	_ = writeSiteArchive(&again, pk)
	var first bytes.Buffer
	_ = writeSiteArchive(&first, pk)
	if !bytes.Equal(first.Bytes(), again.Bytes()) {
		t.Error("the archive is not reproducible")
	}
}

func TestScanSiteFollowsALinkedRoot(t *testing.T) {
	dir := t.TempDir()
	real := filepath.Join(dir, "real")
	if err := os.MkdirAll(real, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(real, "index.html"), []byte("x"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(real, filepath.Join(dir, "dist")); err != nil {
		t.Fatal(err)
	}
	pk, err := scanSite(filepath.Join(dir, "dist"))
	if err != nil || len(pk.Files) != 1 || pk.Files[0].Path != "index.html" {
		t.Fatalf("pk %+v, err %v", pk, err)
	}
}

func TestSitePackLimits(t *testing.T) {
	pk := &sitePack{Files: []siteFile{{Path: "a", Size: 600}, {Path: "b", Size: 600}}, Bytes: 1200}
	for _, c := range []struct {
		maxBytes, maxFiles int64
		want               string
	}{
		{0, 0, ""},
		{1200, 2, ""},
		{1199, 0, "the plan allows 1.2 KiB"},
		{0, 1, "has 2 files; the plan allows 1"},
	} {
		err := pk.check(c.maxBytes, c.maxFiles)
		if (c.want == "") != (err == nil) || (err != nil && !strings.Contains(err.Error(), c.want)) {
			t.Errorf("check(%d, %d) = %v, want %q", c.maxBytes, c.maxFiles, err, c.want)
		}
	}
	if err := (&sitePack{}).check(0, 0); err == nil || !strings.Contains(err.Error(), "nothing to deploy") {
		t.Errorf("empty: %v", err)
	}
}

func TestCheckSitePath(t *testing.T) {
	for _, ok := range []string{"index.html", "a/b/c.js", ".well-known/x", "a b/ü.txt", strings.Repeat("x", 255)} {
		if err := checkSitePath(ok); err != nil {
			t.Errorf("%q refused: %v", ok, err)
		}
	}
	for _, bad := range []string{"", "/abs", "a/../b", "..", "./a", "a//b", "a\\b", "a\x01b", "a\x7fb",
		strings.Repeat("x", 256), strings.Repeat("a/", 600)} {
		if err := checkSitePath(bad); err == nil {
			t.Errorf("%q accepted", bad)
		}
	}
}

func TestSiteBytes(t *testing.T) {
	for n, want := range map[int64]string{0: "0 B", 1023: "1023 B", 1024: "1.0 KiB", 1536: "1.5 KiB", 100 << 20: "100.0 MiB", 1 << 30: "1.0 GiB"} {
		if got := siteBytes(n); got != want {
			t.Errorf("siteBytes(%d) = %q, want %q", n, got, want)
		}
	}
}

func TestPreviousReady(t *testing.T) {
	deps := []deploymentInfo{{ID: 5, Status: "ready"}, {ID: 4, Status: "ready", Live: true}, {ID: 3, Status: "failed"}, {ID: 2, Status: "ready"}}
	if got := previousReady(deps); got != "2" {
		t.Errorf("previousReady = %q", got)
	}
	if got := previousReady(deps[:3]); got != "" {
		t.Errorf("none older: %q", got)
	}
}
