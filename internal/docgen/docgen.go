// Package docgen turns the cobra command tree into the CLI's command
// reference: one Markdown page per top-level command plus an index, in the
// Markdown flavour the documentation site (Docusaurus, MDX) reads.
//
// The output is a pure function of the tree: commands and flags are sorted,
// nothing depends on the clock or the build, so an unchanged command gives
// an unchanged page and the release automation opens no empty changes.
package docgen

import (
	"bytes"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"unicode"

	"github.com/spf13/cobra"
	"github.com/spf13/pflag"
)

// AnnotationScopes is the command annotation that names the API token
// scopes a command (and the commands under it) needs. Commands that do not
// declare it get no scope line: the reference never guesses.
const AnnotationScopes = "arianet/token-scopes"

// Options control the generated pages.
type Options struct {
	// Locale is "fa" or "en": it picks the intro line, the section labels
	// and the page descriptions. The command help itself is the same in
	// both, as the CLI prints it.
	Locale string
	// OverviewLink is the hand-written CLI page the index links to,
	// relative to the generated directory (default ../cli.md).
	OverviewLink string
}

// Skipped reports whether a command stays out of the reference and the
// help check: hidden, deprecated, cobra's own help and completion.
func Skipped(c *cobra.Command) bool {
	return c.Hidden || c.Deprecated != "" || c.Name() == "help" || c.Name() == "completion"
}

// visibleChildren are the subcommands that are documented, sorted by name.
func visibleChildren(c *cobra.Command) []*cobra.Command {
	var out []*cobra.Command
	for _, k := range c.Commands() {
		if !Skipped(k) {
			out = append(out, k)
		}
	}
	sort.Slice(out, func(i, j int) bool { return out[i].Name() < out[j].Name() })
	return out
}

// IsLeaf reports whether a command has no documented subcommands.
func IsLeaf(c *cobra.Command) bool { return len(visibleChildren(c)) == 0 }

// Check lists every documented command without a Short description and
// every documented leaf without an Example, sorted by command path.
func Check(root *cobra.Command) []string {
	var problems []string
	var walk func(c *cobra.Command)
	walk = func(c *cobra.Command) {
		if strings.TrimSpace(c.Short) == "" {
			problems = append(problems, c.CommandPath()+": no Short description")
		}
		kids := visibleChildren(c)
		if len(kids) == 0 && c != root && strings.TrimSpace(c.Example) == "" {
			problems = append(problems, c.CommandPath()+": no Example")
		}
		for _, k := range kids {
			walk(k)
		}
	}
	walk(root)
	sort.Strings(problems)
	return problems
}

// Anchor is the stable heading ID of a command: its path in lower case,
// words joined by dashes (arianet baas projects list ->
// arianet-baas-projects-list).
func Anchor(c *cobra.Command) string {
	var b strings.Builder
	dash := false
	for _, r := range strings.ToLower(c.CommandPath()) {
		if (r >= 'a' && r <= 'z') || (r >= '0' && r <= '9') {
			b.WriteRune(r)
			dash = false
			continue
		}
		if !dash && b.Len() > 0 {
			b.WriteByte('-')
			dash = true
		}
	}
	return strings.TrimRight(b.String(), "-")
}

// Generate returns the reference as file name -> content: index.md plus
// <command>.md for every documented top-level command.
func Generate(root *cobra.Command, opts Options) (map[string][]byte, error) {
	t, ok := texts[opts.Locale]
	if !ok {
		return nil, fmt.Errorf("unknown locale %q (want fa or en)", opts.Locale)
	}
	if opts.OverviewLink == "" {
		opts.OverviewLink = "../cli.md"
	}
	settleFlags(root)
	g := &generator{root: root, t: t, opts: opts}
	files := map[string][]byte{}
	groups := visibleChildren(root)
	for i, c := range groups {
		files[c.Name()+".md"] = g.page(c, i+1)
	}
	files["index.md"] = g.index(groups)
	return files, nil
}

