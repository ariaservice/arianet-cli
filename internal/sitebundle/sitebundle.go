// Package sitebundle lays out and packs the server bundle of a BaaS site
// that runs its own Node.js server (server-side rendering, baas-service
// docs/ssr.md, arianet-infra-tasks#5796).
//
// A deployment of a site with runtime node carries two archives: the
// static files (served without waking the server) and server.tar.gz, the
// server the site runtime unpacks and starts with `node <entry>`. Layout
// reads a framework's build output the way baas-service's builder does
// (buildrt.ServerScript) without changing the app's directory, and
// WriteBundle packs it with the checks the sites server applies
// (internal/sites.CheckBundle), so a bundle it would refuse is refused
// here, before anything is uploaded.
package sitebundle

import (
	"archive/tar"
	"bufio"
	"compress/gzip"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path"
	"path/filepath"
	"strings"
	"time"
)

// The site runtime's limits (boot.mjs, internal/sites).
const (
	MaxUnpacked  = 1536 << 20
	MaxEntries   = 200_000
	MaxPathBytes = 1024
)

// Presets are the server bundles baas-service builds (docs/ssr.md), in the
// order Detect tries them.
var Presets = []string{"next-server", "nuxt-server", "sveltekit-node", "astro-node", "node"}

// ValidPreset reports whether p is one of Presets.
func ValidPreset(p string) bool {
	for _, x := range Presets {
		if x == p {
			return true
		}
	}
	return false
}

// archiveTime is every entry's modification time: the same build gives the
// same bundle and digest.
var archiveTime = time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)

// Source is one file or directory of the app packed at Archive (a relative
// slash path; "" is the archive's root). Exclude lists paths relative to
// Local that are left out.
type Source struct {
	Archive string
	Local   string
	Exclude []string
	// Optional: a missing Local is no error (public/, node_modules/).
	Optional bool
}

// Layout is a server deployment: the bundle's sources and entry, and the
// static part's sources.
type Layout struct {
	Preset string
	Entry  string
	Bundle []Source
	Static []Source
	// Notes are things to tell the person (dependencies packed as they are).
	Notes []string
}

