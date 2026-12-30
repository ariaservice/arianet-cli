package tasks

import (
	"encoding/json"
	"strings"
	"testing"
	"time"
)

const usageAnswer = `{"success":true,"data":{
 "period":{"from":"2026-10-31T20:30:00+00:00","to":"2026-11-30T20:29:59+00:00","timezone":"Asia/Tehran","days":30},
 "currency":{"id":1,"code":"IRR"},"group_by":"service",
 "totals":{"charges":8450000,"credits":20000,"net":8430000,"average_per_day":281000,"by_class":{"hourly":7200000,"one_off":950000,"traffic":300000}},
 "wallet":{"balance":1200000,"top_ups":{"amount":10000000,"count":2},"credits":{"amount":0,"count":0},"refunds_to_bank":{"amount":0,"count":0},"other_debits":{"amount":0,"count":0},"invoice_payments":{"count":1}},
 "runway":{"balance":1200000,"daily_burn":240000,"days_left":5},
 "groups":[
  {"service_id":501,"name":"web-1","kind":"vps_server","kind_label":"VPS","status":"active","is_deleted":false,"total":5300000,"credits":0,
   "by_class":{"hourly":5000000,"one_off":0,"traffic":300000},"hours":720,"traffic_gb":100,
   "charges":[{"charge_type":"hourly_usage","label":"hourly","class":"hourly","quantity":720,"unit":"hours","unit_cost":6944.44,"total":5000000,"first_at":"2026-11-01T00:30:00+00:00","last_at":"2026-11-30T19:30:00+00:00"},
              {"charge_type":"traffic_overage","label":"traffic","class":"traffic","quantity":100,"unit":"GB","unit_cost":3000,"total":300000}]},
  {"service_id":502,"name":"old-db","kind":"vps_server","kind_label":"VPS","status":"active","is_deleted":false,"total":2200000,"credits":0,
   "by_class":{"hourly":2200000,"one_off":0,"traffic":0},"hours":720,
   "charges":[{"charge_type":"hourly_usage","label":"hourly","class":"hourly","quantity":720,"unit":"hours","unit_cost":3055.56,"total":2200000}]},
  {"service_id":503,"name":"cache","kind":"vps_server","kind_label":"VPS","status":"suspended","is_deleted":false,"total":950000,"credits":0,
   "by_class":{"hourly":0,"one_off":950000,"traffic":0},"hours":0,
   "charges":[{"charge_type":"term_renewal","label":"renewal","class":"one_off","quantity":1,"unit":"times","unit_cost":950000,"total":950000}]}
 ],"groups_total":3,"truncated":false}}`

func TestBillingSummaryShowsRialRunwayTopServicesAndHints(t *testing.T) {
	e, api, _ := setup(t)
	api.on("GET /api/v1/billing/usage", 200, usageAnswer)
	api.on("GET /api/v1/servers", 200, `{"success":true,"data":[{"id":501,"instance_status":"running"},{"id":502,"instance_status":"stopped"}]}`)
	api.on("GET /hosting/v1/accounts", 403, `{"code":"INSUFFICIENT_SCOPE","error":"scope"}`)

	r := call(t, e, "billing_summary", map[string]any{"period": "this_month"})
	if r.IsError {
		t.Fatalf("error: %s", text(r))
	}
	out := structured(t, r)
	if out["balance_rial"] != float64(1200000) {
		t.Fatalf("balance in rial: %v", out["balance_rial"])
	}
	if strings.Contains(text(r), "toman") || strings.Contains(text(r), "Toman") {
		t.Fatalf("an answer an AI client reads must be in rial only: %s", text(r))
	}
	spend := out["spend"].(map[string]any)
	if spend["net_rial"] != float64(8430000) || spend["traffic_rial"] != float64(300000) {
		t.Fatalf("spend: %v", spend)
	}
	burn := out["burn_rate"].(map[string]any)
	if burn["daily_burn_rial"] != float64(240000) || burn["days_left"] != float64(5) || burn["runs_out_around_jalali"] == nil {
		t.Fatalf("burn: %v", burn)
	}
	top := out["top_services"].([]any)
	if len(top) != 3 || top[0].(map[string]any)["name"] != "web-1" || top[0].(map[string]any)["share_percent"] != 62.9 {
		t.Fatalf("top services: %v", top)
	}
	hints := strings.Join(toStrings(out["savings_hints"]), "\n")
	if !strings.Contains(hints, "old-db (service 502) is powered off but still billed") || !strings.Contains(hints, "web-1 paid 300,000 rial for traffic overage") {
		t.Fatalf("hints: %s", hints)
	}
	if strings.Contains(hints, "cache") {
		t.Fatalf("a suspended service with no hourly charge is no hint: %s", hints)
	}
	if nr := toStrings(out["not_readable_with_this_connection"]); len(nr) != 1 || nr[0] != "hosting renewals" {
		t.Fatalf("not readable: %v", nr)
	}
	// The period is the Solar Hijri month so far.
	if !strings.Contains(api.lastQuery("GET /api/v1/billing/usage"), "group_by=service") {
		t.Fatalf("usage query: %s", api.lastQuery("GET /api/v1/billing/usage"))
	}
}

