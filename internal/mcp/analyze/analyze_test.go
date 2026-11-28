package analyze

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func run(t *testing.T, dir string) *Report {
	t.Helper()
	r, err := Analyze(filepath.Join("testdata", dir))
	if err != nil {
		t.Fatal(err)
	}
	return r
}

func component(r *Report, kind string) *Component {
	for i := range r.Components {
		if r.Components[i].Kind == kind {
			return &r.Components[i]
		}
	}
	return nil
}

func env(r *Report, name string) *EnvVar {
	for i := range r.EnvVars {
		if r.EnvVars[i].Name == name {
			return &r.EnvVars[i]
		}
	}
	return nil
}

func TestViteSPA(t *testing.T) {
	r := run(t, "vite-spa")
	if r.Name != "todo-app" || len(r.Components) != 1 {
		t.Fatalf("%+v", r.Components)
	}
	fe := r.Components[0]
	if fe.Kind != "frontend" || fe.Framework != "react" || fe.Rendering != "spa" || fe.Output != "dist" || fe.Build != "pnpm build" || fe.PackageManager != "pnpm" {
		t.Errorf("frontend: %+v", fe)
	}
	if len(r.Migrations) != 1 || !r.Migrations[0].SQL || r.Migrations[0].Path != "arianet/migrations" {
		t.Errorf("migrations: %+v", r.Migrations)
	}
	if e := env(r, "VITE_BAAS_URL"); e == nil || !e.Public || e.Secret || len(e.Sources) != 2 {
		t.Errorf("env from .env.example and code: %+v", e)
	}
	if !r.Needs.Database || !r.Needs.SMS || len(r.Domains) != 1 || r.Domains[0] != "todo.example.com" {
		t.Errorf("needs %+v domains %v", r.Needs, r.Domains)
	}
}

func TestFullstack(t *testing.T) {
	r := run(t, "fullstack")
	be := component(r, "backend")
	fe := component(r, "frontend")
	if be == nil || be.Runtime != "go" || be.Framework != "gin" || be.Dockerfile != "api/Dockerfile" {
		t.Errorf("backend: %+v", be)
	}
	if fe == nil || fe.Framework != "next" || fe.Rendering != "ssr" {
		t.Errorf("next renders on a server: %+v", fe)
	}
	if r.Docker == nil || len(r.Docker.Services) != 3 || strings.Join(r.Databases, ",") != "postgres,redis" {
		t.Errorf("docker %+v databases %v", r.Docker, r.Databases)
	}
	for _, s := range r.Docker.Services {
		if s.Name == "db" && s.Kind != "database" {
			t.Errorf("db service kind %s", s.Kind)
		}
	}
	if e := env(r, "JWT_SECRET"); e == nil || !e.Secret {
		t.Errorf("JWT_SECRET is a secret: %+v", e)
	}
	if !r.Needs.Auth || !r.Needs.Database {
		t.Errorf("needs %+v", r.Needs)
	}
}

func TestNoValuesInTheReport(t *testing.T) {
	for _, d := range []string{"vite-spa", "fullstack", "laravel"} {
		r := run(t, d)
		for _, e := range r.EnvVars {
			if strings.Contains(e.Name, "=") {
				t.Errorf("%s: %q", d, e.Name)
			}
		}
		for _, s := range []string{"change-me", "secret@db", "postgres://"} {
			for _, e := range r.EnvVars {
				for _, src := range e.Sources {
					if strings.Contains(src, s) {
						t.Errorf("value leaked: %s", src)
					}
				}
			}
		}
	}
}

func TestMobile(t *testing.T) {
	r := run(t, "flutter-app")
	if len(r.Components) != 1 {
		t.Fatalf("the Android folder of a Flutter app is not an app of its own: %+v", r.Components)
	}
	m := r.Components[0]
	if m.Kind != "mobile" || m.Framework != "flutter" || strings.Join(m.Platforms, ",") != "android,ios" {
		t.Errorf("flutter: %+v", m)
	}
	if env(r, "API_URL") == nil {
		t.Error("String.fromEnvironment is an env var")
	}
	r = run(t, "expo-app")
	if c := component(r, "mobile"); c == nil || c.Framework != "expo" || component(r, "frontend") != nil {
		t.Errorf("expo: %+v", r.Components)
	}
}

func TestStaticAndLaravel(t *testing.T) {
	r := run(t, "static-site")
	if c := component(r, "static"); c == nil || c.Output != "." {
		t.Errorf("static: %+v", r.Components)
	}
	r = run(t, "laravel")
	if c := component(r, "backend"); c == nil || c.Framework != "laravel" || c.Runtime != "php" {
		t.Errorf("laravel: %+v", r.Components)
	}
	if len(r.Migrations) != 1 || r.Migrations[0].Tool != "laravel" || r.Migrations[0].SQL {
		t.Errorf("migrations: %+v", r.Migrations)
	}
	if e := env(r, "APP_KEY"); e == nil || !e.Secret {
		t.Errorf("APP_KEY is a secret: %+v", e)
	}
}

func TestSkipsDependencies(t *testing.T) {
	dir := t.TempDir()
	must := func(p, s string) {
		fp := filepath.Join(dir, p)
		_ = os.MkdirAll(filepath.Dir(fp), 0o755)
		if err := os.WriteFile(fp, []byte(s), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	must("package.json", `{"dependencies":{"vue":"3"}}`)
	must("node_modules/express/package.json", `{"dependencies":{"express":"4"}}`)
	r, err := Analyze(dir)
	if err != nil {
		t.Fatal(err)
	}
	if len(r.Components) != 1 || r.Components[0].Framework != "vue" {
		t.Errorf("node_modules is not part of the app: %+v", r.Components)
	}
	if _, err := Analyze(filepath.Join(dir, "package.json")); err == nil {
		t.Error("a file is not a project directory")
	}
}
