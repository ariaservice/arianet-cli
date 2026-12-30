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

// PanelPriceRial is what people read; PanelPrice is the same price in
// whole Toman (rounded up), the unit of the approval wire by backend
// contract (the daily spend cap is stored in Toman).
func TestPanelPriceReadsRialAndToman(t *testing.T) {
	cases := []struct {
		in         string
		want, rial int64
		ok         bool
	}{
		{`{"data":{"prices":[{"code":"USD","monthly":"5"},{"code":"IRR","monthly":"4,500,001"}]}}`, 450001, 4500001, true},
		{`{"code":"pro","price_monthly":2500000,"currency":"IRR"}`, 250000, 2500000, true},
		{`{"code":"pro","price_monthly":250000,"currency":"IRT"}`, 250000, 2500000, true},
		{`{"code":"pro","price_monthly":250000,"currency":"TOMAN"}`, 250000, 2500000, true},
		{`{"code":"free","free":true}`, 0, 0, true},
		{`{"id":18,"name":"S1","hourly_price":20852,"monthly_price":15221960,"currency":"IRR"}`, 1522196, 15221960, true},
		{`{"id":18,"monthly_price":15.5,"currency":"USD"}`, 0, 0, false},
		{`{"price_monthly":10,"currency":"USD"}`, 0, 0, false},
	}
	for _, c := range cases {
		var v any
		_ = json.Unmarshal([]byte(c.in), &v)
		got, ok := engine.PanelPrice(v)
		if got != c.want || ok != c.ok {
			t.Errorf("%s: got %d %v", c.in, got, ok)
		}
		rial, ok := engine.PanelPriceRial(v)
		if rial != c.rial || ok != c.ok {
			t.Errorf("%s: rial %d %v", c.in, rial, ok)
		}
	}
}

func TestFormatRial(t *testing.T) {
	if got := engine.FormatRial(37651028); got != "37,651,028 rial" {
		t.Errorf("FormatRial: %q", got)
	}
	if got := engine.FormatRial(-4000000); got != "-4,000,000 rial" {
		t.Errorf("FormatRial negative: %q", got)
	}
	if got := engine.RialFa(60313); got != "60,313 ریال" {
		t.Errorf("RialFa: %q", got)
	}
}

func TestSplitCallAPIKeepsReadsAndWritesApart(t *testing.T) {
	e := newEngine(t, engine.Options{Tools: "meta", SplitCallAPI: true, ExplicitAnnotations: true, Confirm: "token"})
	read, write := e.Tool("call_api_read"), e.Tool("call_api_write")
	if read == nil || write == nil || e.Tool("call_api") != nil {
		t.Fatalf("tools %v", e.ToolNames())
	}
	if a := e.Annotations(read); a["readOnlyHint"] != true || a["destructiveHint"] != false {
		t.Errorf("call_api_read %v", a)
	}
	if a := e.Annotations(write); a["readOnlyHint"] != false || a["destructiveHint"] != true {
		t.Errorf("call_api_write %v", a)
	}
	res, _ := e.CallTool(context.Background(), json.RawMessage(`{"name":"call_api_read","arguments":{"tool":"baas_deleteProject","arguments":{"id":"1"}}}`))
	if !res.IsError {
		t.Error("call_api_read ran a delete")
	}
	res, _ = e.CallTool(context.Background(), json.RawMessage(`{"name":"call_api_write","arguments":{"tool":"baas_listProjects"}}`))
	if !res.IsError {
		t.Error("call_api_write ran a read")
	}
	res, _ = e.CallTool(context.Background(), json.RawMessage(`{"name":"call_api_read","arguments":{"tool":"baas_listProjects"}}`))
	if res.IsError {
		t.Errorf("read refused: %v", res.Content)
	}

	ro := newEngine(t, engine.Options{Tools: "meta", SplitCallAPI: true, ReadOnly: true})
	if ro.Tool("call_api_write") != nil {
		t.Error("a read-only engine serves call_api_write")
	}
}

