// Package analyze inspects a local project directory and describes the app
// in it: frontends and their frameworks, backend runtimes, Docker files,
// databases, migrations, mobile apps and the environment variables the code
// reads (names only, never values). It only reads files.
package analyze

import (
	"bufio"
	"encoding/json"
	"fmt"
	"io/fs"
	"net/url"
	"os"
	"path"
	"path/filepath"
	"regexp"
	"sort"
	"strings"

	"gopkg.in/yaml.v3"
)

// Report is what Analyze found.
type Report struct {
	Root       string      `json:"root"`
	Name       string      `json:"name"`
	Components []Component `json:"components"`
	Docker     *Docker     `json:"docker,omitempty"`
	Databases  []string    `json:"databases,omitempty"`
	Migrations []Migration `json:"migrations,omitempty"`
	EnvVars    []EnvVar    `json:"env_vars,omitempty"`
	Domains    []string    `json:"domains,omitempty"`
	Needs      Needs       `json:"needs"`
	// Manifest is the existing arianet.toml, when there is one.
	Manifest string   `json:"manifest,omitempty"`
	Notes    []string `json:"notes,omitempty"`
}

// Component is one deployable part of the project.
type Component struct {
	Path      string   `json:"path"` // relative to the root, "." for the root
	Kind      string   `json:"kind"` // frontend | backend | mobile | static | functions
	Framework string   `json:"framework,omitempty"`
	Runtime   string   `json:"runtime,omitempty"`
	Platforms []string `json:"platforms,omitempty"` // mobile: android, ios, web
	// Rendering is a frontend's mode: spa, static or ssr (needs a server).
	Rendering      string   `json:"rendering,omitempty"`
	PackageManager string   `json:"package_manager,omitempty"`
	Build          string   `json:"build,omitempty"`
	Output         string   `json:"output,omitempty"` // build output, relative to Path
	Start          string   `json:"start,omitempty"`
	Dockerfile     string   `json:"dockerfile,omitempty"`
	Evidence       []string `json:"evidence"`
}

// Docker lists Dockerfiles and compose services.
type Docker struct {
	Dockerfiles []string         `json:"dockerfiles,omitempty"`
	Compose     []string         `json:"compose_files,omitempty"`
	Services    []ComposeService `json:"services,omitempty"`
}

// ComposeService is one service of a compose file.
type ComposeService struct {
	Name    string   `json:"name"`
	Image   string   `json:"image,omitempty"`
	Build   string   `json:"build,omitempty"`
	Kind    string   `json:"kind"` // app | database | cache | queue | storage | search | other
	Ports   []string `json:"ports,omitempty"`
	EnvVars []string `json:"env_vars,omitempty"`
}

// Migration is a directory of database migrations.
type Migration struct {
	Path  string `json:"path"`
	Tool  string `json:"tool"`
	Files int    `json:"files"`
	// SQL is true when the migrations are plain .sql files a BaaS project
	// can apply as they are (arianet baas db push).
	SQL bool `json:"sql"`
}

// EnvVar is an environment variable the project reads.
type EnvVar struct {
	Name    string   `json:"name"`
	Sources []string `json:"sources"`
	// Secret is true for names that look like credentials: they never go
	// into frontend code.
	Secret bool `json:"secret,omitempty"`
	// Public is true for a name the frontend build exposes to browsers
	// (VITE_, NEXT_PUBLIC_, ...).
	Public bool `json:"public,omitempty"`
}

// Needs are the backend capabilities the app appears to use.
type Needs struct {
	Database  bool     `json:"database"`
	Auth      bool     `json:"auth"`
	Storage   bool     `json:"storage"`
	SMS       bool     `json:"sms"`
	Realtime  bool     `json:"realtime"`
	Functions bool     `json:"functions"`
	Evidence  []string `json:"evidence,omitempty"`
}

const (
	maxDepth   = 5
	maxEntries = 40000
	maxScan    = 4000
	maxScanLen = 512 << 10
	maxEnvVars = 300
)

var skipDirs = map[string]bool{
	"node_modules": true, ".git": true, "vendor": true, "dist": true, "build": true, "out": true,
	".next": true, ".nuxt": true, ".output": true, ".svelte-kit": true, "target": true, "Pods": true,
	".dart_tool": true, ".gradle": true, ".idea": true, ".vscode": true, ".venv": true, "venv": true,
	"__pycache__": true, "coverage": true, ".cache": true, ".turbo": true, ".expo": true, "bin": true,
	"obj": true, ".terraform": true, "tmp": true, ".pnpm-store": true, ".yarn": true, "storage": true,
}

type walker struct {
	root    string
	files   []string // relative, slash separated
	dirs    []string
	entries int
	notes   []string
}

// Analyze inspects dir.
func Analyze(dir string) (*Report, error) {
	abs, err := filepath.Abs(dir)
	if err != nil {
		return nil, err
	}
	st, err := os.Stat(abs)
	if err != nil {
		return nil, err
	}
	if !st.IsDir() {
		return nil, fmt.Errorf("%s is not a directory", abs)
	}
	w := &walker{root: abs}
	if err := w.walk(); err != nil {
		return nil, err
	}
	rep := &Report{Root: abs, Name: filepath.Base(abs)}
	rep.Notes = w.notes
	a := &analysis{w: w, rep: rep, env: map[string]*EnvVar{}}
	a.run()
	return rep, nil
}

func (w *walker) walk() error {
	return filepath.WalkDir(w.root, func(p string, d fs.DirEntry, err error) error {
		if err != nil {
			if p == w.root {
				return err
			}
			return nil
		}
		rel, _ := filepath.Rel(w.root, p)
		rel = filepath.ToSlash(rel)
		if d.IsDir() {
			if rel == "." {
				return nil
			}
			if skipDirs[d.Name()] || (strings.HasPrefix(d.Name(), ".") && d.Name() != ".github") {
				return filepath.SkipDir
			}
			if strings.Count(rel, "/") >= maxDepth {
				return filepath.SkipDir
			}
			// An Xcode project is a directory; record it and do not descend.
			if strings.HasSuffix(d.Name(), ".xcodeproj") || strings.HasSuffix(d.Name(), ".xcworkspace") {
				w.dirs = append(w.dirs, rel)
				return filepath.SkipDir
			}
			w.dirs = append(w.dirs, rel)
			return nil
		}
		w.entries++
		if w.entries > maxEntries {
			w.notes = append(w.notes, fmt.Sprintf("stopped after %d files; the analysis may be incomplete", maxEntries))
			return filepath.SkipAll
		}
		if d.Type()&fs.ModeSymlink != 0 {
			return nil
		}
		w.files = append(w.files, rel)
		return nil
	})
}

