package mcp

import (
	"bytes"
	"encoding/json"
	"testing"

	"github.com/ariaservice/arianet-cli/pkg/mcp/catalog"
	"github.com/ariaservice/arianet-cli/pkg/mcp/engine"
)

// The stdio server lists exactly what the engine lists for the same
// options: the transport adds nothing and drops nothing.
func TestStdioToolsListIsTheEngines(t *testing.T) {
	cat, err := catalog.Load()
	if err != nil {
		t.Fatal(err)
	}
	for _, opts := range []Options{{}, {Tools: "meta"}, {Tools: "all", ReadOnly: true, Products: []string{"baas"}}} {
		f := newFakeAPI(t)
		c, srv := startServer(t, f, opts, nil)
		var wire, want any
		if err := json.Unmarshal(c.request("tools/list", map[string]any{}), &wire); err != nil {
			t.Fatal(err)
		}
		eng, err := engine.New(cat, nil, srv.engineOptions())
		if err != nil {
			t.Fatal(err)
		}
		b, _ := json.Marshal(eng.ListTools())
		_ = json.Unmarshal(b, &want)
		got, _ := json.Marshal(wire)
		exp, _ := json.Marshal(want)
		if !bytes.Equal(got, exp) {
			t.Fatalf("options %+v: stdio tools/list (%d bytes) differs from the engine's (%d bytes)", opts, len(got), len(exp))
		}
	}
}
