package commands

import (
	"reflect"
	"strings"
	"testing"

	"github.com/ariaservice/arianet-cli/internal/docgen"
)

// Every documented command has a Short description and every leaf command an
// Example: the generated reference (arianet docs gen) shows them, and CI
// fails a change that adds a command without them.
func TestEveryCommandHasHelp(t *testing.T) {
	if problems := docgen.Check(rootCmd); len(problems) > 0 {
		t.Fatalf("%d commands lack help (add a Short, and an Example to leaf commands):\n  %s",
			len(problems), strings.Join(problems, "\n  "))
	}
}

func TestDocsReferenceCoversTheTree(t *testing.T) {
	for _, locale := range []string{"en", "fa"} {
		files, err := docgen.Generate(rootCmd, docgen.Options{Locale: locale})
		if err != nil {
			t.Fatal(err)
		}
		for _, page := range []string{"index.md", "baas.md", "cloud.md", "vps.md"} {
			if len(files[page]) == 0 {
				t.Fatalf("%s: no %s", locale, page)
			}
		}
		if _, ok := files["docs.md"]; ok {
			t.Errorf("%s: the hidden docs command got a page", locale)
		}
		baas := string(files["baas.md"])
		for _, want := range []string{"{#arianet-baas-projects-list}", `baas\:projects\:read (reads`} {
			if !strings.Contains(baas, want) {
				t.Errorf("%s: baas.md lacks %q", locale, want)
			}
		}
		again, _ := docgen.Generate(rootCmd, docgen.Options{Locale: locale})
		if !reflect.DeepEqual(files, again) {
			t.Errorf("%s: two runs differ", locale)
		}
	}
}