type analysis struct {
	w    *walker
	rep  *Report
	env  map[string]*EnvVar
	deps map[string]map[string]bool // component path -> dependency names
}

func (a *analysis) read(rel string) []byte {
	b, err := os.ReadFile(filepath.Join(a.w.root, filepath.FromSlash(rel)))
	if err != nil || len(b) > maxScanLen*4 {
		return nil
	}
	return b
}

func (a *analysis) exists(rel string) bool {
	_, err := os.Stat(filepath.Join(a.w.root, filepath.FromSlash(rel)))
	return err == nil
}

func dirOf(rel string) string {
	d := path.Dir(rel)
	if d == "" {
		return "."
	}
	return d
}

func join(dir, name string) string {
	if dir == "." {
		return name
	}
	return dir + "/" + name
}

func (a *analysis) run() {
	a.deps = map[string]map[string]bool{}
	byDir := map[string][]string{}
	for _, f := range a.w.files {
		byDir[dirOf(f)] = append(byDir[dirOf(f)], path.Base(f))
	}
	dirs := make([]string, 0, len(byDir))
	for d := range byDir {
		dirs = append(dirs, d)
	}
	sort.Strings(dirs)
	has := func(dir, name string) bool {
		for _, n := range byDir[dir] {
			if n == name {
				return true
			}
		}
		return false
	}

	// Mobile roots first: their android/ and ios/ folders are not apps of
	// their own.
	mobileRoots := map[string]bool{}
	for _, d := range dirs {
		if has(d, "pubspec.yaml") && strings.Contains(string(a.read(join(d, "pubspec.yaml"))), "flutter") {
			mobileRoots[d] = true
		}
		if has(d, "package.json") {
			pj := parsePackageJSON(a.read(join(d, "package.json")))
			if pj.has("react-native") || pj.has("expo") {
				mobileRoots[d] = true
			}
		}
	}
	underMobile := func(d string) bool {
		for root := range mobileRoots {
			if d != root && (root == "." || strings.HasPrefix(d, root+"/")) {
				return true
			}
		}
		return false
	}

	for _, d := range dirs {
		if underMobile(d) {
			continue
		}
		switch {
		case has(d, "pubspec.yaml") && mobileRoots[d]:
			a.flutter(d, byDir)
		case has(d, "package.json"):
			a.node(d, has)
		}
		if has(d, "go.mod") {
			a.goMod(d)
		}
		if has(d, "requirements.txt") || has(d, "pyproject.toml") || has(d, "Pipfile") {
			a.python(d, has)
		}
		if has(d, "composer.json") {
			a.php(d)
		}
		if has(d, "Gemfile") {
			a.ruby(d)
		}
		if has(d, "pom.xml") || has(d, "build.gradle") || has(d, "build.gradle.kts") {
			a.jvm(d, has)
		}
		if has(d, "Cargo.toml") {
			a.rust(d)
		}
		if has(d, "deno.json") || has(d, "deno.jsonc") {
			a.add(Component{Path: d, Kind: "backend", Runtime: "deno", Evidence: []string{join(d, "deno.json")}})
		}
		for _, n := range byDir[d] {
			if strings.HasSuffix(n, ".csproj") {
				a.dotnet(d, n)
			}
		}
	}
	// Native iOS apps (outside Flutter / React Native).
	for _, d := range a.w.dirs {
		if strings.HasSuffix(d, ".xcodeproj") && !underMobile(d) && !mobileRoots[dirOf(d)] {
			a.add(Component{Path: dirOf(d), Kind: "mobile", Framework: "ios-native", Runtime: "swift", Platforms: []string{"ios"}, Evidence: []string{d}})
		}
	}
	// A plain static site: index.html with no build at the root or in a
	// public/site/www folder.
	if len(a.rep.Components) == 0 || !a.hasKind("frontend") {
		for _, d := range []string{".", "public", "site", "www", "docs"} {
			if has(d, "index.html") && !has(d, "package.json") && !a.hasComponentAt(d) {
				a.add(Component{Path: d, Kind: "static", Rendering: "static", Output: ".", Evidence: []string{join(d, "index.html")}})
				break
			}
		}
	}
	// Edge functions of a BaaS project (arianet/functions/<name>/).
	for _, d := range a.w.dirs {
		if d == "arianet/functions" || strings.HasSuffix(d, "/arianet/functions") {
			a.add(Component{Path: d, Kind: "functions", Runtime: "deno", Evidence: []string{d}})
			a.rep.Needs.Functions = true
		}
	}

	a.docker(byDir)
	a.migrations(byDir)
	a.envVars(byDir)
	a.domains()
	if a.exists("arianet.toml") {
		a.rep.Manifest = "arianet.toml"
	}
	a.needs()
	sort.SliceStable(a.rep.Components, func(i, j int) bool {
		if a.rep.Components[i].Path != a.rep.Components[j].Path {
			return a.rep.Components[i].Path < a.rep.Components[j].Path
		}
		return a.rep.Components[i].Kind < a.rep.Components[j].Kind
	})
	if pj := parsePackageJSON(a.read("package.json")); pj.Name != "" {
		a.rep.Name = pj.Name
	}
}

func (a *analysis) add(c Component) {
	a.rep.Components = append(a.rep.Components, c)
}

func (a *analysis) hasKind(kind string) bool {
	for _, c := range a.rep.Components {
		if c.Kind == kind {
			return true
		}
	}
	return false
}

func (a *analysis) hasComponentAt(d string) bool {
	for _, c := range a.rep.Components {
		if c.Path == d {
			return true
		}
	}
	return false
}

func (a *analysis) noteDeps(dir string, names ...string) {
	if a.deps[dir] == nil {
		a.deps[dir] = map[string]bool{}
	}
	for _, n := range names {
		a.deps[dir][strings.ToLower(n)] = true
	}
}

