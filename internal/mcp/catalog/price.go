package catalog

import (
	"encoding/json"
	"regexp"
	"strings"
)

var wordSplit = regexp.MustCompile(`[^a-z0-9]+`)

func tokens(s string) []string {
	var out []string
	for _, w := range wordSplit.Split(strings.ToLower(s), -1) {
		if w != "" {
			out = append(out, w)
		}
	}
	return out
}

// parent is the path without its last segment.
func parent(p string) string {
	i := strings.LastIndex(p, "/")
	if i <= 0 {
		return ""
	}
	return p[:i]
}

func lastSegment(p string) string {
	return p[strings.LastIndex(p, "/")+1:]
}

// bodyFields are the top-level properties of a tool's JSON body.
func bodyFields(t Tool) map[string]bool {
	var s struct {
		Properties map[string]struct {
			Properties map[string]json.RawMessage `json:"properties"`
		} `json:"properties"`
	}
	out := map[string]bool{}
	if json.Unmarshal(t.InputSchema, &s) != nil {
		return out
	}
	for name := range s.Properties[ArgBody].Properties {
		out[name] = true
	}
	return out
}

func pathArgs(t Tool) []Param {
	var out []Param
	for _, p := range t.Params {
		if p.In == "path" {
			out = append(out, p)
		}
	}
	return out
}

// priceFor finds how to price a billable call within its product:
//  1. a quote endpoint next to it (POST .../quote, .../ip-quote for
//     .../ip-orders), called with the same path arguments and body;
//  2. the plan the body names (GET /plans/{id}, or the plan list filtered
//     to it), for orders and plan changes;
//  3. the product's price list (GET /pricing, /prices, /volume-prices).
func priceFor(t Tool, all []Tool) *PriceRef {
	if t.Body != nil && !t.Body.Binary {
		myTokens := tokens(lastSegment(t.Path))
		for _, q := range all {
			if q.Method != "POST" || q.Class != ClassRead || parent(q.Path) != parent(t.Path) {
				continue
			}
			qt := tokens(lastSegment(q.Path))
			if !contains(qt, "quote") && !contains(qt, "estimate") {
				continue
			}
			ok := true
			for _, w := range qt {
				if w != "quote" && w != "estimate" && !contains(myTokens, w) {
					ok = false
				}
			}
			if !ok || !sameArgs(pathArgs(q), pathArgs(t)) {
				continue
			}
			ref := &PriceRef{Tool: q.Name, SendBody: true, Args: map[string]string{}}
			for _, p := range pathArgs(q) {
				ref.Args[p.Arg] = "path:" + p.Arg
			}
			if len(ref.Args) == 0 {
				ref.Args = nil
			}
			return ref
		}
	}

	fields := bodyFields(t)
	planField := ""
	for _, f := range []string{"plan_id", "plan", "plan_code"} {
		if fields[f] {
			planField = f
			break
		}
	}
	if planField != "" {
		// GET /plans/{id} with the body's plan id.
		if planField == "plan_id" {
			for _, q := range all {
				pa := pathArgs(q)
				if q.Method == "GET" && len(pa) == 1 && samePath(q.Path, "/plans/{id}") {
					return &PriceRef{Tool: q.Name, Args: map[string]string{pa[0].Arg: "body:plan_id"}}
				}
			}
		}
		for _, q := range all {
			if q.Method == "GET" && q.Path == "/plans" {
				match := "id"
				if planField != "plan_id" {
					match = "code"
				}
				return &PriceRef{Tool: q.Name, Filter: map[string]string{match: planField}}
			}
		}
	}

	var best *Tool
	bestScore := -1
	myTokens := tokens(t.Path)
	for i, q := range all {
		if q.Method != "GET" || len(pathArgs(q)) > 0 || q.Public {
			continue
		}
		seg := lastSegment(q.Path)
		if !strings.Contains(seg, "pric") {
			continue
		}
		score := 0
		for _, w := range tokens(seg) {
			if strings.HasPrefix(w, "pric") {
				continue
			}
			if contains(myTokens, w) || contains(myTokens, w+"s") {
				score += 2
			} else {
				score--
			}
		}
		if score > bestScore {
			best, bestScore = &all[i], score
		}
	}
	if best != nil {
		return &PriceRef{Tool: best.Name}
	}
	for _, q := range all {
		if q.Method == "GET" && q.Path == "/plans" {
			return &PriceRef{Tool: q.Name}
		}
	}
	return nil
}

func sameArgs(a, b []Param) bool {
	if len(a) > len(b) {
		return false
	}
	for _, x := range a {
		found := false
		for _, y := range b {
			if x.Arg == y.Arg {
				found = true
			}
		}
		if !found {
			return false
		}
	}
	return true
}