func TestFirstChargeIsHourlyPriceTimesMinimumHours(t *testing.T) {
	cases := []struct {
		in                string
		charge, rial, hrs int64
		ok                bool
	}{
		{`{"data":{"cycle":"hourly","minimum_usage_hours":1,"prices":[{"code":"USD","hourly":"0.0136"},{"code":"IRR","hourly":"60,313","monthly":"37,651,028"}]}}`, 6032, 60313, 1, true},
		{`{"cycle":"hourly","minimum_usage_hours":48,"prices":[{"code":"IRR","hourly":"60,313"}]}`, 289503, 2895024, 48, true},
		{`{"cycle":"Hourly","minimum_usage_hours":"2","prices":[{"code":"irr","hourly":100}]}`, 20, 200, 2, true},
		{`{"cycle":"hourly","prices":[{"code":"IRR","hourly":"60,313"}]}`, 0, 0, 0, false},
		{`{"cycle":"hourly","minimum_usage_hours":0,"prices":[{"code":"IRR","hourly":"60,313"}]}`, 0, 0, 0, false},
		{`{"cycle":"hourly","minimum_usage_hours":1,"prices":[{"code":"IRR","hourly":""}]}`, 0, 0, 0, false},
		{`{"cycle":"hourly","minimum_usage_hours":1,"prices":[{"code":"USD","hourly":"1"}]}`, 0, 0, 0, false},
		{`{"cycle":"monthly","minimum_usage_hours":1,"prices":[{"code":"IRR","hourly":"60,313"}]}`, 0, 0, 0, false},
		{`{"id":18,"hourly_price":20852,"monthly_price":15221960,"currency":"IRR"}`, 0, 0, 0, false},
	}
	for _, c := range cases {
		var v any
		_ = json.Unmarshal([]byte(c.in), &v)
		charge, hrs, ok := engine.FirstCharge(v)
		if charge != c.charge || hrs != c.hrs || ok != c.ok {
			t.Errorf("%s: got %d %d %v", c.in, charge, hrs, ok)
		}
		rial, rhrs, rok := engine.FirstChargeRial(v)
		if rial != c.rial || rhrs != c.hrs || rok != c.ok {
			t.Errorf("%s: rial %d %d %v", c.in, rial, rhrs, rok)
		}
	}
}

// A vps-service plan lists a price per billing mode; the order's mode
// picks it (arianet-infra-tasks#1690).
func TestBillingViewPricesAVpsPlanByBillingMode(t *testing.T) {
	plan := `{"id":8,"name":"VPS 1GB","ram_mb":1024,"disk_gb":20,"billing":[` +
		`{"minimum_hours":48,"mode":"hourly","price":{"amount":"11800","currency":"IRR","unit":"hour"}},` +
		`{"minimum_hours":48,"mode":"monthly","price":{"amount":"8500000","currency":"IRR","unit":"month"}}]}`
	var v any
	_ = json.Unmarshal([]byte(plan), &v)

	monthly := engine.BillingView(v, "monthly")
	if n, ok := engine.PanelPrice(monthly); !ok || n != 850000 {
		t.Fatalf("monthly price: %d %v", n, ok)
	}
	if _, _, ok := engine.FirstCharge(monthly); ok {
		t.Fatal("a monthly order has no hourly first charge")
	}

	hourly := engine.BillingView(v, "hourly")
	if n, ok := engine.PanelPrice(hourly); !ok || n != 850000 {
		t.Fatalf("hourly order, monthly price: %d %v", n, ok)
	}
	charge, hours, ok := engine.FirstCharge(hourly)
	if !ok || hours != 48 || charge != 56640 {
		t.Fatalf("hourly first charge: %d %d %v", charge, hours, ok)
	}

	if got := engine.BillingView(v, "yearly"); got == nil {
		t.Fatal("unknown mode must return the value")
	} else if _, ok := engine.PanelPrice(got); ok {
		t.Fatal("a mode the plan does not sell must stay unpriced")
	}

	var usd any
	_ = json.Unmarshal([]byte(`{"billing":[{"mode":"monthly","price":{"amount":"5","currency":"USD"}}]}`), &usd)
	if _, ok := engine.PanelPrice(engine.BillingView(usd, "monthly")); ok {
		t.Fatal("a price not in rials must stay unpriced")
	}

	var cloud any
	_ = json.Unmarshal([]byte(`{"id":18,"monthly_price":15221960,"currency":"IRR"}`), &cloud)
	if n, ok := engine.PanelPrice(engine.BillingView(cloud, "hourly")); !ok || n != 1522196 {
		t.Fatalf("a plan without billing is unchanged: %d %v", n, ok)
	}
}
