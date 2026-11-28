package mcp

import (
	"bufio"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"strings"

	"github.com/ariaservice/arianet-cli/internal/mcp/analyze"
)

// appConfig is what a frontend or mobile app needs to reach its BaaS
// project: the endpoint and the anon key, which is public by design (row
// level security decides what it can read). The service and secret keys
// are never written into app code or its config.
type appConfig struct {
	Endpoint string
	AnonKey  string
}

// envTarget is the file a component's config goes to and the variable
// prefix its framework exposes to browser code.
type envTarget struct {
	File   string // relative to the component
	Prefix string // e.g. VITE_BAAS; "" writes only ARIANET_BAAS_*
	Format string // dotenv | dart-json | js
}

func envTargetFor(c analyze.Component) envTarget {
	switch c.Framework {
	case "vite", "react", "vue", "svelte", "solid", "preact":
		if c.Framework == "react" && c.Output == "build" {
			return envTarget{File: ".env.production.local", Prefix: "REACT_APP_BAAS", Format: "dotenv"}
		}
		return envTarget{File: ".env.production.local", Prefix: "VITE_BAAS", Format: "dotenv"}
	case "next":
		return envTarget{File: ".env.production.local", Prefix: "NEXT_PUBLIC_BAAS", Format: "dotenv"}
	case "nuxt":
		return envTarget{File: ".env", Prefix: "NUXT_PUBLIC_BAAS", Format: "dotenv"}
	case "astro", "sveltekit":
		return envTarget{File: ".env.production", Prefix: "PUBLIC_BAAS", Format: "dotenv"}
	case "gatsby":
		return envTarget{File: ".env.production", Prefix: "GATSBY_BAAS", Format: "dotenv"}
	case "expo":
		return envTarget{File: ".env", Prefix: "EXPO_PUBLIC_BAAS", Format: "dotenv"}
	case "react-native", "capacitor", "angular", "docusaurus", "vitepress":
		return envTarget{File: ".env", Format: "dotenv"}
	case "flutter":
		// flutter run --dart-define-from-file=arianet_config.json
		return envTarget{File: "arianet_config.json", Format: "dart-json"}
	}
	if c.Kind == "static" {
		return envTarget{File: "arianet-config.js", Format: "js"}
	}
	return envTarget{File: ".env", Format: "dotenv"}
}

func (t envTarget) vars(cfg appConfig) [][2]string {
	vars := [][2]string{{"ARIANET_BAAS_URL", cfg.Endpoint}, {"ARIANET_BAAS_ANON_KEY", cfg.AnonKey}}
	if t.Prefix != "" {
		vars = append(vars, [2]string{t.Prefix + "_URL", cfg.Endpoint}, [2]string{t.Prefix + "_ANON_KEY", cfg.AnonKey})
	}
	return vars
}

// writeAppConfig writes cfg into the component's config file, keeping the
// file's other lines. It returns the file written (relative to root).
func writeAppConfig(root string, c analyze.Component, cfg appConfig) (string, []string, error) {
	t := envTargetFor(c)
	rel := filepath.ToSlash(filepath.Join(c.Path, t.File))
	fp := filepath.Join(root, filepath.FromSlash(rel))
	vars := t.vars(cfg)
	names := make([]string, 0, len(vars))
	for _, v := range vars {
		names = append(names, v[0])
	}
	var data []byte
	switch t.Format {
	case "dart-json":
		obj := map[string]string{}
		if old, err := os.ReadFile(fp); err == nil {
			_ = json.Unmarshal(old, &obj)
		}
		for _, v := range vars {
			obj[v[0]] = v[1]
		}
		b, err := json.MarshalIndent(obj, "", "  ")
		if err != nil {
			return "", nil, err
		}
		data = append(b, '\n')
	case "js":
		b, _ := json.Marshal(map[string]string{"url": cfg.Endpoint, "anonKey": cfg.AnonKey})
		data = []byte("// Written by arianet mcp deploy: this site's BaaS project (the anon key is public by design).\n" +
			"window.ARIANET_BAAS = " + string(b) + ";\n")
	default:
		merged, err := mergeDotenv(fp, vars)
		if err != nil {
			return "", nil, err
		}
		data = merged
	}
	if err := os.MkdirAll(filepath.Dir(fp), 0o755); err != nil {
		return "", nil, err
	}
	if err := os.WriteFile(fp, data, 0o644); err != nil {
		return "", nil, err
	}
	return rel, names, nil
}

// mergeDotenv replaces the lines of vars in the file and appends the
// missing ones; every other line stays as it was.
func mergeDotenv(fp string, vars [][2]string) ([]byte, error) {
	want := map[string]string{}
	for _, v := range vars {
		want[v[0]] = v[1]
	}
	var out strings.Builder
	done := map[string]bool{}
	if f, err := os.Open(fp); err == nil {
		sc := bufio.NewScanner(f)
		sc.Buffer(make([]byte, 64<<10), 1<<20)
		for sc.Scan() {
			line := sc.Text()
			name, _, ok := strings.Cut(strings.TrimPrefix(strings.TrimSpace(line), "export "), "=")
			name = strings.TrimSpace(name)
			if v, mine := want[name]; ok && mine {
				fmt.Fprintf(&out, "%s=%s\n", name, v)
				done[name] = true
				continue
			}
			out.WriteString(line + "\n")
		}
		_ = f.Close()
		if err := sc.Err(); err != nil {
			return nil, err
		}
	} else if !os.IsNotExist(err) {
		return nil, err
	}
	first := true
	for _, v := range vars {
		if done[v[0]] {
			continue
		}
		if first {
			out.WriteString("# Arianet BaaS (written by arianet mcp deploy; the anon key is public by design)\n")
			first = false
		}
		fmt.Fprintf(&out, "%s=%s\n", v[0], v[1])
	}
	return []byte(out.String()), nil
}