// settleFlags makes cobra merge every command's inherited flags now. It does
// that lazily, and UseLine ("[flags]") reads the merged set, so without this
// the first run over a fresh tree would differ from the next.
func settleFlags(c *cobra.Command) {
	c.InheritedFlags()
	c.LocalFlags()
	for _, k := range c.Commands() {
		settleFlags(k)
	}
}

// Write generates the reference into dir (created when missing). It only
// writes the files it generates; the release automation replaces the whole
// directory so that a removed command's page goes too.
func Write(root *cobra.Command, dir string, opts Options) ([]string, error) {
	files, err := Generate(root, opts)
	if err != nil {
		return nil, err
	}
	if err := os.MkdirAll(dir, 0o755); err != nil {
		return nil, err
	}
	names := make([]string, 0, len(files))
	for name := range files {
		names = append(names, name)
	}
	sort.Strings(names)
	for _, name := range names {
		if err := os.WriteFile(filepath.Join(dir, name), files[name], 0o644); err != nil {
			return nil, err
		}
	}
	return names, nil
}

type labels struct {
	intro, globalNote                                 string
	indexTitle, indexLabel, indexDesc, pageDesc       string
	commands, globalFlags, usage, aliases, examples   string
	flags, inherited, subcommands, scopes, from       string
	colCommand, colDesc, colFlag, colType, colDefault string
	required                                          string
}

var texts = map[string]labels{
	"en": {
		intro: "This reference is generated from the CLI's own help on every release, so it always matches the latest " +
			"`arianet`. The command help is the same text `arianet <command> --help` prints. For installation, " +
			"configuration and a guided start, see the [CLI page](%s).",
		globalNote: "The [global flags](./index.md#global-flags) work with every command on this page.",
		indexTitle: "arianet command reference",
		indexLabel: "Overview",
		indexDesc:  "Every arianet CLI command with its usage, flags, examples and the API token scopes it needs.",
		pageDesc:   "%s command reference: %s",
		commands:   "Commands", globalFlags: "Global flags", usage: "Usage", aliases: "Aliases", examples: "Examples",
		flags: "Flags", inherited: "Inherited flags", subcommands: "Subcommands", scopes: "Token scopes", from: "from",
		colCommand: "Command", colDesc: "Description", colFlag: "Flag", colType: "Type", colDefault: "Default",
		required: "required",
	},
	"fa": {
		intro: "این مرجع در هر نسخه به طور خودکار از راهنمای خود CLI ساخته می‌شود، پس همیشه با آخرین نسخه `arianet` " +
			"یکی است. متن راهنمای هر دستور همان متن انگلیسی است که `arianet <command> --help` نشان می‌دهد. برای نصب، " +
			"تنظیم توکن و شروع کار، صفحه [رابط خط فرمان](%s) را ببینید.",
		globalNote: "[فلگ‌های سراسری](./index.md#global-flags) با همه دستورهای این صفحه کار می‌کنند.",
		indexTitle: "مرجع دستورهای arianet",
		indexLabel: "نمای کلی",
		indexDesc:  "همه دستورهای CLI آریانت با نحوه استفاده، فلگ‌ها، مثال‌ها و دسترسی‌های توکن API که لازم دارند.",
		pageDesc:   "مرجع دستورهای %s: %s",
		commands:   "دستورها", globalFlags: "فلگ‌های سراسری", usage: "نحوه استفاده", aliases: "نام‌های دیگر", examples: "مثال‌ها",
		flags: "فلگ‌ها", inherited: "فلگ‌های به‌ارث‌رسیده", subcommands: "زیردستورها", scopes: "دسترسی‌های توکن", from: "از",
		colCommand: "دستور", colDesc: "توضیح", colFlag: "فلگ", colType: "نوع", colDefault: "پیش‌فرض",
		required: "الزامی",
	},
}

type generator struct {
	root *cobra.Command
	t    labels
	opts Options
}

const generatedNote = "{/* Generated by `arianet docs gen` from the CLI's command tree. Do not edit by hand: change the CLI's help text instead. */}\n\n"