// ─── Node / JavaScript ───────────────────────────────────────────────────────

type packageJSON struct {
	Name       string            `json:"name"`
	Homepage   string            `json:"homepage"`
	Scripts    map[string]string `json:"scripts"`
	Deps       map[string]string `json:"dependencies"`
	DevDeps    map[string]string `json:"devDependencies"`
	Workspaces json.RawMessage   `json:"workspaces"`
}

func parsePackageJSON(b []byte) packageJSON {
	var p packageJSON
	_ = json.Unmarshal(b, &p)
	return p
}

func (p packageJSON) has(name string) bool {
	if _, ok := p.Deps[name]; ok {
		return true
	}
	_, ok := p.DevDeps[name]
	return ok
}

func (p packageJSON) hasPrefix(prefix string) bool {
	for k := range p.Deps {
		if strings.HasPrefix(k, prefix) {
			return true
		}
	}
	for k := range p.DevDeps {
		if strings.HasPrefix(k, prefix) {
			return true
		}
	}
	return false
}

func (a *analysis) packageManager(d string, has func(string, string) bool) string {
	for _, dir := range []string{d, "."} {
		switch {
		case has(dir, "pnpm-lock.yaml"):
			return "pnpm"
		case has(dir, "yarn.lock"):
			return "yarn"
		case has(dir, "bun.lockb"), has(dir, "bun.lock"):
			return "bun"
		case has(dir, "package-lock.json"):
			return "npm"
		}
	}
	return "npm"
}

func (a *analysis) configText(d string, names ...string) string {
	var b strings.Builder
	for _, n := range names {
		for _, ext := range []string{".js", ".mjs", ".cjs", ".ts", ".mts"} {
			b.Write(a.read(join(d, n+ext)))
		}
	}
	return b.String()
}

var (
	nextExport   = regexp.MustCompile(`output\s*:\s*['"]export['"]`)
	nuxtNoSSR    = regexp.MustCompile(`ssr\s*:\s*false`)
	astroServer  = regexp.MustCompile(`output\s*:\s*['"](server|hybrid)['"]`)
	viteOutDir   = regexp.MustCompile(`outDir\s*:\s*['"]([^'"]+)['"]`)
	nextDistDir  = regexp.MustCompile(`distDir\s*:\s*['"]([^'"]+)['"]`)
	angularOutDP = regexp.MustCompile(`"outputPath"\s*:\s*"([^"]+)"`)
)

func (a *analysis) node(d string, has func(string, string) bool) {
	pj := parsePackageJSON(a.read(join(d, "package.json")))
	var names []string
	for k := range pj.Deps {
		names = append(names, k)
	}
	for k := range pj.DevDeps {
		names = append(names, k)
	}
	a.noteDeps(d, names...)
	pm := a.packageManager(d, has)
	run := func(script string) string {
		if _, ok := pj.Scripts[script]; !ok {
			return ""
		}
		if pm == "npm" {
			return "npm run " + script
		}
		return pm + " " + script
	}
	ev := []string{join(d, "package.json")}

	// Mobile.
	if pj.has("expo") || pj.has("react-native") {
		fw := "react-native"
		if pj.has("expo") {
			fw = "expo"
		}
		plats := []string{}
		if pj.has("expo") || a.exists(join(d, "android")) {
			plats = append(plats, "android")
		}
		if pj.has("expo") || a.exists(join(d, "ios")) {
			plats = append(plats, "ios")
		}
		if pj.has("react-native-web") {
			plats = append(plats, "web")
		}
		a.add(Component{Path: d, Kind: "mobile", Framework: fw, Runtime: "node", Platforms: plats, PackageManager: pm, Evidence: ev})
		return
	}
	if pj.has("@capacitor/core") || pj.has("@ionic/core") || pj.hasPrefix("@ionic/") {
		a.add(Component{Path: d, Kind: "mobile", Framework: "capacitor", Runtime: "node", Platforms: []string{"android", "ios", "web"}, PackageManager: pm, Evidence: ev})
	}

	fe := Component{Path: d, Kind: "frontend", Runtime: "node", PackageManager: pm, Build: run("build"), Evidence: ev}
	switch {
	case pj.has("next"):
		fe.Framework, fe.Rendering, fe.Output = "next", "ssr", ".next"
		cfg := a.configText(d, "next.config")
		if nextExport.MatchString(cfg) {
			fe.Rendering, fe.Output = "static", "out"
			if m := nextDistDir.FindStringSubmatch(cfg); m != nil {
				fe.Output = m[1]
			}
		}
		fe.Start = run("start")
	case pj.has("nuxt") || pj.has("nuxt3"):
		fe.Framework, fe.Rendering, fe.Output = "nuxt", "ssr", ".output"
		if nuxtNoSSR.MatchString(a.configText(d, "nuxt.config")) || strings.Contains(pj.Scripts["build"], "generate") {
			fe.Rendering, fe.Output = "spa", ".output/public"
			if g := run("generate"); g != "" {
				fe.Build = g
			}
		}
	case pj.hasPrefix("@remix-run/") || pj.hasPrefix("@react-router/dev"):
		fe.Framework, fe.Rendering, fe.Output = "remix", "ssr", "build"
	case pj.has("@sveltejs/kit"):
		fe.Framework, fe.Rendering, fe.Output = "sveltekit", "ssr", ".svelte-kit"
		if pj.has("@sveltejs/adapter-static") {
			fe.Rendering, fe.Output = "static", "build"
		}
	case pj.has("astro"):
		fe.Framework, fe.Rendering, fe.Output = "astro", "static", "dist"
		if astroServer.MatchString(a.configText(d, "astro.config")) {
			fe.Rendering = "ssr"
		}
	case pj.has("gatsby"):
		fe.Framework, fe.Rendering, fe.Output = "gatsby", "static", "public"
	case pj.has("@docusaurus/core"):
		fe.Framework, fe.Rendering, fe.Output = "docusaurus", "static", "build"
	case pj.has("vitepress"):
		fe.Framework, fe.Rendering, fe.Output = "vitepress", "static", ".vitepress/dist"
	case pj.has("@angular/core"):
		fe.Framework, fe.Rendering, fe.Output = "angular", "spa", "dist"
		if m := angularOutDP.FindStringSubmatch(string(a.read(join(d, "angular.json")))); m != nil {
			fe.Output = strings.TrimPrefix(m[1], "./")
		}
	case pj.has("react-scripts"):
		fe.Framework, fe.Rendering, fe.Output = "react", "spa", "build"
	case pj.has("vue"):
		fe.Framework, fe.Rendering, fe.Output = "vue", "spa", "dist"
	case pj.has("svelte"):
		fe.Framework, fe.Rendering, fe.Output = "svelte", "spa", "dist"
	case pj.has("solid-js"):
		fe.Framework, fe.Rendering, fe.Output = "solid", "spa", "dist"
	case pj.has("preact"):
		fe.Framework, fe.Rendering, fe.Output = "preact", "spa", "dist"
	case pj.has("react") && (pj.has("vite") || pj.has("@vitejs/plugin-react") || pj.has("@vitejs/plugin-react-swc")):
		fe.Framework, fe.Rendering, fe.Output = "react", "spa", "dist"
	case pj.has("react") && (pj.has("parcel") || pj.has("webpack")):
		fe.Framework, fe.Rendering, fe.Output = "react", "spa", "dist"
	case pj.has("vite"):
		fe.Framework, fe.Rendering, fe.Output = "vite", "spa", "dist"
	}
	if fe.Framework != "" {
		if pj.has("vite") || fe.Framework == "vue" || fe.Framework == "svelte" || fe.Framework == "solid" {
			if m := viteOutDir.FindStringSubmatch(a.configText(d, "vite.config")); m != nil {
				fe.Output = strings.TrimPrefix(m[1], "./")
			}
		}
		a.add(fe)
	}

	be := ""
	for _, n := range []string{"@nestjs/core", "express", "fastify", "koa", "@hapi/hapi", "hono", "elysia", "@adonisjs/core", "restify", "socket.io"} {
		if pj.has(n) {
			be = strings.TrimPrefix(strings.TrimPrefix(n, "@nestjs/"), "@hapi/")
			if n == "@nestjs/core" {
				be = "nestjs"
			}
			if n == "@adonisjs/core" {
				be = "adonis"
			}
			break
		}
	}
	// Next/Nuxt bundle their own server; express next to them is usually
	// the custom server of the same app.
	if be != "" && fe.Rendering != "ssr" {
		runtime := "node"
		if pj.has("elysia") || pm == "bun" {
			runtime = "bun"
		}
		start := run("start")
		if start == "" {
			start = run("serve")
		}
		a.add(Component{Path: d, Kind: "backend", Framework: be, Runtime: runtime, PackageManager: pm, Build: run("build"), Start: start, Evidence: ev})
	}
}