func TestExplainChargesExplainsEveryChargeWithItsArithmetic(t *testing.T) {
	e, api, _ := setup(t)
	api.on("GET /api/v1/billing/usage", 200, usageAnswer)

	r := call(t, e, "explain_charges", map[string]any{"service": "web"})
	if r.IsError {
		t.Fatalf("error: %s", text(r))
	}
	out := structured(t, r)
	services := out["services"].([]any)
	if len(services) != 1 {
		t.Fatalf("name filter: %v", services)
	}
	charges := services[0].(map[string]any)["charges"].([]any)
	first := charges[0].(map[string]any)["explanation"].(string)
	if first != "720 hours × 6,944 rial per hour = 5,000,000 rial" {
		t.Fatalf("hourly explanation: %q", first)
	}
	if got := charges[1].(map[string]any)["explanation"].(string); got != "100 GB of traffic above the plan's allowance × 3,000 rial per GB = 300,000 rial" {
		t.Fatalf("traffic explanation: %q", got)
	}

	r = call(t, e, "explain_charges", map[string]any{"service": "502", "by_day": true})
	if !strings.Contains(api.lastQuery("GET /api/v1/billing/usage"), "service_id=502") {
		t.Fatalf("a numeric service is sent as service_id: %s", api.lastQuery("GET /api/v1/billing/usage"))
	}
	if r.IsError {
		t.Fatalf("error: %s", text(r))
	}
}

func TestExplainInvoiceLatestMapsLinesToServices(t *testing.T) {
	e, api, _ := setup(t)
	api.on("GET /api/v1/invoices", 200, `{"success":true,"data":[{"number":"INV-18-7-1790195404"}]}`)
	api.on("GET /api/v1/billing/invoices/INV-18-7-1790195404", 200, `{"success":true,"data":{"number":"INV-18-7-1790195404","status":"issued","payment_status":"paid",
	 "total":330000,"lines_total":330000,"matches_invoice_total":true,"period":{"title":"Mehr 1405"},
	 "groups":[{"kind":"vps_server","kind_label":"VPS","total":330000,"lines":[
	  {"service_id":501,"name":"web-1","charge_label":"hourly","class":"hourly","quantity":300,"unit":"hours","unit_cost":1000,"total":300000},
	  {"service_id":501,"name":"web-1","charge_label":"IP change","class":"one_off","quantity":1,"unit":"times","unit_cost":30000,"total":30000}]}]}}`)

	r := call(t, e, "explain_invoice", map[string]any{"invoice": "latest"})
	if r.IsError {
		t.Fatalf("error: %s", text(r))
	}
	out := structured(t, r)
	if out["invoice"] != "INV-18-7-1790195404" || out["total_rial"] != float64(330000) {
		t.Fatalf("invoice: %v", out)
	}
	line := out["groups"].([]any)[0].(map[string]any)["lines"].([]any)[1].(map[string]any)
	if line["for"] != "web-1" || line["explanation"] != "1 times × 30,000 rial = 30,000 rial" {
		t.Fatalf("line: %v", line)
	}
}