func frontMatter(b *bytes.Buffer, title, label, desc string, position int) {
	b.WriteString("---\n")
	fmt.Fprintf(b, "title: %s\n", yamlString(title))
	fmt.Fprintf(b, "sidebar_label: %s\n", yamlString(label))
	fmt.Fprintf(b, "sidebar_position: %d\n", position)
	fmt.Fprintf(b, "description: %s\n", yamlString(desc))
	b.WriteString("custom_edit_url: null\n")
	b.WriteString("---\n\n")
}

// yamlString quotes s as a JSON string, which is a valid YAML double-quoted
// scalar.
func yamlString(s string) string {
	var buf bytes.Buffer
	enc := json.NewEncoder(&buf)
	enc.SetEscapeHTML(false)
	_ = enc.Encode(s)
	return strings.TrimSuffix(buf.String(), "\n")
}

func (g *generator) index(groups []*cobra.Command) []byte {
	var b bytes.Buffer
	frontMatter(&b, g.t.indexTitle, g.t.indexLabel, g.t.indexDesc, 0)
	b.WriteString(generatedNote)
	fmt.Fprintf(&b, "# %s\n\n", escapeText(g.t.indexTitle))
	fmt.Fprintf(&b, g.t.intro+"\n\n", g.opts.OverviewLink)
	if g.root.Short != "" {
		b.WriteString(escapeText(oneLine(g.root.Short)) + "\n\n")
	}
	writeLong(&b, g.root.Long)
	fmt.Fprintf(&b, "## %s {#commands}\n\n", g.t.commands)
	fmt.Fprintf(&b, "| %s | %s |\n|---|---|\n", g.t.colCommand, g.t.colDesc)
	for _, c := range groups {
		fmt.Fprintf(&b, "| [`%s`](./%s.md) | %s |\n", cell(c.CommandPath()), c.Name(), cellText(c.Short))
	}
	b.WriteString("\n")
	fmt.Fprintf(&b, "## %s {#global-flags}\n\n", g.t.globalFlags)
	g.flagTable(&b, g.root.PersistentFlags())
	return b.Bytes()
}

func (g *generator) page(top *cobra.Command, position int) []byte {
	var b bytes.Buffer
	frontMatter(&b, top.CommandPath(), top.Name(), fmt.Sprintf(g.t.pageDesc, top.CommandPath(), oneLine(top.Short)), position)
	b.WriteString(generatedNote)
	fmt.Fprintf(&b, "# %s\n\n", escapeText(top.CommandPath()))
	fmt.Fprintf(&b, g.t.intro+"\n\n", g.opts.OverviewLink)
	b.WriteString(g.t.globalNote + "\n\n")
	g.walk(&b, top)
	return b.Bytes()
}

func (g *generator) walk(b *bytes.Buffer, c *cobra.Command) {
	g.section(b, c)
	for _, k := range visibleChildren(c) {
		g.walk(b, k)
	}
}