// ─── Other runtimes ──────────────────────────────────────────────────────────

func (a *analysis) flutter(d string, byDir map[string][]string) {
	text := string(a.read(join(d, "pubspec.yaml")))
	var plats []string
	for _, p := range []string{"android", "ios", "web", "macos", "windows", "linux"} {
		if a.exists(join(d, p)) {
			plats = append(plats, p)
		}
	}
	a.noteDeps(d, yamlDeps(text)...)
	a.add(Component{Path: d, Kind: "mobile", Framework: "flutter", Runtime: "dart", Platforms: plats, Build: "flutter build", Evidence: []string{join(d, "pubspec.yaml")}})
}

func yamlDeps(text string) []string {
	var doc struct {
		Deps    map[string]any `yaml:"dependencies"`
		DevDeps map[string]any `yaml:"dev_dependencies"`
	}
	_ = yaml.Unmarshal([]byte(text), &doc)
	var out []string
	for k := range doc.Deps {
		out = append(out, k)
	}
	return out
}

func containsAny(text string, words ...string) string {
	lower := strings.ToLower(text)
	for _, w := range words {
		if strings.Contains(lower, w) {
			return w
		}
	}
	return ""
}

func (a *analysis) goMod(d string) {
	text := string(a.read(join(d, "go.mod")))
	fw := ""
	switch containsAny(text, "github.com/gin-gonic/gin", "github.com/labstack/echo", "github.com/gofiber/fiber", "github.com/go-chi/chi", "github.com/gorilla/mux", "connectrpc.com", "google.golang.org/grpc") {
	case "github.com/gin-gonic/gin":
		fw = "gin"
	case "github.com/labstack/echo":
		fw = "echo"
	case "github.com/gofiber/fiber":
		fw = "fiber"
	case "github.com/go-chi/chi":
		fw = "chi"
	case "github.com/gorilla/mux":
		fw = "gorilla"
	case "connectrpc.com", "google.golang.org/grpc":
		fw = "grpc"
	}
	a.noteDeps(d, goDeps(text)...)
	a.add(Component{Path: d, Kind: "backend", Framework: fw, Runtime: "go", Build: "go build ./...", Evidence: []string{join(d, "go.mod")}})
}

func goDeps(text string) []string {
	var out []string
	for _, l := range strings.Split(text, "\n") {
		f := strings.Fields(strings.TrimSpace(l))
		if len(f) >= 2 && strings.Contains(f[0], ".") {
			out = append(out, f[0])
		}
		if len(f) >= 3 && f[0] == "require" {
			out = append(out, f[1])
		}
	}
	return out
}

func (a *analysis) python(d string, has func(string, string) bool) {
	var text strings.Builder
	var ev []string
	for _, n := range []string{"requirements.txt", "pyproject.toml", "Pipfile"} {
		if has(d, n) {
			text.Write(a.read(join(d, n)))
			ev = append(ev, join(d, n))
		}
	}
	t := text.String()
	fw := ""
	for _, c := range []string{"django", "fastapi", "flask", "starlette", "sanic", "aiohttp", "tornado", "streamlit"} {
		if containsAny(t, c) != "" {
			fw = c
			break
		}
	}
	a.noteDeps(d, strings.Fields(strings.NewReplacer("=", " ", ">", " ", "<", " ", "\"", " ", "'", " ", ",", " ", "[", " ", "]", " ").Replace(strings.ToLower(t)))...)
	if fw == "" && !has(d, "manage.py") && !has(d, "main.py") && !has(d, "app.py") && !has(d, "wsgi.py") {
		// A Python library or tool, not a service.
		return
	}
	if has(d, "manage.py") {
		fw = "django"
	}
	a.add(Component{Path: d, Kind: "backend", Framework: fw, Runtime: "python", Evidence: ev})
}

