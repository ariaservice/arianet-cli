package sitebundle

import (
	"archive/tar"
	"bytes"
	"compress/gzip"
	"crypto/sha256"
	"encoding/hex"
	"io"
	"os"
	"path/filepath"
	"runtime"
	"sort"
	"strings"
	"testing"
)

func write(t *testing.T, root, rel, content string) {
	t.Helper()
	p := filepath.Join(root, filepath.FromSlash(rel))
	if err := os.MkdirAll(filepath.Dir(p), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(p, []byte(content), 0o644); err != nil {
		t.Fatal(err)
	}
}

// entries lists a gzip tar's entries as "name" (files), "name/" (dirs)
// and "name -> target" (links).
func entries(t *testing.T, b []byte) []string {
	t.Helper()
	gz, err := gzip.NewReader(bytes.NewReader(b))
	if err != nil {
		t.Fatal(err)
	}
	tr := tar.NewReader(gz)
	var out []string
	for {
		h, err := tr.Next()
		if err == io.EOF {
			break
		}
		if err != nil {
			t.Fatal(err)
		}
		switch h.Typeflag {
		case tar.TypeSymlink:
			out = append(out, h.Name+" -> "+h.Linkname)
		default:
			out = append(out, h.Name)
		}
	}
	sort.Strings(out)
	return out
}

func TestNextStandaloneLayout(t *testing.T) {
	dir := t.TempDir()
	write(t, dir, "package.json", `{"dependencies":{"next":"15"}}`)
	write(t, dir, ".next/standalone/server.js", "require('next')")
	write(t, dir, ".next/standalone/node_modules/next/index.js", "x")
	write(t, dir, ".next/standalone/.next/static/stale.js", "old") // replaced by .next/static
	write(t, dir, ".next/static/chunks/app.js", "chunk")
	write(t, dir, "public/logo.svg", "<svg/>")
	if runtime.GOOS != "windows" {
		if err := os.Symlink("next", filepath.Join(dir, ".next/standalone/node_modules/next-alias")); err != nil {
			t.Fatal(err)
		}
	}

	preset, err := Detect(dir, "")
	if err != nil || preset != "next-server" {
		t.Fatalf("Detect = %q, %v", preset, err)
	}
	l, err := For(preset, dir, "")
	if err != nil {
		t.Fatal(err)
	}
	if l.Entry != "server.js" {
		t.Fatalf("entry %q", l.Entry)
	}
	var buf bytes.Buffer
	info, err := WriteBundle(&buf, l)
	if err != nil {
		t.Fatal(err)
	}
	sum := sha256.Sum256(buf.Bytes())
	if info.SHA256 != hex.EncodeToString(sum[:]) || info.Bytes != int64(buf.Len()) {
		t.Fatalf("info %+v does not measure the archive", info)
	}
	got := strings.Join(entries(t, buf.Bytes()), "\n")
	for _, want := range []string{"server.js", "node_modules/next/index.js", ".next/static/chunks/app.js", "public/logo.svg"} {
		if !strings.Contains(got, want) {
			t.Errorf("bundle lacks %s:\n%s", want, got)
		}
	}
	if strings.Contains(got, "stale.js") {
		t.Errorf("the standalone copy of .next/static was packed:\n%s", got)
	}
	if runtime.GOOS != "windows" && !strings.Contains(got, "node_modules/next-alias -> next") {
		t.Errorf("the relative link was not kept:\n%s", got)
	}
	// The static part: /_next/static/... and public/ at the root.
	if len(l.Static) != 2 || l.Static[0].Archive != "_next/static" || l.Static[1].Archive != "" {
		t.Fatalf("static %+v", l.Static)
	}

	// The same build gives the same digest.
	var again bytes.Buffer
	info2, err := WriteBundle(&again, l)
	if err != nil || info2.SHA256 != info.SHA256 {
		t.Fatalf("not reproducible: %v %s %s", err, info2.SHA256, info.SHA256)
	}

	// A prebuilt bundle passes the same checks.
	file := filepath.Join(t.TempDir(), "server.tar.gz")
	if err := os.WriteFile(file, buf.Bytes(), 0o644); err != nil {
		t.Fatal(err)
	}
	ci, err := CheckFile(file, "server.js")
	if err != nil || ci.SHA256 != info.SHA256 || ci.Bytes != info.Bytes {
		t.Fatalf("CheckFile = %+v, %v", ci, err)
	}
	if _, err := CheckFile(file, "missing.js"); err == nil || !strings.Contains(err.Error(), "entry") {
		t.Fatalf("a missing entry passed: %v", err)
	}
}

func TestNextMonorepoApp(t *testing.T) {
	dir := t.TempDir()
	write(t, dir, ".next/standalone/apps/web/server.js", "x")
	write(t, dir, ".next/standalone/node_modules/a.js", "x")
	l, err := For("next-server", dir, "")
	if err != nil {
		t.Fatal(err)
	}
	if l.Entry != "apps/web/server.js" || l.Bundle[1].Archive != "apps/web/.next/static" {
		t.Fatalf("layout %+v", l)
	}
}

func TestPresetsAndDetection(t *testing.T) {
	cases := []struct {
		files  map[string]string
		entry  string
		preset string
		err    string
		entryW string
		static string
	}{
		{files: map[string]string{".output/server/index.mjs": "x", ".output/public/a.css": "x"}, preset: "nuxt-server",
			entryW: ".output/server/index.mjs", static: ".output/public"},
		{files: map[string]string{"build/index.js": "x", "package.json": `{"devDependencies":{"@sveltejs/adapter-node":"5"}}`},
			preset: "sveltekit-node", entryW: "build/index.js", static: "build/client"},
		{files: map[string]string{"dist/server/entry.mjs": "x", "package.json": `{}`}, preset: "astro-node",
			entryW: "dist/server/entry.mjs", static: "dist/client"},
		{files: map[string]string{"src/server.mjs": "x"}, entry: "src/server.mjs", preset: "node", entryW: "src/server.mjs", static: "public"},
		{files: map[string]string{".next/BUILD_ID": "x", "package.json": `{"dependencies":{"next":"15"}}`}, err: `output: "standalone"`},
		{files: map[string]string{"package.json": `{"dependencies":{"nuxt":"3"}}`}, err: "node-server"},
		{files: map[string]string{"index.html": "x"}},
	}
	for i, c := range cases {
		dir := t.TempDir()
		for k, v := range c.files {
			write(t, dir, k, v)
		}
		preset, err := Detect(dir, c.entry)
		if c.err != "" {
			if err == nil || !strings.Contains(err.Error(), c.err) {
				t.Errorf("case %d: err %v, want %q", i, err, c.err)
			}
			continue
		}
		if err != nil || preset != c.preset {
			t.Errorf("case %d: Detect = %q, %v; want %q", i, preset, err, c.preset)
			continue
		}
		if preset == "" {
			continue
		}
		l, err := For(preset, dir, c.entry)
		if err != nil {
			t.Errorf("case %d: %v", i, err)
			continue
		}
		if l.Entry != c.entryW || l.Static[0].Local != filepath.Join(dir, filepath.FromSlash(c.static)) {
			t.Errorf("case %d: layout %+v", i, l)
		}
		var buf bytes.Buffer
		if _, err := WriteBundle(&buf, l); err != nil {
			t.Errorf("case %d: %v", i, err)
		}
	}
}

func TestBundleRefusals(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("symbolic links")
	}
	for _, c := range []struct{ target, want string }{
		{"/etc/passwd", "relative path"},
		{"../../outside", "leaves the bundle"},
		{"a/../../b", "only at the start"},
	} {
		dir := t.TempDir()
		write(t, dir, "server.mjs", "x")
		if err := os.Symlink(c.target, filepath.Join(dir, "link")); err != nil {
			t.Fatal(err)
		}
		l, err := For("node", dir, "server.mjs")
		if err != nil {
			t.Fatal(err)
		}
		if _, err := WriteBundle(io.Discard, l); err == nil || !strings.Contains(err.Error(), c.want) {
			t.Errorf("link -> %s: err %v, want %q", c.target, err, c.want)
		}
	}

	dir := t.TempDir()
	write(t, dir, "server.mjs", "x")
	write(t, dir, ".git/config", "secret")
	write(t, dir, "arianet/migrations/1.sql", "x")
	l, err := For("node", dir, "server.mjs")
	if err != nil {
		t.Fatal(err)
	}
	var buf bytes.Buffer
	if _, err := WriteBundle(&buf, l); err != nil {
		t.Fatal(err)
	}
	if got := strings.Join(entries(t, buf.Bytes()), " "); strings.Contains(got, ".git") || strings.Contains(got, "arianet/") {
		t.Errorf("packed what the builder leaves out: %s", got)
	}

	if _, err := For("node", dir, "../server.mjs"); err == nil {
		t.Error("an entry outside the directory passed")
	}
	if _, err := For("node", dir, "server.ts"); err == nil {
		t.Error("a .ts entry passed")
	}
	if _, err := For("node", dir, ""); err == nil {
		t.Error("the node preset without an entry passed")
	}
	if _, err := WriteBundle(io.Discard, &Layout{Entry: "missing.mjs", Bundle: []Source{{Local: dir}}}); err == nil {
		t.Error("a bundle without its entry passed")
	}
}