func (g *generator) section(b *bytes.Buffer, c *cobra.Command) {
	fmt.Fprintf(b, "## `%s` {#%s}\n\n", c.CommandPath(), Anchor(c))
	if c.Short != "" {
		b.WriteString(escapeText(oneLine(c.Short)) + "\n\n")
	}
	if strings.TrimSpace(c.Long) != "" && strings.TrimSpace(c.Long) != strings.TrimSpace(c.Short) {
		writeLong(b, c.Long)
	}
	if scopes := c.Annotations[AnnotationScopes]; scopes != "" {
		fmt.Fprintf(b, "**%s:** %s\n\n", g.t.scopes, escapeText(oneLine(scopes)))
	}

	kids := visibleChildren(c)
	fmt.Fprintf(b, "**%s**\n\n", g.t.usage)
	usage := c.UseLine()
	if len(kids) > 0 && !c.Runnable() {
		usage = c.CommandPath() + " <command>"
	}
	writeFence(b, "text", usage)
	if len(c.Aliases) > 0 {
		aliases := append([]string(nil), c.Aliases...)
		sort.Strings(aliases)
		for i, a := range aliases {
			aliases[i] = "`" + a + "`"
		}
		fmt.Fprintf(b, "**%s:** %s\n\n", g.t.aliases, strings.Join(aliases, ", "))
	}
	if ex := dedent(c.Example); ex != "" {
		fmt.Fprintf(b, "**%s**\n\n", g.t.examples)
		writeFence(b, "bash", ex)
	}
	if hasVisible(c.LocalFlags()) {
		fmt.Fprintf(b, "**%s**\n\n", g.t.flags)
		g.flagTable(b, c.LocalFlags())
	}
	if inh := g.inherited(c); len(inh) > 0 {
		fmt.Fprintf(b, "**%s:** %s\n\n", g.t.inherited, strings.Join(inh, ", "))
	}
	if len(kids) > 0 {
		fmt.Fprintf(b, "**%s**\n\n", g.t.subcommands)
		for _, k := range kids {
			fmt.Fprintf(b, "- [`%s`](#%s): %s\n", k.Name(), Anchor(k), escapeText(oneLine(k.Short)))
		}
		b.WriteString("\n")
	}
}

// inherited lists the visible flags c gets from its ancestors other than the
// root (the global flags are on the index), each linked to the section of
// the command that defines it.
func (g *generator) inherited(c *cobra.Command) []string {
	var out []string
	c.InheritedFlags().VisitAll(func(f *pflag.Flag) {
		if f.Hidden || g.root.PersistentFlags().Lookup(f.Name) != nil {
			return
		}
		owner := c.Parent()
		for p := c.Parent(); p != nil; p = p.Parent() {
			if p.PersistentFlags().Lookup(f.Name) != nil {
				owner = p
				break
			}
		}
		out = append(out, fmt.Sprintf("`--%s` (%s [`%s`](#%s))", f.Name, g.t.from, owner.CommandPath(), Anchor(owner)))
	})
	return out
}

func hasVisible(fs *pflag.FlagSet) bool {
	found := false
	fs.VisitAll(func(f *pflag.Flag) {
		if !f.Hidden {
			found = true
		}
	})
	return found
}

func (g *generator) flagTable(b *bytes.Buffer, fs *pflag.FlagSet) {
	fmt.Fprintf(b, "| %s | %s | %s | %s |\n|---|---|---|---|\n", g.t.colFlag, g.t.colType, g.t.colDefault, g.t.colDesc)
	fs.VisitAll(func(f *pflag.Flag) {
		if f.Hidden {
			return
		}
		name := "`--" + f.Name + "`"
		if f.Shorthand != "" {
			name = "`-" + f.Shorthand + "`, " + name
		}
		def := ""
		if !zeroDefault(f) {
			def = code(f.DefValue)
		}
		desc := cellText(f.Usage)
		if _, ok := f.Annotations[cobra.BashCompOneRequiredFlag]; ok {
			desc = "**" + g.t.required + ".** " + desc
		}
		fmt.Fprintf(b, "| %s | `%s` | %s | %s |\n", name, f.Value.Type(), def, desc)
	})
	b.WriteString("\n")
}

func zeroDefault(f *pflag.Flag) bool {
	switch f.DefValue {
	case "", "false", "0", "0s", "[]", "<nil>":
		return true
	}
	return false
}

// writeLong renders a Long help text: paragraphs are joined and escaped,
// lines of "- " items stay a list, and indented blocks (command lists,
// sample output) become a text code block exactly as the CLI prints them.
func writeLong(b *bytes.Buffer, long string) {
	long = strings.ReplaceAll(strings.TrimSpace(long), "\r\n", "\n")
	if long == "" {
		return
	}
	for _, block := range splitBlocks(long) {
		switch {
		case indented(block):
			writeFence(b, "text", dedent(strings.Join(block, "\n")))
		case listBlock(block):
			for _, l := range block {
				l = strings.TrimSpace(l)
				b.WriteString("- " + escapeText(strings.TrimSpace(l[2:])) + "\n")
			}
			b.WriteString("\n")
		default:
			parts := make([]string, len(block))
			for i, l := range block {
				parts[i] = strings.TrimSpace(l)
			}
			b.WriteString(escapeText(strings.Join(parts, " ")) + "\n\n")
		}
	}
}