func (a *analysis) php(d string) {
	var c struct {
		Require map[string]string `json:"require"`
	}
	_ = json.Unmarshal(a.read(join(d, "composer.json")), &c)
	fw := ""
	for k := range c.Require {
		switch {
		case k == "laravel/framework":
			fw = "laravel"
		case strings.HasPrefix(k, "symfony/framework-bundle"):
			fw = "symfony"
		case k == "slim/slim":
			fw = "slim"
		}
	}
	var names []string
	for k := range c.Require {
		names = append(names, k)
	}
	a.noteDeps(d, names...)
	a.add(Component{Path: d, Kind: "backend", Framework: fw, Runtime: "php", Evidence: []string{join(d, "composer.json")}})
}

func (a *analysis) ruby(d string) {
	text := string(a.read(join(d, "Gemfile")))
	fw := ""
	switch containsAny(text, "'rails'", "\"rails\"", "sinatra", "hanami") {
	case "'rails'", "\"rails\"":
		fw = "rails"
	case "sinatra":
		fw = "sinatra"
	case "hanami":
		fw = "hanami"
	}
	a.noteDeps(d, strings.Fields(strings.NewReplacer("'", " ", "\"", " ", ",", " ").Replace(strings.ToLower(text)))...)
	a.add(Component{Path: d, Kind: "backend", Framework: fw, Runtime: "ruby", Evidence: []string{join(d, "Gemfile")}})
}

func (a *analysis) jvm(d string, has func(string, string) bool) {
	var text strings.Builder
	var ev []string
	for _, n := range []string{"pom.xml", "build.gradle", "build.gradle.kts"} {
		if has(d, n) {
			text.Write(a.read(join(d, n)))
			ev = append(ev, join(d, n))
		}
	}
	t := text.String()
	manifest := a.exists(join(d, "src/main/AndroidManifest.xml")) || a.exists(join(d, "app/src/main/AndroidManifest.xml"))
	if containsAny(t, "com.android.application", "com.android.library") != "" || manifest {
		if strings.Contains(d, "/") && a.hasMobileAncestor(d) {
			return
		}
		a.add(Component{Path: d, Kind: "mobile", Framework: "android-native", Runtime: "jvm", Platforms: []string{"android"}, Evidence: ev})
		return
	}
	if dirOf(d) != d && a.hasComponentAt(dirOf(d)) && path.Base(d) != "." {
		// A Gradle submodule of an app found above.
		if containsAny(t, "spring-boot", "io.ktor", "quarkus", "micronaut") == "" {
			return
		}
	}
	fw := ""
	switch containsAny(t, "spring-boot", "io.ktor", "quarkus", "micronaut") {
	case "spring-boot":
		fw = "spring-boot"
	case "io.ktor":
		fw = "ktor"
	case "quarkus":
		fw = "quarkus"
	case "micronaut":
		fw = "micronaut"
	}
	if fw == "" && !has(d, "settings.gradle") && !has(d, "settings.gradle.kts") && !has(d, "pom.xml") {
		return
	}
	a.add(Component{Path: d, Kind: "backend", Framework: fw, Runtime: "jvm", Evidence: ev})
}

func (a *analysis) hasMobileAncestor(d string) bool {
	for _, c := range a.rep.Components {
		if c.Kind == "mobile" && (c.Path == "." || strings.HasPrefix(d, c.Path+"/")) {
			return true
		}
	}
	return false
}

func (a *analysis) rust(d string) {
	text := string(a.read(join(d, "Cargo.toml")))
	fw := ""
	switch containsAny(text, "actix-web", "axum", "rocket", "warp", "poem") {
	case "actix-web":
		fw = "actix"
	case "":
	default:
		fw = containsAny(text, "axum", "rocket", "warp", "poem")
	}
	if fw == "" && !strings.Contains(text, "[[bin]]") && !a.exists(join(d, "src/main.rs")) {
		return
	}
	a.add(Component{Path: d, Kind: "backend", Framework: fw, Runtime: "rust", Build: "cargo build --release", Evidence: []string{join(d, "Cargo.toml")}})
}

func (a *analysis) dotnet(d, file string) {
	text := string(a.read(join(d, file)))
	fw := ""
	if strings.Contains(text, "Microsoft.NET.Sdk.Web") {
		fw = "aspnet"
	} else if strings.Contains(text, "Microsoft.NET.Sdk.BlazorWebAssembly") {
		a.add(Component{Path: d, Kind: "frontend", Framework: "blazor-wasm", Runtime: "dotnet", Rendering: "spa", Output: "bin/Release/publish/wwwroot", Evidence: []string{join(d, file)}})
		return
	} else if strings.Contains(text, "Microsoft.NET.Sdk.Maui") || strings.Contains(text, "<UseMaui>true") {
		a.add(Component{Path: d, Kind: "mobile", Framework: "maui", Runtime: "dotnet", Platforms: []string{"android", "ios"}, Evidence: []string{join(d, file)}})
		return
	}
	if fw == "" {
		return
	}
	a.add(Component{Path: d, Kind: "backend", Framework: fw, Runtime: "dotnet", Build: "dotnet publish -c Release", Evidence: []string{join(d, file)}})
}

// ─── Docker ──────────────────────────────────────────────────────────────────

var composeNames = map[string]bool{"docker-compose.yml": true, "docker-compose.yaml": true, "compose.yml": true, "compose.yaml": true}

