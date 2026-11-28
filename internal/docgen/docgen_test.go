package docgen

import (
	"bytes"
	"flag"
	"os"
	"path/filepath"
	"reflect"
	"sort"
	"strings"
	"testing"

	"github.com/spf13/cobra"
)

var update = flag.Bool("update", false, "rewrite the golden files in testdata")

func run(*cobra.Command, []string) {}

// fakeTree is a small command tree with the cases the generator must get
// right: nested groups, inherited flags, required flags, defaults, aliases,
// hidden commands and flags, scopes, and help text with MDX-hostile
// characters.
func fakeTree() *cobra.Command {
	root := &cobra.Command{Use: "demo", Short: "Demo CLI", Long: "Demo CLI manages <things>.\n\nGet started:\n  demo widgets list   List widgets"}
	root.PersistentFlags().StringP("output", "o", "", "output format: table|json")

	widgets := &cobra.Command{
		Use:         "widgets",
		Aliases:     []string{"widget", "w"},
		Short:       "Manage widgets {beta}",
		Annotations: map[string]string{AnnotationScopes: "widgets:read (reads), widgets:write (changes)"},
	}
	widgets.PersistentFlags().String("region", "", "region to call, e.g. <iran-1>")

	list := &cobra.Command{Use: "list", Short: "List widgets", Example: "  demo widgets list\n  demo widgets list -o json", Run: run}
	list.Flags().Int("limit", 20, "at most this many")
	list.Flags().Bool("all", false, "every page")
	list.Flags().String("format", "{{.Name}}", "a Go template like {{.Name}} | {{.ID}}")

	create := &cobra.Command{
		Use:     "create <name>",
		Short:   "Create a widget",
		Long:    "Create a widget. Names may use *stars*, [brackets] and a & b.\n\n- one item\n- two {items}",
		Example: "  demo widgets create box --size 3 --tag '{\"a\":1}'",
		Run:     run,
	}
	create.Flags().Int("size", 1, "size in <units>")
	create.Flags().StringSlice("tag", nil, "tags")
	create.Flags().String("secret", "", "hidden")
	_ = create.Flags().MarkHidden("secret")
	_ = create.MarkFlagRequired("size")

	parts := &cobra.Command{Use: "parts", Short: "Parts of a widget"}
	parts.AddCommand(&cobra.Command{Use: "get <widget> <part>", Short: "Show a part", Example: "  demo widgets parts get box lid", Run: run})

	widgets.AddCommand(list, create, parts, &cobra.Command{Use: "secret", Short: "Hidden", Hidden: true, Run: run})

	version := &cobra.Command{Use: "version", Short: "Print the version", Example: "  demo version", Run: run}
	root.AddCommand(version, widgets)
	return root
}

func TestGenerateGolden(t *testing.T) {
	for _, locale := range []string{"en", "fa"} {
		files, err := Generate(fakeTree(), Options{Locale: locale})
		if err != nil {
			t.Fatal(err)
		}
		var names []string
		for n := range files {
			names = append(names, n)
		}
		sort.Strings(names)
		if want := []string{"index.md", "version.md", "widgets.md"}; !reflect.DeepEqual(names, want) {
			t.Fatalf("%s: files %v, want %v", locale, names, want)
		}
		for _, n := range names {
			golden := filepath.Join("testdata", locale, n)
			if *update {
				if err := os.MkdirAll(filepath.Dir(golden), 0o755); err != nil {
					t.Fatal(err)
				}
				if err := os.WriteFile(golden, files[n], 0o644); err != nil {
					t.Fatal(err)
				}
				continue
			}
			want, err := os.ReadFile(golden)
			if err != nil {
				t.Fatalf("%v (run go test ./internal/docgen -update)", err)
			}
			if !bytes.Equal(files[n], want) {
				t.Errorf("%s differs from %s (run go test ./internal/docgen -update and review the diff):\n%s", n, golden, files[n])
			}
		}
	}
}

func TestGenerateIsDeterministic(t *testing.T) {
	first, err := Generate(fakeTree(), Options{Locale: "en"})
	if err != nil {
		t.Fatal(err)
	}
	for i := 0; i < 5; i++ {
		again, _ := Generate(fakeTree(), Options{Locale: "en"})
		if !reflect.DeepEqual(first, again) {
			t.Fatal("two runs over the same tree differ")
		}
	}
	// Adding commands in another order gives the same pages.
	reordered := fakeTree()
	var w *cobra.Command
	for _, c := range reordered.Commands() {
		if c.Name() == "widgets" {
			w = c
		}
	}
	kids := w.Commands()
	w.RemoveCommand(kids...)
	for i := len(kids) - 1; i >= 0; i-- {
		w.AddCommand(kids[i])
	}
	again, _ := Generate(reordered, Options{Locale: "en"})
	if !reflect.DeepEqual(first, again) {
		t.Fatal("the order commands are added in changes the pages")
	}
}

