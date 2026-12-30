package tasks

import (
	"context"
	"fmt"
	"net/http"
	"strings"
	"time"

	"github.com/ariaservice/arianet-cli/pkg/mcp/catalog"
	"github.com/ariaservice/arianet-cli/pkg/mcp/engine"
)

// serverReadyWait bounds how long create_server follows the provisioning.
var serverReadyWait = 90 * time.Second

func createServer(e *engine.Engine) *engine.Tool {
	scopes, ok := scopesOf(e, "api_createServer")
	if !ok || e.CatalogTool("api_getPlan") == nil {
		return nil
	}
	return &engine.Tool{
		Name:  "create_server",
		Title: "Order a server",
		Description: "Order an Arianet server (VPS) and follow it until it runs. Find the options first with call_api_read: api_listRegions (datacenters), " +
			"api_listPlansByDatacenter (plans and prices) and api_listOsByDatacenter (operating systems); api_listSshKeys for a key. " +
			"It costs money: the exact monthly price is shown to the user, who approves it in the Arianet panel. The root password is never " +
			"shown here (the user sees it in the panel); prefer an SSH key.",
		Schema: schema(map[string]any{
			"plan_id":       map[string]any{"type": "integer"},
			"datacenter_id": map[string]any{"type": "integer"},
			"os_id":         map[string]any{"type": "integer"},
			"hostname":      map[string]any{"type": "string", "maxLength": 255},
			"ssh_key_id":    map[string]any{"type": "integer", "description": "Log in with this saved SSH key instead of a password."},
			"project_id":    map[string]any{"type": "integer"},
		}, "plan_id", "datacenter_id", "os_id", "hostname"),
		Class:   catalog.ClassBillable,
		Product: "api",
		Scopes:  scopes,
		Run: func(ctx context.Context, args map[string]any) *engine.ToolResult {
			plan, dc, osID := id(args, "plan_id"), id(args, "datacenter_id"), id(args, "os_id")
			host := str(args, "hostname")
			if plan == "" || dc == "" || osID == "" || host == "" {
				return engine.ErrorResult("plan_id, datacenter_id, os_id and hostname are required (find them with api_listRegions, api_listPlansByDatacenter, api_listOsByDatacenter).")
			}
			pv, err := e.Invoke(ctx, "api_getPlan", map[string]any{"id": plan}, "")
			if err != nil {
				return failed(e, "create_server", err)
			}
			// amount is the approval wire's price, in Toman by backend
			// contract (the daily spend cap is stored in Toman); amountRial
			// is what the customer and the AI client read.
			amount, ok := engine.PanelPrice(pv)
			amountRial, _ := engine.PanelPriceRial(pv)
			if !ok {
				return engine.ErrorResult("The price of plan " + plan + " could not be read; the user can order it in the panel (" + PanelURL + ").")
			}
			p, _ := dig(pv, "data").(map[string]any)
			if p == nil {
				p, _ = pv.(map[string]any)
			}
			specs := planSpecs(p)
			body := map[string]any{"plan_id": mustInt(plan), "datacenter_id": mustInt(dc), "os_id": mustInt(osID), "hostname": host}
			auth := "a root password (shown only in the panel)"
			authFa := "رمز عبور root (فقط در پنل نمایش داده می‌شود)"
			if k := id(args, "ssh_key_id"); k != "" {
				body["auth_type"], body["ssh_key_id"] = "ssh", mustInt(k)
				auth, authFa = "SSH key "+k, "کلید SSH شمارهٔ "+k
			}
			if pr := id(args, "project_id"); pr != "" {
				body["project_id"] = mustInt(pr)
			}
			name := firstStr(p["display_name"], p["name"], "plan "+plan)
			// An hourly plan takes only its first hours from the wallet at
			// once; that, not the monthly price, is what the connection's
			// daily spend cap counts (arianet-infra-tasks#1663).
			charge, chargeRial := amount, amountRial
			price := rial(amountRial) + " a month (billed from the wallet while the server exists)"
			costFa := "هزینه: " + faRial(amountRial) + " در ماه، از کیف پول."
			if first, hours, ok := engine.FirstCharge(pv); ok {
				firstRial, _, _ := engine.FirstChargeRial(pv)
				charge, chargeRial = first, firstRial
				price = fmt.Sprintf("%s now (the first %d hour(s); this is what the daily spend cap counts), then about %s a month, billed hourly from the wallet while the server exists",
					rial(firstRial), hours, rial(amountRial))
				costFa = fmt.Sprintf("هنگام سفارش %s (%d ساعت اول) از کیف پول کسر می‌شود؛ بعد از آن ساعتی، حدود %s در ماه.", faRial(firstRial), hours, faRial(amountRial))
			}
			c := engine.Confirmation{
				Tool:  "create_server",
				Class: catalog.ClassBillable,
				Action: fmt.Sprintf("create_server: POST %s/api/v1/servers\nhostname: %s\nplan: %s (%s)\ndatacenter: %s\nos: %s\nlogin: %s",
					e.Caller().BaseURL(), host, name, specs, dc, osID, auth),
				Price:      price,
				Title:      "سفارش سرور «" + host + "»",
				Summary:    "یک سرور با طرح «" + name + "» (" + specs + ") در دیتاسنتر " + dc + " ساخته می‌شود؛ ورود با " + authFa + ". " + costFa,
				Amount:     &charge,
				AmountRial: &chargeRial,
			}
			ok, key, res := approve(ctx, e, c, args)
			if !ok {
				return res
			}
			created, err := e.Invoke(ctx, "api_createServer", map[string]any{"body": body}, key)
			if err != nil {
				return failed(e, "create_server", err)
			}
			created, _ = engine.Redact(created)
			sid := firstStr(digStr(created, "data.id"), digStr(created, "id"), digStr(created, "data.server.id"))
			out := map[string]any{"ordered": true, "server_id": sid, "price": rial(amountRial) + " a month", "panel_url": PanelURL + "/servers"}
			if sid == "" {
				out["answer"] = created
				return engine.JSONResult(out, "Ordered; follow it in the panel.")
			}
			srv, running := waitServer(ctx, e, sid)
			out["server"], out["running"] = srv, running
			note := "The server is running."
			if !running {
				note = "Still provisioning: check it later with call_api_read api_getServer {id: " + sid + "}."
			}
			if _, ok := body["ssh_key_id"]; !ok {
				note += " The root password is never shown to assistants: the user sees it in the panel."
			}
			return engine.JSONResult(out, note)
		},
	}
}