func serviceKind(image string) string {
	img := strings.ToLower(image)
	if i := strings.LastIndex(img, "/"); i >= 0 {
		img = img[i+1:]
	}
	img = strings.SplitN(img, ":", 2)[0]
	switch {
	case img == "":
		return "app"
	case strings.Contains(img, "postgres") || strings.Contains(img, "postgis") || strings.Contains(img, "timescale"):
		return "database:postgres"
	case strings.Contains(img, "mysql"):
		return "database:mysql"
	case strings.Contains(img, "mariadb"):
		return "database:mariadb"
	case strings.Contains(img, "mongo"):
		return "database:mongodb"
	case strings.Contains(img, "clickhouse"):
		return "database:clickhouse"
	case strings.Contains(img, "redis") || strings.Contains(img, "valkey") || strings.Contains(img, "keydb") || strings.Contains(img, "memcached"):
		return "cache"
	case strings.Contains(img, "rabbitmq") || strings.Contains(img, "kafka") || strings.Contains(img, "nats"):
		return "queue"
	case strings.Contains(img, "minio"):
		return "storage"
	case strings.Contains(img, "elasticsearch") || strings.Contains(img, "opensearch") || strings.Contains(img, "meilisearch"):
		return "search"
	case strings.Contains(img, "nginx") || strings.Contains(img, "caddy") || strings.Contains(img, "traefik"):
		return "proxy"
	}
	return "app"
}

func (a *analysis) docker(byDir map[string][]string) {
	dk := &Docker{}
	for _, f := range a.w.files {
		base := path.Base(f)
		if base == "Dockerfile" || strings.HasPrefix(base, "Dockerfile.") || strings.HasSuffix(base, ".Dockerfile") {
			dk.Dockerfiles = append(dk.Dockerfiles, f)
			for i := range a.rep.Components {
				if a.rep.Components[i].Path == dirOf(f) && a.rep.Components[i].Dockerfile == "" {
					a.rep.Components[i].Dockerfile = f
				}
			}
		}
		if composeNames[base] {
			dk.Compose = append(dk.Compose, f)
			a.compose(f, dk)
		}
	}
	if len(dk.Dockerfiles) == 0 && len(dk.Compose) == 0 {
		return
	}
	// A Dockerfile with no component of its own is an app to run.
	for _, df := range dk.Dockerfiles {
		if !a.hasComponentAt(dirOf(df)) {
			a.add(Component{Path: dirOf(df), Kind: "backend", Runtime: "docker", Dockerfile: df, Evidence: []string{df}})
		}
	}
	a.rep.Docker = dk
}

func (a *analysis) compose(f string, dk *Docker) {
	var doc struct {
		Services map[string]struct {
			Image       string    `yaml:"image"`
			Build       yaml.Node `yaml:"build"`
			Ports       []any     `yaml:"ports"`
			Environment yaml.Node `yaml:"environment"`
		} `yaml:"services"`
	}
	if err := yaml.Unmarshal(a.read(f), &doc); err != nil {
		a.rep.Notes = append(a.rep.Notes, f+": not valid YAML")
		return
	}
	names := make([]string, 0, len(doc.Services))
	for n := range doc.Services {
		names = append(names, n)
	}
	sort.Strings(names)
	for _, n := range names {
		s := doc.Services[n]
		cs := ComposeService{Name: n, Image: s.Image, Kind: serviceKind(s.Image)}
		switch s.Build.Kind {
		case yaml.ScalarNode:
			cs.Build = s.Build.Value
		case yaml.MappingNode:
			for i := 0; i+1 < len(s.Build.Content); i += 2 {
				if s.Build.Content[i].Value == "context" {
					cs.Build = s.Build.Content[i+1].Value
				}
			}
		}
		if cs.Build != "" {
			cs.Kind = "app"
		}
		for _, p := range s.Ports {
			cs.Ports = append(cs.Ports, fmt.Sprint(p))
		}
		cs.EnvVars = composeEnvNames(s.Environment)
		for _, e := range cs.EnvVars {
			a.addEnv(e, f)
		}
		if strings.HasPrefix(cs.Kind, "database:") {
			a.addDatabase(strings.TrimPrefix(cs.Kind, "database:"))
			cs.Kind = "database"
		}
		if cs.Kind == "cache" {
			a.addDatabase("redis")
		}
		dk.Services = append(dk.Services, cs)
	}
}

func composeEnvNames(n yaml.Node) []string {
	var out []string
	switch n.Kind {
	case yaml.MappingNode:
		for i := 0; i+1 < len(n.Content); i += 2 {
			out = append(out, n.Content[i].Value)
		}
	case yaml.SequenceNode:
		for _, c := range n.Content {
			name, _, _ := strings.Cut(c.Value, "=")
			out = append(out, strings.TrimSpace(name))
		}
	}
	sort.Strings(out)
	return out
}

func (a *analysis) addDatabase(db string) {
	for _, d := range a.rep.Databases {
		if d == db {
			return
		}
	}
	a.rep.Databases = append(a.rep.Databases, db)
	sort.Strings(a.rep.Databases)
}

// ─── Migrations ──────────────────────────────────────────────────────────────

var (
	flywayName = regexp.MustCompile(`^V\d+(_\d+)*__.+\.sql$`)
	migDirs    = map[string]string{
		"arianet/migrations":  "arianet (BaaS)",
		"prisma/migrations":   "prisma",
		"database/migrations": "laravel",
		"db/migrate":          "rails",
		"alembic/versions":    "alembic",
		"migrations/versions": "alembic",
		"drizzle":             "drizzle",
		"db/migrations":       "sql",
		"migrations":          "",
	}
)

// migDirOrder is migDirs longest first, so database/migrations is laravel's
// before it is any migrations folder.
var migDirOrder = func() []string {
	out := make([]string, 0, len(migDirs))
	for k := range migDirs {
		out = append(out, k)
	}
	sort.Slice(out, func(i, j int) bool {
		if len(out[i]) != len(out[j]) {
			return len(out[i]) > len(out[j])
		}
		return out[i] < out[j]
	})
	return out
}()