func splitBlocks(s string) [][]string {
	var blocks [][]string
	var cur []string
	for _, l := range strings.Split(s, "\n") {
		if strings.TrimSpace(l) == "" {
			if len(cur) > 0 {
				blocks = append(blocks, cur)
				cur = nil
			}
			continue
		}
		cur = append(cur, strings.TrimRight(l, " \t"))
	}
	if len(cur) > 0 {
		blocks = append(blocks, cur)
	}
	return blocks
}

func indented(block []string) bool {
	for _, l := range block {
		if strings.HasPrefix(l, " ") || strings.HasPrefix(l, "\t") {
			return true
		}
	}
	return false
}

func listBlock(block []string) bool {
	for _, l := range block {
		if !strings.HasPrefix(l, "- ") && !strings.HasPrefix(l, "* ") {
			return false
		}
	}
	return true
}

// dedent removes the indentation every non-empty line shares and the blank
// lines around the text.
func dedent(s string) string {
	s = strings.ReplaceAll(s, "\r\n", "\n")
	s = strings.ReplaceAll(s, "\t", "    ")
	lines := strings.Split(s, "\n")
	for len(lines) > 0 && strings.TrimSpace(lines[0]) == "" {
		lines = lines[1:]
	}
	for len(lines) > 0 && strings.TrimSpace(lines[len(lines)-1]) == "" {
		lines = lines[:len(lines)-1]
	}
	min := -1
	for _, l := range lines {
		if strings.TrimSpace(l) == "" {
			continue
		}
		n := len(l) - len(strings.TrimLeft(l, " "))
		if min < 0 || n < min {
			min = n
		}
	}
	for i, l := range lines {
		if len(l) >= min && min > 0 {
			lines[i] = l[min:]
		}
		lines[i] = strings.TrimRight(lines[i], " ")
	}
	return strings.Join(lines, "\n")
}

// writeFence writes s as a fenced code block whose fence is longer than any
// run of backticks inside it.
func writeFence(b *bytes.Buffer, lang, s string) {
	fence := "```"
	for strings.Contains(s, fence) {
		fence += "`"
	}
	fmt.Fprintf(b, "%s%s\n%s\n%s\n\n", fence, lang, s, fence)
}

func oneLine(s string) string { return strings.Join(strings.Fields(s), " ") }

// escapeText makes help text safe as MDX prose: braces would start a JSX
// expression and < a tag, so they and the Markdown punctuation that could
// change the text's meaning are backslash-escaped. A colon before a letter
// (baas:projects:read) would start a text directive, so it is escaped too;
// the one in https:// is left for links.
func escapeText(s string) string {
	var b strings.Builder
	rs := []rune(s)
	for i, r := range rs {
		switch {
		case strings.ContainsRune("\\`*[]{}<>|&", r):
			b.WriteByte('\\')
		case r == ':' && i+1 < len(rs) && unicode.IsLetter(rs[i+1]):
			b.WriteByte('\\')
		}
		b.WriteRune(r)
	}
	return b.String()
}

// cellText is escaped prose for a table cell, on one line.
func cellText(s string) string { return escapeText(oneLine(s)) }

// code is s as inline code in a table cell.
func code(s string) string {
	s = cell(s)
	if strings.Contains(s, "`") {
		return "`` " + s + " ``"
	}
	return "`" + s + "`"
}

// cell is text inside inline code in a table cell: only the pipe needs an
// escape there (GFM splits cells before it parses code).
func cell(s string) string { return strings.ReplaceAll(oneLine(s), "|", "\\|") }