func TestListTransactionsSignsWithdrawalsAndExplainsInvoicePayments(t *testing.T) {
	e, api, _ := setup(t)
	api.on("GET /api/v1/billing/transactions", 200, `{"success":true,"data":{"items":[
	 {"id":2,"mode":"withdraw","amount":4000000,"currency":"IRR","title":"invoice payment","reason":null,"moves_money":false,"invoice_number":"1000123","created_at":"2026-11-29T10:00:00+03:30"},
	 {"id":1,"mode":"deposit","amount":5000000,"currency":"IRR","title":"top-up","reason":"top_up","moves_money":true,"created_at":"2026-11-27T09:55:17+03:30"}],
	 "pagination":{"total":2}}}`)

	r := call(t, e, "list_transactions", map[string]any{"from": "2026-11-01", "to": "2026-11-30", "type": "withdraw"})
	if r.IsError {
		t.Fatalf("error: %s", text(r))
	}
	q := api.lastQuery("GET /api/v1/billing/transactions")
	if !strings.Contains(q, "type=withdraw") || !strings.Contains(q, "from=2026-11-01T00%3A00%3A00%2B03%3A30") {
		t.Fatalf("query: %s", q)
	}
	items := structured(t, r)["transactions"].([]any)
	if items[0].(map[string]any)["amount_rial"] != float64(-4000000) || items[0].(map[string]any)["moves_money"] != false {
		t.Fatalf("withdrawal: %v", items[0])
	}
	if items[1].(map[string]any)["date_jalali"] != "۱۴۰۵/۰۹/۰۶" {
		t.Fatalf("jalali date: %v", items[1])
	}

	if r := call(t, e, "list_transactions", map[string]any{"from": "2026-11-30", "to": "2026-11-01"}); !r.IsError {
		t.Fatal("a reversed period must be refused")
	}
}

func TestBillingToolsAreReadOnly(t *testing.T) {
	e, _, _ := setup(t)
	raw, _ := json.Marshal(e.ListTools())
	var l struct {
		Tools []struct {
			Name        string         `json:"name"`
			Annotations map[string]any `json:"annotations"`
		} `json:"tools"`
	}
	_ = json.Unmarshal(raw, &l)
	want := map[string]bool{"billing_summary": true, "explain_charges": true, "explain_invoice": true, "list_transactions": true}
	for _, tl := range l.Tools {
		if !want[tl.Name] {
			continue
		}
		delete(want, tl.Name)
		a := tl.Annotations
		if a["readOnlyHint"] != true || a["destructiveHint"] != false || a["idempotentHint"] != true || a["openWorldHint"] != false {
			t.Errorf("%s annotations: %v", tl.Name, a)
		}
	}
	if len(want) != 0 {
		t.Fatalf("not listed: %v", want)
	}
}

func TestPeriodsFollowTheSolarHijriMonth(t *testing.T) {
	now := time.Date(2026, 11, 30, 12, 0, 0, 0, Tehran) // 9 Azar 1405
	p, err := resolvePeriod(map[string]any{"period": "this_month"}, now)
	if err != nil || p.from.Format("2006-01-02") != "2026-11-22" || !strings.HasPrefix(p.label, "آذر ۱۴۰۵") {
		t.Fatalf("this_month: %v %v", p, err)
	}
	p, _ = resolvePeriod(map[string]any{"period": "last_month"}, now)
	if p.from.Format("2006-01-02") != "2026-10-23" || p.to.Format("2006-01-02 15:04:05") != "2026-11-21 23:59:59" {
		t.Fatalf("last_month: %v", p)
	}
	if jalaliDate(time.Date(2025, 3, 21, 1, 0, 0, 0, Tehran)) != "۱۴۰۴/۰۱/۰۱" {
		t.Fatalf("nowruz: %s", jalaliDate(time.Date(2025, 3, 21, 1, 0, 0, 0, Tehran)))
	}
	if _, err := resolvePeriod(map[string]any{"from": "2024-01-01", "to": "2026-01-01"}, now); err == nil {
		t.Fatal("more than 366 days must be refused")
	}
}

func toStrings(v any) []string {
	var out []string
	for _, x := range v.([]any) {
		out = append(out, x.(string))
	}
	return out
}