func (a *analysis) migrations(byDir map[string][]string) {
	seen := map[string]bool{}
	for dir, files := range byDir {
		tool := ""
		matched := false
		for _, suffix := range migDirOrder {
			if dir == suffix || strings.HasSuffix(dir, "/"+suffix) {
				tool, matched = migDirs[suffix], true
				break
			}
		}
		// Django: <app>/migrations/0001_initial.py
		if !matched && path.Base(dir) == "migrations" {
			matched = true
		}
		sqlFiles, codeFiles := 0, 0
		flyway := false
		for _, f := range files {
			switch {
			case strings.HasSuffix(f, ".sql"):
				sqlFiles++
				if flywayName.MatchString(f) {
					flyway = true
				}
			case strings.HasSuffix(f, ".py"), strings.HasSuffix(f, ".php"), strings.HasSuffix(f, ".rb"), strings.HasSuffix(f, ".js"), strings.HasSuffix(f, ".ts"), strings.HasSuffix(f, ".go"):
				if f != "__init__.py" {
					codeFiles++
				}
			}
		}
		// Prisma keeps each migration in its own folder.
		if strings.HasSuffix(dirOf(dir), "prisma/migrations") || dirOf(dir) == "prisma/migrations" {
			dir, tool, matched = dirOf(dir), "prisma", true
		}
		if flyway && !matched {
			tool, matched = "flyway", true
		}
		if !matched || (sqlFiles == 0 && codeFiles == 0) {
			continue
		}
		if tool == "" {
			switch {
			case sqlFiles > 0 && codeFiles == 0:
				tool = "sql"
			case codeFiles > 0 && strings.HasSuffix(files[0], ".py"):
				tool = "django"
			default:
				tool = "code"
			}
		}
		if seen[dir] {
			for i := range a.rep.Migrations {
				if a.rep.Migrations[i].Path == dir {
					a.rep.Migrations[i].Files += sqlFiles + codeFiles
				}
			}
			continue
		}
		seen[dir] = true
		a.rep.Migrations = append(a.rep.Migrations, Migration{Path: dir, Tool: tool, Files: sqlFiles + codeFiles, SQL: sqlFiles > 0 && codeFiles == 0})
	}
	sort.Slice(a.rep.Migrations, func(i, j int) bool { return a.rep.Migrations[i].Path < a.rep.Migrations[j].Path })
	if len(a.rep.Migrations) > 0 {
		a.rep.Needs.Database = true
		a.rep.Needs.Evidence = append(a.rep.Needs.Evidence, "migrations in "+a.rep.Migrations[0].Path)
	}
	if b := a.read("prisma/schema.prisma"); b != nil {
		if m := regexp.MustCompile(`provider\s*=\s*"(postgresql|mysql|sqlite|mongodb|sqlserver|cockroachdb)"`).FindSubmatch(b); m != nil {
			db := string(m[1])
			if db == "postgresql" {
				db = "postgres"
			}
			a.addDatabase(db)
		}
	}
}

// ─── Environment variables ───────────────────────────────────────────────────

var (
	envFile   = regexp.MustCompile(`^\.env(\..+)?$|^env\.(example|sample)$`)
	envLine   = regexp.MustCompile(`^\s*(?:export\s+)?([A-Za-z_][A-Za-z0-9_]*)\s*=`)
	envInCode = []*regexp.Regexp{
		regexp.MustCompile(`process\.env\.([A-Z_][A-Z0-9_]*)`),
		regexp.MustCompile(`process\.env\[\s*['"]([A-Z_][A-Z0-9_]*)['"]\s*\]`),
		regexp.MustCompile(`import\.meta\.env\.([A-Z_][A-Z0-9_]*)`),
		regexp.MustCompile(`os\.Getenv\(\s*"([A-Z_][A-Z0-9_]*)"`),
		regexp.MustCompile(`os\.LookupEnv\(\s*"([A-Z_][A-Z0-9_]*)"`),
		regexp.MustCompile(`os\.environ(?:\.get)?[\[(]\s*['"]([A-Z_][A-Z0-9_]*)['"]`),
		regexp.MustCompile(`os\.getenv\(\s*['"]([A-Z_][A-Z0-9_]*)['"]`),
		regexp.MustCompile(`\benv\(\s*['"]([A-Z_][A-Z0-9_]*)['"]`),
		regexp.MustCompile(`ENV\[\s*['"]([A-Z_][A-Z0-9_]*)['"]\s*\]`),
		regexp.MustCompile(`ENV\.fetch\(\s*['"]([A-Z_][A-Z0-9_]*)['"]`),
		regexp.MustCompile(`Deno\.env\.get\(\s*['"]([A-Z_][A-Z0-9_]*)['"]`),
		regexp.MustCompile(`fromEnvironment\(\s*['"]([A-Z_][A-Z0-9_]*)['"]`),
		regexp.MustCompile(`dotenv\.env\[\s*['"]([A-Z_][A-Z0-9_]*)['"]\s*\]`),
		regexp.MustCompile(`System\.getenv\(\s*"([A-Z_][A-Z0-9_]*)"`),
		regexp.MustCompile(`Environment\.GetEnvironmentVariable\(\s*"([A-Z_][A-Z0-9_]*)"`),
		regexp.MustCompile(`std::env::var\(\s*"([A-Z_][A-Z0-9_]*)"`),
	}
	codeExt = map[string]bool{
		".js": true, ".jsx": true, ".ts": true, ".tsx": true, ".mjs": true, ".cjs": true, ".vue": true,
		".svelte": true, ".astro": true, ".go": true, ".py": true, ".php": true, ".rb": true, ".dart": true,
		".kt": true, ".java": true, ".cs": true, ".rs": true,
	}
	secretName    = regexp.MustCompile(`(?i)(SECRET|PASSWORD|PASSWD|PRIVATE|SERVICE_ROLE|SERVICE_KEY|TOKEN|CREDENTIAL|API_KEY|ACCESS_KEY|DATABASE_URL|DB_URL|_DSN$|CONNECTION_STRING|(^|_)KEY$)`)
	publicKeyName = regexp.MustCompile(`(?i)(ANON_KEY|PUBLISHABLE_KEY|PUBLIC_KEY)$`)
	publicName    = regexp.MustCompile(`^(VITE_|NEXT_PUBLIC_|NUXT_PUBLIC_|REACT_APP_|PUBLIC_|EXPO_PUBLIC_|GATSBY_|VUE_APP_|NG_APP_)`)
	envIgnore     = map[string]bool{"NODE_ENV": true, "PATH": true, "HOME": true, "PWD": true, "CI": true, "MODE": true, "DEV": true, "PROD": true, "SSR": true, "BASE_URL": true}
)

func (a *analysis) addEnv(name, source string) {
	if name == "" || envIgnore[name] {
		return
	}
	e, ok := a.env[name]
	if !ok {
		if len(a.env) >= maxEnvVars {
			return
		}
		e = &EnvVar{Name: name, Secret: secretName.MatchString(name) && !publicName.MatchString(name) && !publicKeyName.MatchString(name), Public: publicName.MatchString(name)}
		a.env[name] = e
	}
	for _, s := range e.Sources {
		if s == source {
			return
		}
	}
	if len(e.Sources) < 5 {
		e.Sources = append(e.Sources, source)
	}
}