// ValidEntry is the sites server's rule for a start file: a clean relative
// path to a .js, .mjs or .cjs file.
func ValidEntry(entry string) error {
	bad := fmt.Errorf("the entry %q is the server's start file: a relative path to a .js, .mjs or .cjs file", entry)
	if entry == "" || len(entry) > MaxPathBytes || strings.HasPrefix(entry, "/") || strings.Contains(entry, `\`) || path.Clean(entry) != entry ||
		entry == ".." || strings.HasPrefix(entry, "../") {
		return bad
	}
	switch path.Ext(entry) {
	case ".js", ".mjs", ".cjs":
		return nil
	}
	return bad
}

func isFile(p string) bool {
	st, err := os.Stat(p)
	return err == nil && st.Mode().IsRegular()
}

func isDir(p string) bool {
	st, err := os.Stat(p)
	return err == nil && st.IsDir()
}

// packageJSON is what Detect reads from package.json.
type packageJSON struct {
	Dependencies    map[string]string `json:"dependencies"`
	DevDependencies map[string]string `json:"devDependencies"`
}

func (p packageJSON) has(name string) bool {
	_, a := p.Dependencies[name]
	_, b := p.DevDependencies[name]
	return a || b
}

func readPackage(dir string) packageJSON {
	var p packageJSON
	if b, err := os.ReadFile(filepath.Join(dir, "package.json")); err == nil {
		_ = json.Unmarshal(b, &p)
	}
	return p
}

// Detect names the preset of the build output in dir, the app's directory
// after its build; "" when it holds none. A start file (entry) without a
// framework's output is the node preset.
func Detect(dir, entry string) (string, error) {
	pkg := readPackage(dir)
	switch {
	case isDir(filepath.Join(dir, ".next", "standalone")):
		return "next-server", nil
	case isFile(filepath.Join(dir, ".output", "server", "index.mjs")):
		return "nuxt-server", nil
	case isFile(filepath.Join(dir, "build", "index.js")) && pkg.has("@sveltejs/adapter-node"):
		return "sveltekit-node", nil
	case isFile(filepath.Join(dir, "dist", "server", "entry.mjs")):
		return "astro-node", nil
	case entry != "":
		return "node", nil
	case isDir(filepath.Join(dir, ".next")) && pkg.has("next"):
		return "", errors.New(`.next/standalone does not exist: set output: "standalone" in next.config and build again (or deploy the static export with a static site)`)
	case pkg.has("nuxt") || pkg.has("nuxt3"):
		return "", errors.New(".output/server/index.mjs does not exist: build with the default node-server preset (nuxt build)")
	case pkg.has("@sveltejs/kit"):
		return "", errors.New("build/index.js does not exist: use @sveltejs/adapter-node and build again")
	case pkg.has("astro"):
		return "", errors.New(`dist/server/entry.mjs does not exist: use @astrojs/node with mode: "standalone" and build again`)
	}
	return "", nil
}

// findNextApp is the directory of server.js in .next/standalone: "." or,
// for a monorepo (outputFileTracingRoot), the app's path inside it.
func findNextApp(standalone string) (string, error) {
	if isFile(filepath.Join(standalone, "server.js")) {
		return ".", nil
	}
	var found []string
	_ = filepath.WalkDir(standalone, func(p string, d fs.DirEntry, err error) error {
		if err != nil {
			return nil
		}
		rel, _ := filepath.Rel(standalone, p)
		if d.IsDir() && (d.Name() == "node_modules" || strings.Count(filepath.ToSlash(rel), "/") >= 4) {
			return filepath.SkipDir
		}
		if !d.IsDir() && d.Name() == "server.js" && d.Type().IsRegular() {
			found = append(found, filepath.ToSlash(filepath.Dir(rel)))
		}
		return nil
	})
	if len(found) == 1 {
		return found[0], nil
	}
	if len(found) == 0 {
		return "", errors.New(".next/standalone has no server.js: build again with output: \"standalone\"")
	}
	return "", fmt.Errorf(".next/standalone has several server.js (%s): pass --entry with the one to start", strings.Join(found, ", "))
}

func join(a, b string) string {
	if a == "" || a == "." {
		return b
	}
	return a + "/" + b
}

// For lays out preset in dir (the app's directory after its build). entry
// is the start file for the node preset (and replaces a preset's default).
func For(preset, dir, entry string) (*Layout, error) {
	need := func(rel, why string) error {
		if !isFile(filepath.Join(dir, filepath.FromSlash(rel))) {
			return fmt.Errorf("%s does not exist: %s", rel, why)
		}
		return nil
	}
	deps := func(l *Layout) {
		l.Bundle = append(l.Bundle,
			Source{Archive: "package.json", Local: filepath.Join(dir, "package.json")},
			Source{Archive: "node_modules", Local: filepath.Join(dir, "node_modules"), Optional: true})
		if isDir(filepath.Join(dir, "node_modules")) {
			l.Notes = append(l.Notes, "node_modules is packed as it is: run your package manager's production install first "+
				"(npm prune --omit=dev, pnpm prune --prod) to keep the bundle small")
		}
	}
	l := &Layout{Preset: preset}
	switch preset {
	case "next-server":
		standalone := filepath.Join(dir, ".next", "standalone")
		if !isDir(standalone) {
			return nil, errors.New(`.next/standalone does not exist: set output: "standalone" in next.config and build again`)
		}
		app := "."
		if entry != "" {
			app = path.Dir(entry)
		} else {
			var err error
			if app, err = findNextApp(standalone); err != nil {
				return nil, err
			}
		}
		l.Entry = join(app, "server.js")
		if entry != "" {
			l.Entry = entry
		}
		// The framework's own layout: .next/static and public/ beside server.js.
		l.Bundle = []Source{
			{Archive: "", Local: standalone, Exclude: []string{join(app, ".next/static"), join(app, "public")}},
			{Archive: join(app, ".next/static"), Local: filepath.Join(dir, ".next", "static"), Optional: true},
			{Archive: join(app, "public"), Local: filepath.Join(dir, "public"), Optional: true},
		}
		l.Static = []Source{
			{Archive: "_next/static", Local: filepath.Join(dir, ".next", "static"), Optional: true},
			{Archive: "", Local: filepath.Join(dir, "public"), Optional: true},
		}
	case "nuxt-server":
		if err := need(".output/server/index.mjs", "build with the default node-server preset (nuxt build)"); err != nil {
			return nil, err
		}
		l.Entry = ".output/server/index.mjs"
		l.Bundle = []Source{{Archive: ".output", Local: filepath.Join(dir, ".output")}}
		l.Static = []Source{{Archive: "", Local: filepath.Join(dir, ".output", "public"), Optional: true}}
	case "sveltekit-node":
		if err := need("build/index.js", "use @sveltejs/adapter-node"); err != nil {
			return nil, err
		}
		if err := need("package.json", "the server needs its package.json"); err != nil {
			return nil, err
		}
		l.Entry = "build/index.js"
		l.Bundle = []Source{{Archive: "build", Local: filepath.Join(dir, "build")}}
		deps(l)
		l.Static = []Source{{Archive: "", Local: filepath.Join(dir, "build", "client"), Optional: true}}
	case "astro-node":
		if err := need("dist/server/entry.mjs", `use @astrojs/node with mode: "standalone"`); err != nil {
			return nil, err
		}
		if err := need("package.json", "the server needs its package.json"); err != nil {
			return nil, err
		}
		l.Entry = "dist/server/entry.mjs"
		l.Bundle = []Source{{Archive: "dist", Local: filepath.Join(dir, "dist")}}
		deps(l)
		l.Static = []Source{{Archive: "", Local: filepath.Join(dir, "dist", "client"), Optional: true}}
	case "node":
		if entry == "" {
			return nil, errors.New("a Node.js server needs its start file: --entry <file> (relative to the directory)")
		}
		l.Entry = entry
		l.Bundle = []Source{{Archive: "", Local: dir, Exclude: []string{"arianet", ".arianet-static"}}}
		if isDir(filepath.Join(dir, "node_modules")) {
			l.Notes = append(l.Notes, "node_modules is packed as it is: run your package manager's production install first to keep the bundle small")
		}
		l.Static = []Source{{Archive: "", Local: filepath.Join(dir, "public"), Optional: true}}
	default:
		return nil, fmt.Errorf("unknown server preset %q: one of %s", preset, strings.Join(Presets, ", "))
	}
	if entry != "" {
		l.Entry = entry
	}
	if err := ValidEntry(l.Entry); err != nil {
		return nil, err
	}
	return l, nil
}

// Info is what WriteBundle packed.
type Info struct {
	Entries  int64
	Unpacked int64
	Bytes    int64  // the gzip tar's size
	SHA256   string // its digest, hex
	Skipped  []string
}

// checkPath refuses an archive path the sites server refuses.
func checkPath(p string) error {
	if p == "" || len(p) > MaxPathBytes || strings.HasPrefix(p, "/") {
		return fmt.Errorf("%q cannot be packed: a path is relative and at most %d bytes", p, MaxPathBytes)
	}
	for _, seg := range strings.Split(p, "/") {
		if seg == "" || seg == "." || seg == ".." {
			return fmt.Errorf("%q cannot be packed: empty, . or .. segments are refused", p)
		}
	}
	if strings.ContainsFunc(p, func(r rune) bool { return r == '\\' || r < 0x20 || r == 0x7f }) {
		return fmt.Errorf("%q cannot be packed: backslashes and control characters are refused in paths", p)
	}
	return nil
}

// CheckLink is the runtime's rule for a symbolic link at link (an archive
// path): a relative target whose ".." segments all come first and that
// stays inside the bundle.
func CheckLink(link, target string) error {
	bad := func(why string) error { return fmt.Errorf("%s -> %s: %s", link, target, why) }
	if target == "" || len(target) > MaxPathBytes || strings.HasPrefix(target, "/") || strings.Contains(target, `\`) ||
		strings.ContainsFunc(target, func(r rune) bool { return r < 0x20 || r == 0x7f }) {
		return bad("a link's target must be a relative path inside the bundle")
	}
	down := false
	for _, seg := range strings.Split(target, "/") {
		switch seg {
		case "", ".":
		case "..":
			if down {
				return bad("'..' only at the start of a link's target")
			}
		default:
			down = true
		}
	}
	if r := path.Join(path.Dir(link), target); r == ".." || strings.HasPrefix(r, "../") {
		return bad("the link leaves the bundle")
	}
	return nil
}

// skipped reports whether a walked entry is never packed.
func skipped(rel string, src Source) bool {
	base := path.Base(rel)
	if base == ".git" || base == ".DS_Store" {
		return true
	}
	for _, x := range src.Exclude {
		if rel == x {
			return true
		}
	}
	return false
}

// bundleWriter packs entries with the runtime's checks.
type bundleWriter struct {
	tw    *tar.Writer
	info  *Info
	seen  map[string]byte
	links map[string]bool
	entry string
	found bool
}

func (b *bundleWriter) add(name string, typ byte) error {
	if err := checkPath(name); err != nil {
		return err
	}
	if prev, dup := b.seen[name]; dup {
		if typ == tar.TypeDir && prev == tar.TypeDir {
			return errDupDir
		}
		return fmt.Errorf("%q would be in the server bundle twice", name)
	}
	for d := path.Dir(name); d != "."; d = path.Dir(d) {
		if b.links[d] {
			return fmt.Errorf("%q is inside the link %q", name, d)
		}
	}
	if b.info.Entries++; b.info.Entries > MaxEntries {
		return fmt.Errorf("the server bundle has more than %d entries", MaxEntries)
	}
	b.seen[name] = typ
	return nil
}

var errDupDir = errors.New("directory listed twice")

func (b *bundleWriter) dir(name string) error {
	if err := b.add(name, tar.TypeDir); err != nil {
		if errors.Is(err, errDupDir) {
			return nil
		}
		return err
	}
	return b.tw.WriteHeader(&tar.Header{Typeflag: tar.TypeDir, Name: name + "/", Mode: 0o755, ModTime: archiveTime})
}

func (b *bundleWriter) file(name, local string, mode fs.FileMode, size int64) error {
	if err := b.add(name, tar.TypeReg); err != nil {
		return err
	}
	if b.info.Unpacked+size > MaxUnpacked {
		return fmt.Errorf("the server bundle unpacks into more than %d bytes (1.5 GiB)", int64(MaxUnpacked))
	}
	b.info.Unpacked += size
	perm := int64(0o644)
	if mode&0o111 != 0 {
		perm = 0o755
	}
	if err := b.tw.WriteHeader(&tar.Header{Typeflag: tar.TypeReg, Name: name, Size: size, Mode: perm, ModTime: archiveTime}); err != nil {
		return err
	}
	f, err := os.Open(local)
	if err != nil {
		return err
	}
	defer func() { _ = f.Close() }()
	if n, err := io.CopyN(b.tw, f, size); err != nil || n != size {
		return fmt.Errorf("%s changed while it was packed", local)
	}
	if name == b.entry {
		b.found = true
	}
	return nil
}

func (b *bundleWriter) link(name, target string) error {
	if err := b.add(name, tar.TypeSymlink); err != nil {
		return err
	}
	if err := CheckLink(name, filepath.ToSlash(target)); err != nil {
		return fmt.Errorf("the server bundle cannot hold the link %w", err)
	}
	b.links[name] = true
	return b.tw.WriteHeader(&tar.Header{Typeflag: tar.TypeSymlink, Name: name, Linkname: filepath.ToSlash(target), Mode: 0o777, ModTime: archiveTime})
}

// parents adds the directories above name not yet in the archive.
func (b *bundleWriter) parents(name string) error {
	var dirs []string
	for d := path.Dir(name); d != "." && d != "/"; d = path.Dir(d) {
		if _, ok := b.seen[d]; ok {
			break
		}
		dirs = append(dirs, d)
	}
	for i := len(dirs) - 1; i >= 0; i-- {
		if err := b.dir(dirs[i]); err != nil {
			return err
		}
	}
	return nil
}

func (b *bundleWriter) source(src Source) error {
	root := src.Local
	st, err := os.Lstat(root)
	if errors.Is(err, fs.ErrNotExist) && src.Optional {
		return nil
	}
	if err != nil {
		return err
	}
	if st.Mode()&fs.ModeSymlink != 0 {
		if root, err = filepath.EvalSymlinks(root); err != nil {
			return err
		}
		if st, err = os.Stat(root); err != nil {
			return err
		}
	}
	if !st.IsDir() {
		if src.Archive == "" {
			return fmt.Errorf("%s is a file: it needs a path in the bundle", src.Local)
		}
		if err := b.parents(src.Archive); err != nil {
			return err
		}
		return b.file(src.Archive, root, st.Mode(), st.Size())
	}
	if src.Archive != "" {
		if err := b.parents(src.Archive); err != nil {
			return err
		}
		if err := b.dir(src.Archive); err != nil {
			return err
		}
	}
	return filepath.WalkDir(root, func(p string, d fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		if p == root {
			return nil
		}
		relOS, err := filepath.Rel(root, p)
		if err != nil {
			return err
		}
		rel := filepath.ToSlash(relOS)
		if skipped(rel, src) {
			if d.IsDir() {
				return filepath.SkipDir
			}
			return nil
		}
		name := join(src.Archive, rel)
		switch {
		case d.IsDir():
			return b.dir(name)
		case d.Type()&fs.ModeSymlink != 0:
			target, err := os.Readlink(p)
			if err != nil {
				return err
			}
			return b.link(name, target)
		case d.Type().IsRegular():
			info, err := d.Info()
			if err != nil {
				return err
			}
			return b.file(name, p, info.Mode(), info.Size())
		default:
			b.info.Skipped = append(b.info.Skipped, name)
			return nil
		}
	})
}

// WriteBundle packs the layout's bundle as a gzip tar into w, refusing
// what the sites server would refuse, and measures its size and SHA-256.
func WriteBundle(w io.Writer, l *Layout) (*Info, error) {
	info := &Info{}
	h := sha256.New()
	cw := &countWriter{w: io.MultiWriter(w, h)}
	gz := gzip.NewWriter(cw)
	b := &bundleWriter{tw: tar.NewWriter(gz), info: info, seen: map[string]byte{}, links: map[string]bool{}, entry: l.Entry}
	for _, src := range l.Bundle {
		if err := b.source(src); err != nil {
			return nil, err
		}
	}
	if !b.found {
		return nil, fmt.Errorf("the server bundle has no file %s (its entry)", l.Entry)
	}
	if err := b.tw.Close(); err != nil {
		return nil, err
	}
	if err := gz.Close(); err != nil {
		return nil, err
	}
	info.Bytes = cw.n
	info.SHA256 = hex.EncodeToString(h.Sum(nil))
	return info, nil
}

type countWriter struct {
	w io.Writer
	n int64
}

func (c *countWriter) Write(p []byte) (int, error) {
	n, err := c.w.Write(p)
	c.n += int64(n)
	return n, err
}

// CheckFile reads a prebuilt server bundle (a gzip tar) with the sites
// server's rules and measures it: entry must be a regular file of it.
func CheckFile(file, entry string) (*Info, error) {
	if err := ValidEntry(entry); err != nil {
		return nil, err
	}
	f, err := os.Open(file)
	if err != nil {
		return nil, err
	}
	defer func() { _ = f.Close() }()
	h := sha256.New()
	cr := &countReader{r: io.TeeReader(f, h)}
	info, err := check(cr, entry)
	if err != nil {
		return nil, fmt.Errorf("%s: %w", file, err)
	}
	if _, err := io.Copy(io.Discard, cr); err != nil {
		return nil, err
	}
	info.Bytes = cr.n
	info.SHA256 = hex.EncodeToString(h.Sum(nil))
	return info, nil
}

type countReader struct {
	r io.Reader
	n int64
}

func (c *countReader) Read(p []byte) (int, error) {
	n, err := c.r.Read(p)
	c.n += int64(n)
	return n, err
}

func check(r io.Reader, entry string) (*Info, error) {
	info := &Info{}
	br := bufio.NewReader(r)
	if magic, err := br.Peek(2); err != nil || magic[0] != 0x1f || magic[1] != 0x8b {
		return nil, errors.New("a server bundle is a gzip-compressed tar archive (server.tar.gz)")
	}
	gz, err := gzip.NewReader(br)
	if err != nil {
		return nil, fmt.Errorf("not valid gzip: %w", err)
	}
	gz.Multistream(false)
	tr := tar.NewReader(gz)
	seen := map[string]byte{}
	links := map[string]bool{}
	found := false
	for {
		hdr, err := tr.Next()
		if errors.Is(err, io.EOF) {
			break
		}
		if err != nil {
			return nil, fmt.Errorf("cannot be read: %w", err)
		}
		if hdr.Typeflag == tar.TypeXGlobalHeader {
			continue
		}
		if info.Entries++; info.Entries > MaxEntries {
			return nil, fmt.Errorf("a server bundle holds at most %d entries", MaxEntries)
		}
		name := strings.TrimPrefix(hdr.Name, "./")
		name = strings.TrimSuffix(name, "/")
		if name == "" || name == "." {
			continue
		}
		if err := checkPath(name); err != nil {
			return nil, err
		}
		if prev, dup := seen[name]; dup {
			if hdr.Typeflag == tar.TypeDir && prev == tar.TypeDir {
				continue
			}
			return nil, fmt.Errorf("%q is in the server bundle twice", name)
		}
		for d := path.Dir(name); d != "."; d = path.Dir(d) {
			if links[d] {
				return nil, fmt.Errorf("%q is inside the link %q", name, d)
			}
		}
		switch hdr.Typeflag {
		case tar.TypeDir:
		case tar.TypeReg:
			if hdr.Size < 0 || info.Unpacked+hdr.Size > MaxUnpacked {
				return nil, fmt.Errorf("a server bundle unpacks into at most %d bytes", int64(MaxUnpacked))
			}
			info.Unpacked += hdr.Size
			if name == entry {
				found = true
			}
		case tar.TypeSymlink:
			if err := CheckLink(name, hdr.Linkname); err != nil {
				return nil, err
			}
			links[name] = true
		case tar.TypeLink:
			return nil, fmt.Errorf("%q is a hard link; hard links are not allowed", name)
		default:
			return nil, fmt.Errorf("%q is not a file, a directory or a symlink", name)
		}
		seen[name] = hdr.Typeflag
	}
	if _, err := io.Copy(io.Discard, gz); err != nil {
		return nil, fmt.Errorf("truncated or damaged: %w", err)
	}
	if !found {
		return nil, fmt.Errorf("the server bundle has no file %q (the entry)", entry)
	}
	return info, nil
}