func mustInt(s string) int64 {
	var n int64
	fmt.Sscan(s, &n)
	return n
}

func planSpecs(p map[string]any) string {
	var parts []string
	for _, k := range []string{"cpu", "ram", "storage"} {
		if m, ok := p[k].(map[string]any); ok {
			parts = append(parts, fmt.Sprintf("%v %v", m["size"], m["unit"]))
		}
	}
	return strings.Join(parts, ", ")
}

// waitServer follows a new server until it is active (bounded), sending
// progress when the client listens.
func waitServer(ctx context.Context, e *engine.Engine, sid string) (any, bool) {
	ctx, cancel := context.WithTimeout(ctx, serverReadyWait)
	defer cancel()
	var last any
	for {
		v, err := e.Invoke(ctx, "api_getServer", map[string]any{"id": sid}, "")
		if err == nil {
			last, _ = engine.Redact(dig(v, "data"))
			if last == nil {
				last, _ = engine.Redact(v)
			}
			st := strings.ToLower(digStr(last, "status"))
			if st == "active" || st == "running" {
				return last, true
			}
			if st == "failed" || st == "error" || st == "terminated" {
				return last, false
			}
		}
		select {
		case <-ctx.Done():
			return last, false
		case <-time.After(pollEvery):
		}
	}
}

func serverPower(e *engine.Engine) *engine.Tool {
	scopes, ok := scopesOf(e, "api_restartServer")
	if !ok {
		return nil
	}
	return &engine.Tool{
		Name:  "server_power",
		Title: "Power a server on, off or reboot it",
		Description: "Power an Arianet server (VPS) on, off or reboot it. Off and reboot interrupt what runs on it (a powered-off server may " +
			"still be billed); every action needs the user's confirmation.",
		Schema: schema(map[string]any{
			"server_id": map[string]any{"type": "integer"},
			"action":    map[string]any{"type": "string", "enum": []string{"on", "off", "reboot"}},
		}, "server_id", "action"),
		Class:       catalog.ClassDestructive,
		Destructive: true,
		Product:     "api",
		Scopes:      scopes,
		Run: func(ctx context.Context, args map[string]any) *engine.ToolResult {
			sid := id(args, "server_id")
			act := str(args, "action")
			paths := map[string]string{"on": "power-on", "off": "power-off", "reboot": "restart"}
			fa := map[string]string{"on": "روشن کردن", "off": "خاموش کردن", "reboot": "راه‌اندازی دوباره"}
			if sid == "" || paths[act] == "" {
				return engine.ErrorResult("server_id and action (on, off or reboot) are required.")
			}
			name := sid
			if v, err := e.Invoke(ctx, "api_getServer", map[string]any{"id": sid}, ""); err == nil {
				name = firstStr(digStr(v, "data.hostname"), digStr(v, "data.name"), sid)
			} else {
				return failed(e, "server_power", err)
			}
			c := engine.Confirmation{
				Tool: "server_power", Class: catalog.ClassDestructive, Destructive: true,
				Action: fmt.Sprintf("server_power: POST %s/api/v1/servers/%s/%s (%s)", e.Caller().BaseURL(), sid, paths[act], name),
				Title:  fa[act] + " سرور «" + name + "»", Summary: fa[act] + " سرور «" + name + "» (شمارهٔ " + sid + ")؛ کارهای در حال اجرا روی آن قطع می‌شوند.",
			}
			if act == "on" {
				c.Class, c.Destructive = catalog.ClassWrite, false
			}
			ok, _, res := approve(ctx, e, c, args)
			if !ok {
				return res
			}
			v, err := e.Direct(ctx, "api", "", http.MethodPost, "/servers/"+sid+"/"+paths[act], nil, nil)
			if err != nil {
				return failed(e, "server_power", err)
			}
			v, _ = engine.Redact(v)
			return engine.JSONResult(map[string]any{"server_id": sid, "action": act, "result": v}, "Done; check the state with call_api_read api_getServerStatus {id: "+sid+"}.")
		},
	}
}