func (a *analysis) envVars(byDir map[string][]string) {
	scanned := 0
	for _, f := range a.w.files {
		base := path.Base(f)
		if envFile.MatchString(base) {
			// Names only: values are never read into the report.
			fh, err := os.Open(filepath.Join(a.w.root, filepath.FromSlash(f)))
			if err != nil {
				continue
			}
			sc := bufio.NewScanner(fh)
			for sc.Scan() {
				if m := envLine.FindStringSubmatch(sc.Text()); m != nil {
					a.addEnv(m[1], f)
				}
			}
			_ = fh.Close()
			continue
		}
		if !codeExt[path.Ext(base)] || scanned >= maxScan {
			continue
		}
		if strings.Contains(f, "/test/") || strings.Contains(f, "/__tests__/") || strings.HasSuffix(base, ".min.js") {
			continue
		}
		scanned++
		b := a.read(f)
		if len(b) > maxScanLen {
			continue
		}
		for _, re := range envInCode {
			for _, m := range re.FindAllSubmatch(b, -1) {
				a.addEnv(string(m[1]), f)
			}
		}
	}
	if scanned >= maxScan {
		a.rep.Notes = append(a.rep.Notes, fmt.Sprintf("environment variables were looked for in the first %d source files only", maxScan))
	}
	names := make([]string, 0, len(a.env))
	for n := range a.env {
		names = append(names, n)
	}
	sort.Strings(names)
	for _, n := range names {
		a.rep.EnvVars = append(a.rep.EnvVars, *a.env[n])
	}
}

func (a *analysis) domains() {
	add := func(d string) {
		d = strings.ToLower(strings.TrimSpace(d))
		if d == "" || !strings.Contains(d, ".") || strings.ContainsAny(d, " /") || d == "localhost" {
			return
		}
		for _, x := range a.rep.Domains {
			if x == d {
				return
			}
		}
		a.rep.Domains = append(a.rep.Domains, d)
	}
	for _, f := range []string{"CNAME", "public/CNAME", "static/CNAME"} {
		if b := a.read(f); b != nil {
			add(strings.SplitN(string(b), "\n", 2)[0])
		}
	}
	if pj := parsePackageJSON(a.read("package.json")); pj.Homepage != "" {
		if u, err := url.Parse(pj.Homepage); err == nil && u.Host != "" {
			add(u.Hostname())
		}
	}
}

// ─── Needs ───────────────────────────────────────────────────────────────────

var (
	dbDeps = []string{"pg", "postgres", "mysql", "mysql2", "mongodb", "mongoose", "@prisma/client", "prisma", "typeorm", "sequelize",
		"knex", "drizzle-orm", "kysely", "better-sqlite3", "psycopg", "psycopg2", "psycopg2-binary", "asyncpg", "sqlalchemy", "pymysql",
		"github.com/lib/pq", "github.com/jackc/pgx/v5", "github.com/jackc/pgx/v4", "gorm.io/gorm", "github.com/go-sql-driver/mysql",
		"sqflite", "drift", "pg_query", "activerecord"}
	authDeps = []string{"next-auth", "@auth/core", "passport", "jsonwebtoken", "jose", "bcrypt", "bcryptjs", "argon2", "lucia",
		"express-session", "django-allauth", "flask-login", "pyjwt", "github.com/golang-jwt/jwt/v5", "github.com/golang-jwt/jwt/v4",
		"laravel/sanctum", "laravel/passport", "devise", "local_auth"}
	storageDeps = []string{"multer", "formidable", "busboy", "@aws-sdk/client-s3", "aws-sdk", "minio", "boto3", "django-storages",
		"github.com/minio/minio-go/v7", "github.com/aws/aws-sdk-go-v2/service/s3", "league/flysystem-aws-s3-v3", "image_picker", "file_picker"}
	realtimeDeps = []string{"socket.io", "socket.io-client", "ws", "pusher", "pusher-js", "laravel-echo", "channels", "github.com/gorilla/websocket", "web_socket_channel"}
)

func (a *analysis) needs() {
	n := &a.rep.Needs
	hit := func(list []string, what string) bool {
		for dir, deps := range a.deps {
			for _, d := range list {
				if deps[d] {
					n.Evidence = append(n.Evidence, fmt.Sprintf("%s: %s in %s", what, d, dir))
					return true
				}
			}
		}
		return false
	}
	if len(a.rep.Databases) > 0 {
		n.Database = true
		n.Evidence = append(n.Evidence, "database: "+strings.Join(a.rep.Databases, ", ")+" in compose or schema")
	}
	n.Database = hit(dbDeps, "database") || n.Database
	n.Auth = hit(authDeps, "auth")
	n.Storage = hit(storageDeps, "storage")
	n.Realtime = hit(realtimeDeps, "realtime")
	for _, e := range a.rep.EnvVars {
		u := strings.ToUpper(e.Name)
		switch {
		case strings.Contains(u, "SMS") || strings.Contains(u, "OTP"):
			if !n.SMS {
				n.Evidence = append(n.Evidence, "sms: env "+e.Name)
			}
			n.SMS = true
		case !n.Auth && (strings.Contains(u, "JWT") || strings.Contains(u, "AUTH_SECRET") || strings.Contains(u, "SESSION_SECRET")):
			n.Auth = true
			n.Evidence = append(n.Evidence, "auth: env "+e.Name)
		case !n.Storage && (strings.Contains(u, "S3_") || strings.Contains(u, "BUCKET") || strings.Contains(u, "UPLOAD")):
			n.Storage = true
			n.Evidence = append(n.Evidence, "storage: env "+e.Name)
		case !n.Database && (strings.Contains(u, "DATABASE_URL") || strings.HasPrefix(u, "DB_") || strings.HasPrefix(u, "POSTGRES") || strings.HasPrefix(u, "MYSQL")):
			n.Database = true
			n.Evidence = append(n.Evidence, "database: env "+e.Name)
		}
	}
	sort.Strings(n.Evidence)
}
