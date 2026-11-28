// Command specgen generates internal/mcp/catalog/catalog.json from the
// vendored OpenAPI specs (specs/) and checks that it covers every product
// and route of the API gateway.
//
//	go run ./internal/mcp/catalog/specgen -specs specs -out internal/mcp/catalog/catalog.json
//	go run ./internal/mcp/catalog/specgen -specs specs -scan-gateway ../arianet-api   # refresh specs/gateway.json
//	go run ./internal/mcp/catalog/specgen -specs specs -out internal/mcp/catalog/catalog.json -check
package main

import (
	"bytes"
	"encoding/json"
	"flag"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"sort"
	"strings"

	"github.com/ariaservice/arianet-cli/internal/mcp/catalog"
)

func main() {
	specsDir := flag.String("specs", "specs", "directory of the vendored specs")
	out := flag.String("out", "", "catalog file to write (or to compare with -check)")
	scan := flag.String("scan-gateway", "", "path of an arianet-api checkout: rewrite <specs>/gateway.json from its source")
	ref := flag.String("ref", "origin/main", "git ref of the gateway checkout to read")
	check := flag.Bool("check", false, "fail when the catalog is stale or anything is not covered")
	flag.Parse()

	if *scan != "" {
		if err := scanGateway(*scan, *ref, filepath.Join(*specsDir, "gateway.json")); err != nil {
			fail(err)
		}
	}
	if *out == "" {
		return
	}

	gw, specs, err := readSpecs(*specsDir)
	if err != nil {
		fail(err)
	}
	cat, err := catalog.Build(gw, specs)
	if err != nil {
		fail(err)
	}
	if missing := catalog.Check(cat, gw, specs); len(missing) > 0 {
		fail(fmt.Errorf("MCP coverage check failed, %d missing:\n  %s", len(missing), strings.Join(missing, "\n  ")))
	}
	data, err := json.MarshalIndent(cat, "", " ")
	if err != nil {
		fail(err)
	}
	data = append(data, '\n')
	if *check {
		old, err := os.ReadFile(*out)
		if err != nil || !bytes.Equal(old, data) {
			fail(fmt.Errorf("%s is stale: run go generate ./internal/mcp/... and commit it", *out))
		}
		perProduct, perClass := cat.Counts()
		fmt.Printf("MCP catalog OK: %d tools %v %v\n", len(cat.Tools), sorted(perProduct), sorted(perClass))
		return
	}
	if err := os.WriteFile(*out, data, 0o644); err != nil {
		fail(err)
	}
}

func sorted(m map[string]int) string {
	keys := make([]string, 0, len(m))
	for k := range m {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	var b strings.Builder
	for i, k := range keys {
		if i > 0 {
			b.WriteString(" ")
		}
		fmt.Fprintf(&b, "%s=%d", k, m[k])
	}
	return b.String()
}

// readSpecs loads specs/gateway.json and, for /api/v1 and every relayed
// product, its spec: specs/api.yaml and specs/<key>.json.
func readSpecs(dir string) (*catalog.Gateway, []catalog.Spec, error) {
	return catalog.ReadSpecDir(dir)
}

func scanGateway(repo, ref, dest string) error {
	show := func(file string) ([]byte, error) {
		cmd := exec.Command("git", "-C", repo, "show", ref+":"+file)
		var stderr bytes.Buffer
		cmd.Stderr = &stderr
		b, err := cmd.Output()
		if err != nil {
			return nil, fmt.Errorf("git show %s:%s: %v %s", ref, file, err, stderr.String())
		}
		return b, nil
	}
	specsSrc, err := show("internal/handler/service_specs.go")
	if err != nil {
		return err
	}
	scopesSrc, err := show("internal/middleware/scopes.go")
	if err != nil {
		return err
	}
	routerSrc, err := show("internal/router/router.go")
	if err != nil {
		return err
	}
	gw, err := catalog.ScanGateway(specsSrc, scopesSrc, routerSrc)
	if err != nil {
		return err
	}
	rev, _ := exec.Command("git", "-C", repo, "rev-parse", "--short", ref).Output()
	gw.Source = "arianet-api " + ref + " " + strings.TrimSpace(string(rev))
	data, err := json.MarshalIndent(gw, "", " ")
	if err != nil {
		return err
	}
	return os.WriteFile(dest, append(data, '\n'), 0o644)
}

func fail(err error) {
	fmt.Fprintln(os.Stderr, "specgen:", err)
	os.Exit(1)
}
