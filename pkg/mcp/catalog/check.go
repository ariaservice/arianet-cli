package catalog

import (
	"fmt"
	"sort"
	"strings"
)

// Check verifies that the catalog covers everything: every product the
// gateway serves has a spec and tools, every /api/v1 route has a tool, and
// every operation of every spec has a tool. It returns what is missing.
func Check(c *Catalog, gw *Gateway, specs []Spec) []string {
	var missing []string
	products := map[string]bool{}
	for _, p := range c.Products {
		products[p.Key] = true
	}
	byTool := map[string]map[string]bool{} // product -> "METHOD path"
	for _, t := range c.Tools {
		if byTool[t.Product] == nil {
			byTool[t.Product] = map[string]bool{}
		}
		byTool[t.Product][t.Method+" "+t.Path] = true
	}
	if !products[LegacyKey] {
		missing = append(missing, "product "+LegacyKey+" (/api/v1) has no tools")
	}
	for _, s := range gw.Services {
		if !products[s.Key] {
			missing = append(missing, fmt.Sprintf("gateway product %s (%s) has no tools: vendor specs/%s.json", s.Key, s.Prefix(), s.Key))
		}
	}
	for _, r := range gw.Legacy {
		found := false
		for k := range byTool[LegacyKey] {
			parts := strings.SplitN(k, " ", 2)
			if parts[0] == r.Method && samePath(parts[1], r.Path) {
				found = true
			}
		}
		if !found {
			missing = append(missing, fmt.Sprintf("gateway route %s /api/v1%s has no tool: the legacy spec lacks it", r.Method, r.Path))
		}
	}
	for _, s := range specs {
		doc, err := decodeSpec(s.Data)
		if err != nil {
			missing = append(missing, s.File+": "+err.Error())
			continue
		}
		paths, _ := doc["paths"].(map[string]any)
		for p, item := range paths {
			im, _ := item.(map[string]any)
			for _, m := range methods {
				if _, ok := im[m]; ok && !byTool[s.Key][strings.ToUpper(m)+" "+p] {
					missing = append(missing, fmt.Sprintf("%s: %s %s has no tool", s.File, strings.ToUpper(m), p))
				}
			}
		}
	}
	sort.Strings(missing)
	return missing
}

// Counts are the tools per product and per class.
func (c *Catalog) Counts() (perProduct map[string]int, perClass map[string]int) {
	perProduct, perClass = map[string]int{}, map[string]int{}
	for _, t := range c.Tools {
		perProduct[t.Product]++
		perClass[t.Class]++
	}
	return perProduct, perClass
}