func TestEscaping(t *testing.T) {
	files, _ := Generate(fakeTree(), Options{Locale: "en"})
	page := string(files["widgets.md"])
	for _, want := range []string{
		`Manage widgets \{beta\}`,                            // a brace would start a JSX expression
		`size in \<units\>`,                                  // < would start a tag
		`\*stars\*, \[brackets\] and a \& b`,                 // Markdown punctuation stays literal
		"- two \\{items\\}",                                  // list items are escaped too
		"`{{.Name}}`",                                        // inside code nothing is escaped
		`a Go template like \{\{.Name\}\} \| \{\{.ID\}\}`,    // a pipe would split the table cell
		"demo widgets create box --size 3 --tag '{\"a\":1}'", // examples are code, verbatim
	} {
		if !strings.Contains(page, want) {
			t.Errorf("page lacks %q", want)
		}
	}
	// Outside code blocks no raw brace or angle bracket is left.
	inFence := false
	for _, line := range strings.Split(page, "\n") {
		if strings.HasPrefix(line, "```") {
			inFence = !inFence
			continue
		}
		if inFence || strings.HasPrefix(line, "{/*") || strings.HasPrefix(line, "description:") {
			continue
		}
		prose := stripCode(stripAnchor(line))
		for i, r := range prose {
			if strings.ContainsRune("{}<>", r) && (i == 0 || prose[i-1] != '\\') {
				t.Errorf("unescaped %q in %q", r, line)
				break
			}
		}
	}
}

// stripAnchor drops a heading's {#id}.
func stripAnchor(line string) string {
	if i := strings.Index(line, " {#"); i >= 0 && strings.HasPrefix(line, "#") {
		return line[:i]
	}
	return line
}

// stripCode drops inline code spans.
func stripCode(line string) string {
	var b strings.Builder
	in := false
	for _, r := range line {
		if r == '`' {
			in = !in
			continue
		}
		if !in {
			b.WriteRune(r)
		}
	}
	return b.String()
}

func TestSectionContent(t *testing.T) {
	files, _ := Generate(fakeTree(), Options{Locale: "en"})
	page := string(files["widgets.md"])
	for _, want := range []string{
		"## `demo widgets create` {#demo-widgets-create}",
		"## `demo widgets parts get` {#demo-widgets-parts-get}",
		"| `--limit` | `int` | `20` | at most this many |",
		"| `--all` | `bool` |  | every page |",
		"| `--size` | `int` | `1` | **required.** size in \\<units\\> |",
		"**Aliases:** `w`, `widget`",
		"**Token scopes:** widgets\\:read (reads), widgets\\:write (changes)",
		"**Inherited flags:** `--region` (from [`demo widgets`](#demo-widgets))",
		"- [`parts`](#demo-widgets-parts): Parts of a widget",
		"demo widgets <command>",
	} {
		if !strings.Contains(page, want) {
			t.Errorf("page lacks %q", want)
		}
	}
	for _, unwanted := range []string{"secret", "--output"} {
		if strings.Contains(page, unwanted) {
			t.Errorf("page shows %q (hidden, or a global flag that belongs on the index)", unwanted)
		}
	}
	index := string(files["index.md"])
	if !strings.Contains(index, "| `-o`, `--output` | `string` |  | output format: table\\|json |") {
		t.Errorf("index lacks the global flags:\n%s", index)
	}
	fa, _ := Generate(fakeTree(), Options{Locale: "fa"})
	if !strings.Contains(string(fa["widgets.md"]), "## `demo widgets create` {#demo-widgets-create}") {
		t.Error("the fa page has other anchors than the en page")
	}
}

func TestCheck(t *testing.T) {
	if p := Check(fakeTree()); len(p) != 0 {
		t.Fatalf("the fake tree is complete, got %v", p)
	}
	root := fakeTree()
	root.AddCommand(&cobra.Command{Use: "bare", Run: run})
	grp := &cobra.Command{Use: "grp", Short: "A group"}
	grp.AddCommand(&cobra.Command{Use: "leaf", Short: "No example", Run: run})
	root.AddCommand(grp, &cobra.Command{Use: "quiet", Hidden: true, Run: run})
	want := []string{"demo bare: no Example", "demo bare: no Short description", "demo grp leaf: no Example"}
	if got := Check(root); !reflect.DeepEqual(got, want) {
		t.Fatalf("Check = %v, want %v", got, want)
	}
}

func TestAnchor(t *testing.T) {
	c := &cobra.Command{Use: "revoke-all"}
	p := &cobra.Command{Use: "Sessions"}
	r := &cobra.Command{Use: "arianet"}
	r.AddCommand(p)
	p.AddCommand(c)
	if got := Anchor(c); got != "arianet-sessions-revoke-all" {
		t.Fatalf("Anchor = %q", got)
	}
}

func TestUnknownLocale(t *testing.T) {
	if _, err := Generate(fakeTree(), Options{Locale: "de"}); err == nil {
		t.Fatal("want an error for an unknown locale")
	}
}

func TestWrite(t *testing.T) {
	dir := filepath.Join(t.TempDir(), "ref")
	names, err := Write(fakeTree(), dir, Options{Locale: "en"})
	if err != nil {
		t.Fatal(err)
	}
	if len(names) != 3 {
		t.Fatalf("wrote %v", names)
	}
	if _, err := os.Stat(filepath.Join(dir, "widgets.md")); err != nil {
		t.Fatal(err)
	}
}
