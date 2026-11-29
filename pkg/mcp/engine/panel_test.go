package engine_test

import (
	"context"
	"encoding/json"
	"testing"

	"github.com/ariaservice/arianet-cli/pkg/mcp/engine"
)

func TestResourcesAndPromptsAreServed(t *testing.T) {
	e := newEngine(t, engine.Options{
		Resources: []engine.Resource{{URI: "arianet://guides/build-on-arianet", Name: "build-on-arianet", Text: "# guide"}},
		Prompts:   []engine.Prompt{{Name: "build-on-arianet", Description: "d", Text: "# guide"}},
	})
	init := e.Initialize("2025-11-25")
	caps, _ := init["capabilities"].(map[string]any)
	if caps["resources"] == nil || caps["prompts"] == nil {
		t.Fatalf("capabilities %v", caps)
	}
	res, rerr := e.Handle(context.Background(), "resources/read", json.RawMessage(`{"uri":"arianet://guides/build-on-arianet"}`))
	if rerr != nil {
		t.Fatal(rerr.Message)
	}
	b, _ := json.Marshal(res)
	if string(b) != `{"contents":[{"mimeType":"text/markdown","text":"# guide","uri":"arianet://guides/build-on-arianet"}]}` {
		t.Fatalf("read %s", b)
	}
	if _, rerr := e.Handle(context.Background(), "resources/read", json.RawMessage(`{"uri":"nope"}`)); rerr == nil || rerr.Code != -32002 {
		t.Fatalf("unknown resource: %v", rerr)
	}
	p, rerr := e.Handle(context.Background(), "prompts/get", json.RawMessage(`{"name":"build-on-arianet"}`))
	if rerr != nil {
		t.Fatal(rerr.Message)
	}
	b, _ = json.Marshal(p)
	if string(b) != `{"description":"d","messages":[{"content":{"text":"# guide","type":"text"},"role":"user"}]}` {
		t.Fatalf("prompt %s", b)
	}
}

func TestPanelPriceReadsRialAndToman(t *testing.T) {
	cases := []struct {
		in   string
		want int64
		ok   bool
	}{
		{`{"data":{"prices":[{"code":"USD","monthly":"5"},{"code":"IRR","monthly":"4,500,001"}]}}`, 450001, true},
		{`{"code":"pro","price_monthly":2500000,"currency":"IRR"}`, 250000, true},
		{`{"code":"free","free":true}`, 0, true},
		{`{"price_monthly":10,"currency":"USD"}`, 0, false},
	}
	for _, c := range cases {
		var v any
		_ = json.Unmarshal([]byte(c.in), &v)
		got, ok := engine.PanelPrice(v)
		if got != c.want || ok != c.ok {
			t.Errorf("%s: got %d %v", c.in, got, ok)
		}
	}
}
