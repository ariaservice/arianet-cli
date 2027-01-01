package commands

import (
	"archive/tar"
	"bytes"
	"compress/gzip"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/ariaservice/arianet-cli/internal/api"
)

// App Platform (arianet-infra-tasks#5797): every paas command against a fake
// BaaS API, recorded as "METHOD /path?query body".

const paasSvcJSON = `{"id":3,"name":"web","kind":"web","status":"running","image":null,"build":{"builder":"auto"},"cpu_millis":500,
	"memory_mb":512,"instances_min":0,"instances_max":2,"always_on":false,"volume_gb":0,"volume_mount":null,"live_release_id":41}`

const paasEstimateJSON = `{"lines":[{"service":"web","resource":"cpu","sku":"apps.cpu_hour","quantity":1,"unit":"vcpu_hour","hourly":4500,"monthly":3285000},
	{"service":"web","resource":"memory","sku":"apps.memory_gb_hour","quantity":1,"unit":"gb_hour","hourly":2200,"monthly":1606000}],
	"priced":true,"currency":"IRR","min_hourly":0,"max_hourly":6700,"min_monthly":0,"max_monthly":4891000,"hours_per_month":730}`

type paasFake struct {
	mu        sync.Mutex
	got       []string
	exists    bool              // GET /apps/shop answers the app (else 404 until created)
	services  string            // the app's services JSON
	archive   map[string]string // the last upload: name -> "mode size"
	buildPoll int               // GET /builds/{id} answers building this many times first
	logs      []string          // GET /apps/shop/logs answers in turn (the last repeats)
	// stream serves GET .../stream and .../logs/stream when set (an
	// older server without it answers them as a plain JSON read).
	stream func(w http.ResponseWriter, r *http.Request)
}

func (f *paasFake) take() []string {
	f.mu.Lock()
	defer f.mu.Unlock()
	got := f.got
	f.got = nil
	return got
}

func newPaaSFake(t *testing.T) *paasFake {
	f := &paasFake{exists: true, services: "[" + paasSvcJSON + "]"}
	oldPoll, oldLog := paasPoll, paasLogPoll
	paasPoll, paasLogPoll = time.Millisecond, time.Millisecond
	t.Cleanup(func() { paasPoll, paasLogPoll = oldPoll, oldLog })
	productTestServer(t, "table", api.PaaSPrefix, func(w http.ResponseWriter, r *http.Request) {
		path := strings.TrimPrefix(r.URL.Path, api.PaaSPrefix)
		raw, _ := io.ReadAll(r.Body)
		line := r.Method + " " + path
		if r.URL.RawQuery != "" {
			line += "?" + r.URL.RawQuery
		}
		ct := r.Header.Get("Content-Type")
		switch {
		case len(raw) > 0 && strings.HasPrefix(ct, "application/json"):
			var body any
			dec := json.NewDecoder(bytes.NewReader(raw))
			dec.UseNumber()
			if err := dec.Decode(&body); err != nil {
				t.Errorf("%s: body %q: %v", line, raw, err)
			}
			line += " " + fmt.Sprint(body)
		case ct == "application/gzip":
			line += " gzip"
			f.archive = readTarGz(t, raw)
		case len(raw) > 0:
			line += " " + ct + " " + strings.SplitN(string(raw), "\n", 2)[0]
		}
		f.mu.Lock()
		f.got = append(f.got, line)
		f.mu.Unlock()
		answer := func(status int, body string) {
			w.WriteHeader(status)
			_, _ = io.WriteString(w, body)
		}
		app := func() string {
			return `{"id":1,"name":"shop","region":"iran-1","status":"active","url":"https://shop.paas.arianet.app","hostname":"shop.paas.arianet.app","services":` + f.services + `}`
		}
		if f.stream != nil && strings.HasSuffix(path, "/stream") {
			f.stream(w, r)
			return
		}
		switch {
		case r.Method == http.MethodGet && path == "/apps/shop":
			if !f.exists {
				answer(404, `{"error":"No such app.","code":"not_found"}`)
				return
			}
			answer(200, `{"data":`+app()+`}`)
		case r.Method == http.MethodPost && path == "/apps":
			f.exists = true
			f.services = "[]"
			answer(201, `{"data":`+app()+`}`)
		case r.Method == http.MethodPost && path == "/apps/shop/services":
			f.services = "[" + paasSvcJSON + "]"
			answer(201, `{"data":`+paasSvcJSON+`}`)
		case strings.HasSuffix(path, "/upload"):
			answer(202, `{"data":{"id":17,"service_id":3,"status":"queued","source":"upload"}}`)
		case path == "/apps/shop/builds/17/log":
			answer(200, `{"data":{"build_id":17,"status":"building","log":"step 1\nstep 2\n"}}`)
		case path == "/apps/shop/builds/17":
			st := "succeeded"
			if f.buildPoll > 0 {
				f.buildPoll--
				st = "building"
			}
			answer(200, `{"data":{"id":17,"service_id":3,"status":"`+st+`","source":"upload"}}`)
		case strings.HasSuffix(path, "/project/plan") || strings.HasSuffix(path, "/project"):
			answer(200, `{"data":{"services":[`+strings.TrimSuffix(paasSvcJSON, "}")+`,"action":"created","env":[],"build_id":null,"next":"source"},
				{"id":4,"name":"cache","kind":"worker","status":"created","build":{"builder":"auto"},"cpu_millis":250,"memory_mb":256,"instances_min":1,
				"instances_max":1,"volume_gb":0,"action":"created","env":[],"build_id":21,"next":null}],"warnings":["depends_on is ignored"],"estimate":`+paasEstimateJSON+`}}`)
		case path == "/app-templates/wordpress" || path == "/app-templates/wordpress/estimate":
			answer(200, `{"data":{"slug":"wordpress","name":"WordPress","category":"cms","summary":"WordPress with MariaDB",
				"services":[`+strings.TrimSuffix(paasSvcJSON, "}")+`,"env":["DB_HOST"],"from_source":false}],"estimate":`+paasEstimateJSON+`,"warnings":[]}}`)
		case path == "/apps/from-template":
			f.exists = true
			answer(201, `{"data":{"id":1,"name":"shop","region":"iran-1","status":"active","url":"https://shop.paas.arianet.app",
				"services":[`+strings.TrimSuffix(paasSvcJSON, "}")+`,"action":"created","env":["DB_HOST"],"build_id":22,"next":null}],"warnings":[],"estimate":`+paasEstimateJSON+`}}`)
		case path == "/apps/analyze" || path == "/apps/shop/services/web/requirements":
			answer(200, `{"data":`+paasRequirementsJSON+`}`)
		case path == "/apps/estimate":
			answer(200, `{"data":`+paasEstimateJSON+`}`)
		case strings.HasSuffix(path, "/costs"):
			answer(200, `{"data":{"currency":"IRR","priced":true,"current_hour":6700,"today":80400,"month_to_date":1876000,"forecast_month":4891000,
				"from":"2026-12-01T00:00:00Z","to":"2026-12-29T12:00:00Z","lines":[{"app":"shop","service":"web","resource":"cpu","sku":"apps.cpu_hour",
				"count":280000,"count_unit":"mvcpu_hour","quantity":280,"unit":"vcpu_hour","unit_price":4500,"amount":1260000}]}}`)
		case r.Method == http.MethodGet && path == "/apps/shop/env":
			answer(200, `{"data":[{"name":"API_KEY","sha256":"aa11","secret":true,"updated_at":"2026-12-30T10:00:00Z"},
				{"name":"MODE","sha256":"bb22","secret":false,"scope":"both","value":"production","updated_at":"2026-12-30T10:00:00Z"},
				{"name":"OLD","sha256":"cc33","updated_at":"2026-12-01T10:00:00Z"}]}`)
		case path == "/apps/shop/services/web/env/resolved":
			answer(200, `{"data":[{"name":"DB_URL","source":"service","scope":"run","secret":false,"value":"postgres://db:5432",
				"refs":[{"service":"db","name":"HOST"}]},{"name":"API_KEY","source":"group:shared","scope":"both","secret":true,"refs":[]}]}`)
		case r.Method == http.MethodGet && path == "/app-env-groups/shared":
			answer(200, `{"data":{"id":5,"name":"shared","apps":["shop","blog"],"vars":[{"name":"SENTRY_DSN","sha256":"dd44","secret":true,
				"scope":"run","updated_at":"2026-12-30T10:00:00Z"},{"name":"LOG_LEVEL","sha256":"ee55","secret":false,"value":"info","scope":"build",
				"updated_at":"2026-12-30T10:00:00Z"}],"created_at":"2026-12-30T10:00:00Z","updated_at":"2026-12-30T10:00:00Z"}}`)
		case r.Method == http.MethodGet && path == "/app-env-groups":
			answer(200, `{"data":[{"id":5,"name":"shared","apps":["shop"],"vars":[{"name":"A","secret":true}],"updated_at":"2026-12-30T10:00:00Z"}]}`)
		case r.Method == http.MethodGet && path == "/app-registries":
			answer(200, `{"data":[{"id":2,"name":"ghcr","host":"ghcr.io","username":"acme","token_hint":"x9z1","used_by":["shop/api"],
				"updated_at":"2026-12-30T10:00:00Z"}]}`)
		case r.Method == http.MethodPut && strings.HasPrefix(path, "/app-registries/"):
			answer(200, `{"data":{"id":2,"name":"ghcr","host":"ghcr.io","username":"acme","token_hint":"x9z1","used_by":[]}}`)
		case r.Method == http.MethodGet && path == "/apps/shop/log-drains":
			answer(200, `{"data":[{"id":1,"name":"dd","kind":"http","url":"https://intake.example.com","headers":["DD-API-KEY"],
				"services":["web"],"enabled":false,"sent_lines":1234,"last_ok_at":"2026-12-30T10:00:00Z","last_error":"502 from destination"}]}`)
		case path == "/apps/shop/log-retention":
			days := "7"
			if r.Method == http.MethodPut {
				days = "90"
			}
			answer(200, `{"data":{"days":`+days+`,"plan_days":7,"extended":`+strconv.FormatBool(days != "7")+`,"since":null,"choices":[7,30,90],"available":true,`+
				`"price_per_gb_hour":166,"price_per_gb_month":121180,"currency":"IRR","stored_bytes":0,"billed_bytes":3221225472,"monthly_cost":363540}}`)
		case r.Method == http.MethodPost && strings.HasSuffix(path, "/log-drains/dd/test"):
			answer(200, `{"data":{"delivered":true}}`)
		case path == "/apps/shop/logs/download":
			w.Header().Set("Content-Type", "text/plain; charset=utf-8")
			answer(200, "2026-12-30T10:00:00Z web line one\n2026-12-30T10:00:01Z web line two\n")
		case path == "/apps/shop/logs":
			f.mu.Lock()
			body := `{"data":[]}`
			if len(f.logs) > 0 {
				body = f.logs[0]
				if len(f.logs) > 1 {
					f.logs = f.logs[1:]
				}
			}
			f.mu.Unlock()
			answer(200, body)
		case path == "/apps/quotas" || path == "/apps/shop/quota":
			app := `{"id":1,"name":"shop","quota":{"services":8,"cpu_millis":2000,"memory_mb":4096,"volume_gb":20,"custom":true},"usage":{"services":2,"cpu_millis":750,"memory_mb":1024,"volume_gb":6}}`
			list := `"apps":[` + app + `]`
			if path == "/apps/shop/quota" {
				list = `"app":` + app
			}
			answer(200, `{"data":{"account":{"limits":{"max_apps":3,"max_services_per_app":8,"max_service_cpu_millis":2000,"max_service_memory_mb":4096,
				"max_instances":3,"max_service_volume_gb":20,"total_cpu_millis":4000,"total_memory_mb":8192,"total_volume_gb":50,"app_cpu_millis":4000,
				"app_memory_mb":8192,"app_volume_gb":50},"usage":{"apps":1,"services":2,"cpu_millis":750,"memory_mb":1024,"volume_gb":6}},`+list+`,
				"region":{"cpu_millis":6500,"memory_mb":20480,"volume_gb":150,"instance_cpu_millis":7900,"instance_memory_mb":15872}}}`)
		case path == "/apps/access":
			answer(200, `{"data":{"available":true,"region":true,"domain":"paas.arianet.app","limits":{"max_apps":5,"max_services":20},"usage":{"apps":1,"services":2}}}`)
		case path == "/apps/shop/metrics":
			answer(200, `{"data":{"live":[{"instance":"web-abc","service":"web","cpu_millis":120,"memory_mb":180}],
				"series":[{"hour":"2026-12-30T10:00:00Z","service":"web","requests":100,"errors":2,"latency_ms_avg":40,"egress_bytes":2048,"cpu_millis_avg":100,"memory_mb_avg":170,"instances_avg":1}]}}`)
		case strings.HasSuffix(path, "/instances"):
			answer(200, `{"data":{"service":"web","status":"running","desired":1,"ready":1,"reason":null,"message":null,
				"instances":[{"name":"web-abc","ready":true,"restarts":0,"started_at":"2026-12-30T10:00:00Z","reason":null}]}}`)
		case path == "/apps/shop/services/web/logs":
			answer(200, `{"data":[{"instance":"web-abc","log":"listening on 8080\n"}]}`)
		case r.Method == http.MethodGet && path == "/apps/shop/services/web":
			answer(200, `{"data":`+paasSvcJSON+`}`)
		case path == "/app-addons":
			answer(200, `{"data":[{"key":"redis","name":{"fa":"ردیس","en":"Redis"},"summary":{"fa":"","en":"Cache"},"role":"cache",
				"from_service":false,"sizes":[{"key":"small","cpu_millis":250,"memory_mb":256,"monthly":900000,"fits":true},
				{"key":"large","cpu_millis":1000,"memory_mb":1024,"monthly":3600000,"fits":true}]}]}`)
		case strings.HasSuffix(path, "/components/plan") || strings.HasSuffix(path, "/components") || strings.HasSuffix(path, "/wire"):
			answer(200, `{"data":{"service":`+strings.TrimSuffix(paasSvcJSON, "}")+`,"next":null},
				"wire":[{"service":"web","vars":[{"name":"REDIS_URL","value":null,"secret":true,"replaces":false}],"redeployed":true,"pending":false}],
				"estimate":`+paasEstimateJSON+`,"warnings":[]}}`)
		case strings.HasSuffix(path, "/dns/check") || strings.HasSuffix(path, "/dns/auto"):
			answer(200, `{"data":{"hostname":"www.example.com","state":"pending","error":null,"records":[],
				"dns_auto":{"enabled":true,"available":true,"configured":false,"state":"available","provider":"arianet","provider_label":"Arianet DNS",
				"zone":"example.com","message":null,"conflicts":[],"records":[{"type":"CNAME","name":"www.example.com","value":"shop.paas.arianet.app"}]}}}`)
		case strings.HasSuffix(path, "/starter"):
			answer(202, `{"data":{"id":23,"service_id":3,"status":"queued","source":"starter"}}`)
		case r.Method == http.MethodGet && path == "/apps/shop/previews":
			answer(200, `{"data":[{"id":9,"name":"shop-pr-12","region":"iran-1","status":"active","url":"https://shop-pr-12.paas.arianet.app",
				"previews":{"enabled":false,"expire_days":7},"preview":{"parent_id":1,"pr":12,"branch":"feature/cart","commit":"0123456789abcdef",
				"title":"New cart","author":"octo","commented":true,"updated_at":"2026-12-31T08:00:00Z"},"services":[]}],"settings":{"enabled":true,"expire_days":5}}`)
		case r.Method == http.MethodPut && path == "/apps/shop/previews":
			answer(200, `{"data":{"id":1,"name":"shop","previews":{"enabled":true,"expire_days":3},"preview":null}}`)
		case r.Method == http.MethodGet && path == "/apps/shop/builds":
			answer(200, `{"data":[{"id":31,"service_id":3,"status":"skipped","source":"git","error_code":"paths_unchanged","created_at":"2026-12-31T08:00:00Z"}]}`)
		case strings.Contains(path, "/domains") && (strings.Contains(path, "*.") || strings.Contains(string(raw), "*.")):
			answer(200, `{"data":{"hostname":"*.shop.example.com","state":"pending","error":null,"wildcard":true,"records":[
				{"type":"CNAME","name":"*.shop.example.com","value":"shop.paas.arianet.app"},
				{"type":"TXT","name":"_arianet-verify.shop.example.com","value":"arianet-verify=abc"},
				{"type":"CNAME","name":"_acme-challenge.shop.example.com","value":"cd-4.acme.example"}]}}`)
		case strings.Contains(path, "/domains"):
			if r.Method == http.MethodGet {
				answer(200, `{"data":[]}`)
				return
			}
			if r.Method == http.MethodDelete {
				w.WriteHeader(http.StatusNoContent)
				return
			}
			answer(200, `{"data":{"hostname":"www.example.com","state":"pending","error":null,"records":[{"type":"CNAME","name":"www.example.com","value":"shop.paas.arianet.app"},
				{"type":"TXT","name":"_arianet.www.example.com","value":"arianet-verify=abc"}]}}`)
		case r.Method == http.MethodDelete:
			w.WriteHeader(http.StatusNoContent)
		case r.Method == http.MethodPatch:
			answer(200, `{"data":`+paasSvcJSON+`}`)
		case r.Method == http.MethodGet:
			answer(200, `{"data":[]}`)
		default:
			answer(200, `{"data":`+paasSvcJSON+`}`)
		}
	})
	return f
}

func readTarGz(t *testing.T, raw []byte) map[string]string {
	zr, err := gzip.NewReader(bytes.NewReader(raw))
	if err != nil {
		t.Errorf("upload is not gzip: %v", err)
		return nil
	}
	out := map[string]string{}
	tr := tar.NewReader(zr)
	for {
		h, err := tr.Next()
		if err == io.EOF {
			return out
		}
		if err != nil {
			t.Errorf("upload is not a tar: %v", err)
			return out
		}
		out[h.Name] = fmt.Sprintf("%o %d", h.Mode, h.Size)
	}
}

// appDir is a small Node.js project with things deploy must leave out.
func appDir(t *testing.T, extra map[string]string) string {
	t.Helper()
	dir := filepath.Join(t.TempDir(), "Shop")
	files := map[string]string{
		"package.json":           `{"scripts":{"start":"node server.js"}}`,
		"server.js":              "require('http')",
		"bin/run.sh":             "#!/bin/sh",
		".gitignore":             "dist/\n*.log\n!keep.log\n",
		".arianetignore":         "/fixtures\n",
		"dist/app.js":            "built",
		"debug.log":              "x",
		"node_modules/x/i.js":    "dep",
		".env":                   "SECRET=1",
		".env.local":             "SECRET=2",
		".git/HEAD":              "ref",
		"fixtures/big.bin":       "data",
		"src/fixtures/keep.json": "{}",
	}
	for k, v := range extra {
		files[k] = v
	}
	for name, content := range files {
		p := filepath.Join(dir, filepath.FromSlash(name))
		if err := os.MkdirAll(filepath.Dir(p), 0o755); err != nil {
			t.Fatal(err)
		}
		mode := os.FileMode(0o644)
		if strings.HasSuffix(name, ".sh") {
			mode = 0o755
		}
		if err := os.WriteFile(p, []byte(content), mode); err != nil {
			t.Fatal(err)
		}
	}
	return dir
}

func TestPaaSRequests(t *testing.T) {
	f := newPaaSFake(t)
	cases := []struct {
		args []string
		want []string
	}{
		{[]string{"apps", "list"}, []string{"GET /apps"}},
		{[]string{"apps", "create", "shop", "--project", "12"}, []string{"POST /apps map[name:shop project_id:12]"}},
		{[]string{"apps", "delete", "shop", "--yes"}, []string{"DELETE /apps/shop"}},
		{[]string{"status", "shop"}, []string{"GET /apps/shop"}},
		{[]string{"status", "--app", "shop"}, []string{"GET /apps/shop"}},
		{[]string{"env", "list", "--app", "shop"}, []string{"GET /apps/shop/env"}},
		{[]string{"env", "list", "--app", "shop", "--service", "web"}, []string{"GET /apps/shop/services/web/env"}},
		{[]string{"env", "set", "--app", "shop", "A=1", "B=x=y"}, []string{"PUT /apps/shop/env map[env:map[A:1 B:x=y]]"}},
		{[]string{"env", "set", "--app", "shop", "A=1", "--secret"}, []string{"PUT /apps/shop/env map[env:map[A:1]]"}},
		{[]string{"env", "set", "--app", "shop", "MODE=prod", "B=", "--plain", "--service", "web"}, []string{
			"PUT /apps/shop/services/web/env map[vars:[map[name:MODE secret:false value:prod] map[name:B secret:false value:]]]"}},
		{[]string{"env", "unset", "--app", "shop", "A", "B"}, []string{"DELETE /apps/shop/env/A", "DELETE /apps/shop/env/B"}},
		{[]string{"env", "unset", "--app", "shop", "--all", "--yes", "--service", "web"}, []string{"DELETE /apps/shop/services/web/env"}},
		{[]string{"scale", "--app", "shop", "--cpu", "1000", "--memory", "1024", "--max", "3", "--always-on"}, []string{
			"PATCH /apps/shop/services/web map[always_on:true cpu_millis:1000 instances_max:3 memory_mb:1024]",
			"POST /apps/estimate map[services:[map[always_on:false cpu_millis:500 instances_max:2 instances_min:0 kind:web memory_mb:512 name:web volume_gb:0]]]"}},
		{[]string{"scale", "--app", "shop", "--service", "db", "--scale-to-zero"}, []string{
			"PATCH /apps/shop/services/db map[always_on:false instances_min:0]",
			"POST /apps/estimate map[services:[map[always_on:false cpu_millis:500 instances_max:2 instances_min:0 kind:web memory_mb:512 name:web volume_gb:0]]]"}},
		{[]string{"domains", "list", "--app", "shop"}, []string{"GET /apps/shop/domains"}},
		{[]string{"domains", "add", "www.example.com", "--app", "shop"}, []string{"POST /apps/shop/domains map[hostname:www.example.com]"}},
		{[]string{"domains", "verify", "WWW.example.com", "--app", "shop"}, []string{"POST /apps/shop/domains/www.example.com/verify"}},
		{[]string{"domains", "remove", "www.example.com", "--app", "shop", "--yes"}, []string{"DELETE /apps/shop/domains/www.example.com"}},
		{[]string{"templates", "list"}, []string{"GET /app-templates"}},
		{[]string{"templates", "show", "wordpress"}, []string{"GET /app-templates/wordpress"}},
		{[]string{"costs", "--app", "shop"}, []string{"GET /apps/shop/costs"}},
		{[]string{"costs", "--all"}, []string{"GET /apps/costs"}},
		{[]string{"releases", "--app", "shop"}, []string{"GET /apps/shop/services/web/releases"}},
		{[]string{"rollback", "40", "--app", "shop", "--yes"}, []string{"POST /apps/shop/services/web/releases/40/rollback"}},
		{[]string{"rollback", "40", "--app", "shop", "--with-settings", "--yes"}, []string{"POST /apps/shop/services/web/releases/40/rollback map[mode:code_and_settings]"}},
		{[]string{"builds", "list", "--app", "shop", "--service", "web"}, []string{"GET /apps/shop/builds?service=web"}},
		{[]string{"builds", "log", "17", "--app", "shop"}, []string{"GET /apps/shop/builds/17/log"}},
		{[]string{"builds", "cancel", "17", "--app", "shop"}, []string{"POST /apps/shop/builds/17/cancel"}},
		{[]string{"pause", "--app", "shop", "--service", "worker"}, []string{"POST /apps/shop/services/worker/pause"}},
		{[]string{"resume", "--app", "shop"}, []string{"POST /apps/shop/services/web/resume"}},
		{[]string{"redeploy", "--app", "shop"}, []string{"POST /apps/shop/services/web/redeploy"}},
	}
	for _, c := range cases {
		f.take()
		runCaptured(t, newPaaSCmd(), c.args...)
		if got := f.take(); strings.Join(got, "\n") != strings.Join(c.want, "\n") {
			t.Errorf("%s\n got: %q\nwant: %q", strings.Join(c.args, " "), got, c.want)
		}
	}
}

func TestPaaSPrintsCostsAndDomainRecords(t *testing.T) {
	newPaaSFake(t)
	out := runCaptured(t, newPaaSCmd(), "costs", "--app", "shop")
	for _, want := range []string{"Month to date: 1,876,000", "Forecast for the month: 4,891,000", "280 vcpu_hour", "4,500", "1,260,000", "rial"} {
		if !strings.Contains(out, want) {
			t.Errorf("costs lack %q:\n%s", want, out)
		}
	}
	out = runCaptured(t, newPaaSCmd(), "domains", "add", "www.example.com", "--app", "shop")
	for _, want := range []string{"CNAME", "shop.paas.arianet.app", "TXT", "_arianet.www.example.com", "arianet-verify=abc"} {
		if !strings.Contains(out, want) {
			t.Errorf("domains add lacks %q:\n%s", want, out)
		}
	}
	out = runCaptured(t, newPaaSCmd(), "templates", "show", "wordpress")
	for _, want := range []string{"WordPress", "0.5 vCPU", "512 MB", "4,891,000", "Total: 0 to 4,891,000 rial a month"} {
		if !strings.Contains(out, want) {
			t.Errorf("templates show lacks %q:\n%s", want, out)
		}
	}
}

func TestPaaSDeployCreatesTheAppAndUploadsTheSource(t *testing.T) {
	f := newPaaSFake(t)
	f.exists = false
	f.buildPoll = 2
	dir := appDir(t, nil)
	// The folder is "Shop": the app is "shop".
	out := runCaptured(t, newPaaSCmd(), "deploy", "--dir", dir)
	got := f.take()
	want := []string{
		"GET /apps/shop",
		"POST /apps map[name:shop]",
		"POST /apps/shop/services map[build:map[builder:auto] kind:web name:web]",
		"POST /apps/shop/services/web/upload gzip",
		// This server has no event stream: the build is read again instead.
		"GET /apps/shop/stream?build=17",
		"GET /apps/shop/builds/17/log", "GET /apps/shop/builds/17",
		"GET /apps/shop/builds/17/log", "GET /apps/shop/builds/17",
		"GET /apps/shop/builds/17/log", "GET /apps/shop/builds/17",
		"GET /apps/shop",
	}
	if strings.Join(got, "\n") != strings.Join(want, "\n") {
		t.Errorf("deploy requests\n got: %q\nwant: %q", got, want)
	}
	names := make([]string, 0, len(f.archive))
	for n := range f.archive {
		names = append(names, n)
	}
	sort.Strings(names)
	wantNames := []string{".arianetignore", ".gitignore", "bin/run.sh", "package.json", "server.js", "src/fixtures/keep.json"}
	if strings.Join(names, " ") != strings.Join(wantNames, " ") {
		t.Errorf("archive\n got: %q\nwant: %q", names, wantNames)
	}
	if f.archive["bin/run.sh"] != "755 9" || f.archive["server.js"] != "644 15" {
		t.Errorf("modes: %v", f.archive)
	}
	if strings.Count(out, "step 1") != 1 || !strings.Contains(out, "Live at https://shop.paas.arianet.app") {
		t.Errorf("deploy output (build log once, URL):\n%s", out)
	}
	l, err := readPaaSLink(dir)
	if err != nil || l == nil || l.App != "shop" || l.URL != "https://shop.paas.arianet.app" {
		t.Errorf("link = %+v, %v", l, err)
	}
	// Linked: a later deploy needs no --app and keeps the existing service.
	f.take()
	runCaptured(t, newPaaSCmd(), "deploy", "--dir", dir, "--no-wait")
	if got := f.take(); strings.Join(got, "\n") != "GET /apps/shop\nPOST /apps/shop/services/web/upload gzip" {
		t.Errorf("linked deploy: %q", got)
	}
}

func TestPaaSDeployProjectFile(t *testing.T) {
	f := newPaaSFake(t)
	dir := appDir(t, map[string]string{"arianet.yaml": "services:\n  web:\n    build: .\n"})
	out := runCaptured(t, newPaaSCmd(), "deploy", "--dir", dir, "--app", "shop", "--dry-run")
	if got := f.take(); strings.Join(got, "\n") != "GET /apps/shop\nPOST /apps/shop/project/plan application/yaml services:" {
		t.Errorf("dry run: %q", got)
	}
	if !strings.Contains(out, "would be created") || !strings.Contains(out, "depends_on is ignored") {
		t.Errorf("plan output:\n%s", out)
	}
	if l, _ := readPaaSLink(dir); l != nil {
		t.Errorf("a dry run links the folder: %+v", l)
	}
	runCaptured(t, newPaaSCmd(), "deploy", "--dir", dir, "--app", "shop", "--no-wait")
	want := []string{"GET /apps/shop", "POST /apps/shop/project application/yaml services:", "POST /apps/shop/services/web/upload gzip"}
	if got := f.take(); strings.Join(got, "\n") != strings.Join(want, "\n") {
		t.Errorf("project deploy\n got: %q\nwant: %q", got, want)
	}
	if _, ok := f.archive["arianet.yaml"]; !ok {
		t.Errorf("the project file is part of the source: %v", f.archive)
	}
}

func TestPaaSDeployTemplate(t *testing.T) {
	f := newPaaSFake(t)
	f.exists = false
	dir := t.TempDir()
	out := runCaptured(t, newPaaSCmd(), "deploy", "--template", "wordpress", "--app", "shop", "--dir", dir,
		"--set", "web.cpu=1000,web.always-on=true", "--set", "db.volume=10", "--yes")
	want := []string{
		"POST /app-templates/wordpress/estimate map[services:map[db:map[volume_gb:10] web:map[always_on:true cpu_millis:1000]]]",
		"POST /apps/from-template map[name:shop services:map[db:map[volume_gb:10] web:map[always_on:true cpu_millis:1000]] template:wordpress]",
		"GET /apps/shop",
	}
	if got := f.take(); strings.Join(got, "\n") != strings.Join(want, "\n") {
		t.Errorf("template deploy\n got: %q\nwant: %q", got, want)
	}
	if !strings.Contains(out, "Live at https://shop.paas.arianet.app") {
		t.Errorf("output:\n%s", out)
	}
}

func TestPaaSLogsFollow(t *testing.T) {
	f := newPaaSFake(t)
	t1 := time.Now().UTC().Add(-time.Minute).Truncate(time.Second)
	t2 := t1.Add(time.Second)
	f.logs = []string{
		`{"data":[{"time":"` + t1.Format(time.RFC3339) + `","service":"web","instance":"web-1","line":"hello"}]}`,
		`{"data":[{"time":"` + t1.Format(time.RFC3339) + `","service":"web","instance":"web-1","line":"hello"},{"time":"` + t2.Format(time.RFC3339) + `","service":"web","instance":"web-1","line":"again"}]}`,
	}
	n := 0
	paasLogFollowDone = func() bool { n++; return n >= 2 }
	t.Cleanup(func() { paasLogFollowDone = nil })
	out := runCaptured(t, newPaaSCmd(), "logs", "--app", "shop", "--service", "web", "--contains", "h", "--follow")
	if strings.Count(out, "hello") != 1 || strings.Count(out, "again") != 1 || !strings.Contains(out, t2.Format("2006-01-02 15:04:05")+" web-1 again") {
		t.Errorf("follow prints each line once:\n%s", out)
	}
	got := f.take()
	if len(got) < 2 || !strings.Contains(got[0], "service=web") || !strings.Contains(got[0], "contains=h") || !strings.Contains(got[1], "since="+strings.ReplaceAll(t1.Format(time.RFC3339), ":", "%3A")) {
		t.Errorf("logs requests: %q", got)
	}
}

func TestPaaSHelpers(t *testing.T) {
	for in, want := range map[string]string{"My Shop_2": "my-shop-2", "123abc": "abc", "x": "x-app", "--Hello--World--": "hello-world", "": "app",
		strings.Repeat("a", 50): strings.Repeat("a", 40)} {
		if got := slugAppName(in); got != want {
			t.Errorf("slugAppName(%q) = %q, want %q", in, got, want)
		}
		if got := slugAppName(in); !paasAppName.MatchString(got) || len(got) < 3 {
			t.Errorf("slugAppName(%q) = %q is not an app name", in, got)
		}
	}
	for v, want := range map[float64]string{0: "0", 999: "999", 1000: "1,000", 4891000: "4,891,000", 1234.5: "1,234.50", -2500: "-2,500"} {
		if got := paasMoney(&v); got != want {
			t.Errorf("paasMoney(%v) = %q, want %q", v, got, want)
		}
	}
	if paasMoney(nil) != "-" {
		t.Error("an unpriced amount is -")
	}
	if _, err := parseTemplateSets([]string{"web.disk=3"}); err == nil {
		t.Error("an unknown field is refused")
	}
	if _, err := parseTemplateSets([]string{"cpu=3"}); err == nil {
		t.Error("a field without a service is refused")
	}
	now := time.Date(2026, 12, 29, 12, 0, 0, 0, time.UTC)
	for in, want := range map[string]time.Time{"1h": now.Add(-time.Hour), "2d": now.Add(-48 * time.Hour), "2026-12-29T10:00:00Z": now.Add(-2 * time.Hour)} {
		if got, err := paasTime(in, now); err != nil || !got.Equal(want) {
			t.Errorf("paasTime(%q) = %v, %v", in, got, err)
		}
	}
	if _, err := paasTime("yesterday", now); err == nil {
		t.Error("paasTime accepts nonsense")
	}
}

func TestPaaSEnvListShowsPlainValuesOnlyWithShow(t *testing.T) {
	newPaaSFake(t)
	out := runCaptured(t, newPaaSCmd(), "env", "list", "--app", "shop")
	for _, want := range []string{"API_KEY", "secret", "MODE", "plain", "OLD", "•••", "SCOPE", "both", "run"} {
		if !strings.Contains(out, want) {
			t.Errorf("env list lacks %q:\n%s", want, out)
		}
	}
	if strings.Contains(out, "production") {
		t.Errorf("env list shows a value without --show:\n%s", out)
	}
	out = runCaptured(t, newPaaSCmd(), "env", "list", "--app", "shop", "--show")
	if !strings.Contains(out, "production") {
		t.Errorf("env list --show lacks the plain value:\n%s", out)
	}
	if strings.Count(out, "•••") != 2 {
		t.Errorf("env list --show must keep both secrets masked:\n%s", out)
	}
}

func TestPaaSEnvImportPreviewsThenSetsInOneChange(t *testing.T) {
	f := newPaaSFake(t)
	file := filepath.Join(t.TempDir(), ".env")
	if err := os.WriteFile(file, []byte("# db\nexport API_KEY='k2'\nNEW=\"a b\"\nnot a pair\nNEW=c\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	f.take()
	out := runCaptured(t, newPaaSCmd(), "env", "import", file, "--app", "shop", "--yes")
	got := f.take()
	want := []string{"GET /apps/shop/env", "PUT /apps/shop/env map[env:map[API_KEY:k2 NEW:c]]"}
	if strings.Join(got, "\n") != strings.Join(want, "\n") {
		t.Errorf("import requests\n got: %q\nwant: %q", got, want)
	}
	for _, want := range []string{"API_KEY", "replace", "NEW", "add", "not a pair"} {
		if !strings.Contains(out, want) {
			t.Errorf("import preview lacks %q:\n%s", want, out)
		}
	}
	if strings.Contains(out, "k2") {
		t.Errorf("import preview shows a secret value:\n%s", out)
	}
	runCaptured(t, newPaaSCmd(), "env", "import", file, "--app", "shop", "--yes", "--plain")
	if got := f.take(); len(got) != 2 || got[1] != "PUT /apps/shop/env map[vars:[map[name:API_KEY secret:false value:k2] map[name:NEW secret:false value:c]]]" {
		t.Errorf("import --plain requests: %q", got)
	}
}

func TestPaaSEnvSetRefusesBothFlags(t *testing.T) {
	f := newPaaSFake(t)
	f.take()
	if _, err := runErrCaptured(t, newPaaSCmd(), "env", "set", "--app", "shop", "A=1", "--plain", "--secret"); err == nil || !strings.Contains(err.Error(), "not both") {
		t.Errorf("err %v", err)
	}
	if got := f.take(); len(got) != 0 {
		t.Errorf("requests sent: %q", got)
	}
}

func TestParseDotEnv(t *testing.T) {
	pairs, bad := parseDotEnv("A=1\r\n\n# c\nexport B = \"x=y\" \n1BAD=2\nNOEQ\nA=3\n")
	if fmt.Sprint(pairs) != "[{A 3} {B x=y}]" || fmt.Sprint(bad) != "[1BAD=2 NOEQ]" {
		t.Errorf("pairs %v bad %v", pairs, bad)
	}
}

func TestPaaSMoreRequests(t *testing.T) {
	f := newPaaSFake(t)
	dir := t.TempDir()
	yaml := filepath.Join(dir, "arianet.yaml")
	if err := os.WriteFile(yaml, []byte("services:\n  web: {}\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	cases := []struct {
		args []string
		want []string
	}{
		{[]string{"access"}, []string{"GET /apps/access"}},
		{[]string{"quota"}, []string{"GET /apps/quotas"}},
		{[]string{"quota", "--app", "shop"}, []string{"GET /apps/shop/quota"}},
		{[]string{"estimate", "--cpu", "1000", "--memory", "2048", "--max", "2", "--volume", "5"}, []string{
			"POST /apps/estimate map[services:[map[always_on:false cpu_millis:1000 instances_max:2 instances_min:0 kind:web memory_mb:2048 name:web volume_gb:5]]]"}},
		{[]string{"builders"}, []string{"GET /app-builders"}},
		{[]string{"link-project", "shop", "--project", "12"}, []string{"PATCH /apps/shop map[project_id:12]"}},
		{[]string{"link-project", "--app", "shop", "--unlink"}, []string{"PATCH /apps/shop map[project_id:0]"}},
		{[]string{"services", "list", "--app", "shop"}, []string{"GET /apps/shop/services"}},
		{[]string{"services", "show", "web", "--app", "shop"}, []string{"GET /apps/shop/services/web"}},
		{[]string{"services", "create", "api", "--app", "shop", "--port", "8080", "--health-path", "/healthz"}, []string{
			"POST /apps/shop/services map[build:map[builder:auto] health_path:/healthz kind:web name:api port:8080]"}},
		{[]string{"services", "create", "cache", "--app", "shop", "--kind", "worker", "--image", "redis:7", "--memory", "256"}, []string{
			"POST /apps/shop/services map[image:redis:7 kind:worker memory_mb:256 name:cache]"}},
		{[]string{"services", "create", "nightly", "--app", "shop", "--kind", "cron", "--schedule", "0 3 * * *", "--command", "run"}, []string{
			"POST /apps/shop/services map[build:map[builder:auto] command:run kind:cron name:nightly schedule:0 3 * * *]"}},
		{[]string{"services", "update", "web", "--app", "shop", "--port", "3000", "--always-on=false", "--release-command", "migrate"}, []string{
			"PATCH /apps/shop/services/web map[always_on:false port:3000 release_command:migrate]"}},
		{[]string{"services", "update", "web", "--app", "shop", "--start-command", "node server.js"}, []string{
			"GET /apps/shop/services/web", "PATCH /apps/shop/services/web map[build:map[builder:auto start_command:node server.js]]"}},
		{[]string{"services", "delete", "cache", "--app", "shop", "--yes"}, []string{"DELETE /apps/shop/services/cache"}},
		{[]string{"instances", "--app", "shop"}, []string{"GET /apps/shop/services/web/instances"}},
		{[]string{"starter", "--app", "shop", "--no-wait"}, []string{"POST /apps/shop/services/web/starter"}},
		{[]string{"logs", "--app", "shop", "--live", "--tail", "50"}, []string{"GET /apps/shop/services/web/logs?tail=50"}},
		{[]string{"metrics", "--app", "shop", "--hours", "48"}, []string{"GET /apps/shop/metrics?hours=48"}},
		{[]string{"project", "plan", "--app", "shop", "--file", yaml}, []string{"POST /apps/shop/project/plan application/yaml services:"}},
		{[]string{"project", "apply", "--app", "shop", "--file", yaml, "--yes"}, []string{"POST /apps/shop/project application/yaml services:"}},
		{[]string{"addons", "list"}, []string{"GET /app-addons"}},
		{[]string{"addons", "add", "redis", "--app", "shop", "--size", "large", "--wire", "web,worker", "--redeploy", "--yes"}, []string{
			"GET /app-addons",
			"POST /apps/shop/components map[addon:redis redeploy:true resources:map[cpu_millis:1000 memory_mb:1024] wire:[web worker]]"}},
		{[]string{"addons", "add", "cron", "--app", "shop", "--from", "web", "--command", "run", "--schedule", "* * * * *", "--dry-run"}, []string{
			"POST /apps/shop/components/plan map[addon:cron command:run from:web schedule:* * * * *]"}},
		{[]string{"addons", "wire", "db", "--app", "shop", "--to", "web,worker", "--value", "DB_URL=mysql://${addon.DB_HOST}", "--redeploy"}, []string{
			"POST /apps/shop/services/db/wire map[redeploy:true wire:[web worker] wire_values:map[DB_URL:mysql://${addon.DB_HOST}]]"}},
		{[]string{"addons", "wire", "cache", "--app", "shop", "--to", "web", "--dry-run"}, []string{
			"POST /apps/shop/services/cache/wire map[dry_run:true wire:[web]]"}},
		{[]string{"domains", "dns-check", "www.example.com", "--app", "shop"}, []string{"POST /apps/shop/domains/www.example.com/dns/check"}},
		{[]string{"domains", "auto-dns", "www.example.com", "--app", "shop", "--yes"}, []string{"POST /apps/shop/domains/www.example.com/dns/auto"}},
		{[]string{"scale", "--app", "shop", "--cpu", "1000", "--dry-run"}, []string{
			"GET /apps/shop/services/web",
			"POST /apps/estimate map[services:[map[always_on:false cpu_millis:1000 instances_max:2 instances_min:0 kind:web memory_mb:512 name:web volume_gb:0]]]"}},
		{[]string{"deploy", "--app", "shop", "--template", "wordpress", "--without", "redis", "--with", "cron,mail", "--dry-run"}, []string{
			"POST /app-templates/wordpress/estimate map[with:[cron mail] without:[redis]]"}},
	}
	for _, c := range cases {
		f.take()
		runCaptured(t, newPaaSCmd(), c.args...)
		if got := f.take(); strings.Join(got, "\n") != strings.Join(c.want, "\n") {
			t.Errorf("%s\n got: %q\nwant: %q", strings.Join(c.args, " "), got, c.want)
		}
	}
}

func TestPaaSMorePrints(t *testing.T) {
	newPaaSFake(t)
	for _, c := range []struct {
		args []string
		want []string
	}{
		{[]string{"access"}, []string{"paas.arianet.app", "max_apps", "5"}},
		{[]string{"quota"}, []string{"Account", "3.25 vCPU", "shop", "0.75 vCPU / 2 vCPU", "6 GB / 20 GB", "Free in the region", "6.5 vCPU"}},
		{[]string{"quota", "--app", "shop"}, []string{"Apps", "2 / 8", "yes"}},
		{[]string{"metrics", "--app", "shop"}, []string{"web-abc", "120 m", "100", "40 ms", "2.0 KiB"}},
		{[]string{"instances", "--app", "shop"}, []string{"1 of 1 ready", "web-abc"}},
		{[]string{"logs", "--app", "shop", "--live"}, []string{"== web-abc ==", "listening on 8080"}},
		{[]string{"addons", "list"}, []string{"redis", "Redis", "large 1 vCPU/1 GB 3,600,000"}},
		{[]string{"addons", "add", "redis", "--app", "shop", "--yes"}, []string{"Added service web", "REDIS_URL", "redeployed"}},
		{[]string{"domains", "dns-check", "www.example.com", "--app", "shop"}, []string{"Arianet DNS", "example.com", "CNAME"}},
	} {
		out := runCaptured(t, newPaaSCmd(), c.args...)
		for _, w := range c.want {
			if !strings.Contains(out, w) {
				t.Errorf("%s lacks %q:\n%s", strings.Join(c.args, " "), w, out)
			}
		}
	}
}

const paasRequirementsJSON = `{"source":{"provider":"github","repo":"acme/fiddle","branch":"main","commit":"c3d62249af77","root_dir":""},
	"report":{"builder":"dockerfile","port":{"value":8080,"evidence":[]},
	"components":[{"addon":"postgresql","confidence":"high","why":{"fa":"x","en":"docker-compose runs postgres and the code reads DATABASE_URL"},"wire":[{"name":"DATABASE_URL","value":"postgres://..."}]}],
	"env":[{"name":"DATABASE_URL","value":"","secret":true,"required":true,"source":"code","wired_by":"postgresql"},
	{"name":"ADMIN_SETUP_TOKEN","value":"","secret":true,"required":false,"source":"code"}],
	"migrations":[{"path":"migrations","tool":"sql","note":{"fa":"","en":""}}],"notes":[{"fa":"x","en":"EXPOSE says 8080"}]},
	"offers":[{"addon":"postgresql","name":{"fa":"x","en":"PostgreSQL database"},"monthly":1200000,"present":null,"missing":true,
	"fix":{"addon":"postgresql","wire":["web"],"wire_values":{"DATABASE_URL":"postgres://${addon.DB_USERNAME}"},"redeploy":true}}],
	"analysis_error":null,"service":"web","status":"failed",
	"crash":{"code":"database_unreachable","addon":"postgresql","line":"dial tcp 127.0.0.1:5432: connection refused",
	"title":{"fa":"x","en":"The database could not be reached"},"message":{"fa":"x","en":"Nothing listens on 127.0.0.1:5432"}}}`

func TestPaaSRequirements(t *testing.T) {
	f := newPaaSFake(t)
	f.take()
	out := runCaptured(t, newPaaSCmd(), "analyze", "--git-connection", "17", "--repo", "acme/fiddle", "--branch", "main")
	if got := f.take(); len(got) != 1 || got[0] != "POST /apps/analyze map[branch:main git_account_id:17 repo:acme/fiddle root_dir:]" {
		t.Errorf("analyze sent %q", got)
	}
	for _, want := range []string{"acme/fiddle @ main (c3d62249)", "8080", "PostgreSQL database", "1,200,000", "set by postgresql", "optional", "migrations (sql)", "EXPOSE says 8080"} {
		if !strings.Contains(out, want) {
			t.Errorf("analyze lacks %q:\n%s", want, out)
		}
	}
	runCaptured(t, newPaaSCmd(), "analyze", "--repo-url", "https://github.com/acme/fiddle")
	if got := f.take(); len(got) != 1 || got[0] != "POST /apps/analyze map[branch: repo_url:https://github.com/acme/fiddle root_dir: token:]" {
		t.Errorf("analyze by URL sent %q", got)
	}
	bad := newPaaSCmd()
	bad.SetArgs([]string{"analyze", "--repo", "acme/fiddle"})
	bad.SetOut(io.Discard)
	bad.SetErr(io.Discard)
	if err := bad.Execute(); err == nil {
		t.Error("analyze without a source must fail")
	}

	out = runCaptured(t, newPaaSCmd(), "requirements", "--app", "shop")
	if got := f.take(); len(got) != 1 || got[0] != "GET /apps/shop/services/web/requirements" {
		t.Errorf("requirements sent %q", got)
	}
	for _, want := range []string{"The database could not be reached", "127.0.0.1:5432", "missing"} {
		if !strings.Contains(out, want) {
			t.Errorf("requirements lacks %q:\n%s", want, out)
		}
	}
	runCaptured(t, newPaaSCmd(), "requirements", "web", "--app", "shop", "--fix", "--yes")
	got := f.take()
	want := []string{"GET /apps/shop/services/web/requirements",
		"POST /apps/shop/components map[addon:postgresql redeploy:true wire:[web] wire_values:map[DATABASE_URL:postgres://${addon.DB_USERNAME}]]"}
	if strings.Join(got, "\n") != strings.Join(want, "\n") {
		t.Errorf("requirements --fix sent\n%q\nwant\n%q", got, want)
	}
}

// Preview environments, watch paths, commit statuses and wildcard domains
// (arianet-infra-tasks#5973, #5982, #5979, #5983).
func TestPaaSGitFeaturesRequests(t *testing.T) {
	f := newPaaSFake(t)
	cases := []struct {
		args []string
		want []string
	}{
		{[]string{"previews", "--app", "shop"}, []string{"GET /apps/shop/previews"}},
		{[]string{"previews", "shop"}, []string{"GET /apps/shop/previews"}},
		{[]string{"previews", "list", "--app", "shop"}, []string{"GET /apps/shop/previews"}},
		{[]string{"previews", "enable", "shop"}, []string{"PUT /apps/shop/previews map[enabled:true]"}},
		{[]string{"previews", "enable", "--app", "shop", "--expire-days", "3"}, []string{"PUT /apps/shop/previews map[enabled:true expire_days:3]"}},
		{[]string{"previews", "disable", "shop", "--yes"}, []string{"PUT /apps/shop/previews map[enabled:false]"}},
		{[]string{"previews", "delete", "shop", "12", "--yes"}, []string{"DELETE /apps/shop/previews/12"}},
		{[]string{"previews", "delete", "--app", "shop", "#12", "--yes"}, []string{"DELETE /apps/shop/previews/12"}},
		{[]string{"services", "update", "web", "--app", "shop", "--watch-path", "api/**", "--watch-path", " go.mod ", "--watch-path", "!api/docs/**"}, []string{
			"GET /apps/shop/services/web", "PATCH /apps/shop/services/web map[build:map[builder:auto watch_paths:[api/** go.mod !api/docs/**]]]"}},
		{[]string{"services", "update", "web", "--app", "shop", "--clear-watch-paths"}, []string{
			"GET /apps/shop/services/web", "PATCH /apps/shop/services/web map[build:map[builder:auto watch_paths:[]]]"}},
		{[]string{"services", "create", "admin", "--app", "shop", "--watch-path", "admin/**"}, []string{
			"POST /apps/shop/services map[build:map[builder:auto watch_paths:[admin/**]] kind:web name:admin]"}},
		{[]string{"domains", "add", "*.Shop.example.com", "--app", "shop"}, []string{"POST /apps/shop/domains map[hostname:*.shop.example.com]"}},
		{[]string{"domains", "verify", "*.shop.example.com", "--app", "shop"}, []string{"POST /apps/shop/domains/*.shop.example.com/verify"}},
	}
	for _, c := range cases {
		f.take()
		runCaptured(t, newPaaSCmd(), c.args...)
		if got := f.take(); strings.Join(got, "\n") != strings.Join(c.want, "\n") {
			t.Errorf("%s\n got: %q\nwant: %q", strings.Join(c.args, " "), got, c.want)
		}
	}
}

func TestPaaSGitFeaturesRefusals(t *testing.T) {
	f := newPaaSFake(t)
	long := strings.Repeat("a", 256)
	for _, c := range []struct {
		args []string
		want string
	}{
		{[]string{"previews", "enable", "shop", "--expire-days", "31"}, "1-30"},
		{[]string{"previews", "enable", "shop", "--expire-days", "0"}, "1-30"},
		{[]string{"previews", "delete", "shop", "x", "--yes"}, "invalid pull/merge request"},
		{[]string{"services", "update", "web", "--app", "shop", "--watch-path", "a", "--clear-watch-paths"}, "not both"},
		{[]string{"services", "update", "web", "--app", "shop", "--watch-path", long}, "at most 255"},
		{[]string{"domains", "add", "a.*.example.com", "--app", "shop"}, "invalid hostname"},
	} {
		if _, err := runErrCaptured(t, newPaaSCmd(), c.args...); err == nil || !strings.Contains(err.Error(), c.want) {
			t.Errorf("%v: err = %v, want %q", c.args, err, c.want)
		}
		if got := f.take(); len(got) > 1 || (len(got) == 1 && !strings.HasPrefix(got[0], "GET ")) {
			t.Errorf("%v: sent %q", c.args, got)
		}
	}
	many := []string{"services", "update", "web", "--app", "shop"}
	for i := 0; i <= paasMaxWatchPaths; i++ {
		many = append(many, "--watch-path", fmt.Sprintf("p%d/**", i))
	}
	if _, err := runErrCaptured(t, newPaaSCmd(), many...); err == nil || !strings.Contains(err.Error(), "at most 50") {
		t.Errorf("51 watch paths: err = %v", err)
	}
}

func TestPaaSGitFeaturesPrints(t *testing.T) {
	newPaaSFake(t)
	for _, c := range []struct {
		args []string
		want []string
	}{
		{[]string{"previews", "--app", "shop"}, []string{"#12", "shop-pr-12", "feature/cart", "01234567", "New cart", "https://shop-pr-12.paas.arianet.app"}},
		{[]string{"builds", "list", "--app", "shop"}, []string{"skipped", "paths_unchanged"}},
		{[]string{"domains", "add", "*.shop.example.com", "--app", "shop"}, []string{"one level under shop.example.com", "_acme-challenge.shop.example.com",
			"cd-4.acme.example", "_arianet-verify.shop.example.com", "domains verify '*.shop.example.com'"}},
	} {
		out := runCaptured(t, newPaaSCmd(), c.args...)
		for _, w := range c.want {
			if !strings.Contains(out, w) {
				t.Errorf("%s lacks %q:\n%s", strings.Join(c.args, " "), w, out)
			}
		}
	}
}

func TestPaaSRepositoryConnectCreatesTheServiceOfANewApp(t *testing.T) {
	f := newGitConnFake(t, "table")
	f.emptyApp = true
	out := runCaptured(t, newPaaSCmd(), "repository", "connect", "--app", "shop", "--git-connection", "17", "--repo", "acme/shop")
	got := f.take()
	want := []string{"GET /apps/shop", "POST /apps/shop/services map[build:map[builder:auto] kind:web name:web]",
		"PUT /apps/shop/services/web/repository map[git_account_id:17 repo:acme/shop]"}
	if strings.Join(got, "\n") != strings.Join(want, "\n") {
		t.Errorf("sent\n got: %q\nwant: %q", got, want)
	}
	if !strings.Contains(out, "Service web (web) created") {
		t.Errorf("output:\n%s", out)
	}
}

func TestPaaSRepositoryCommitStatus(t *testing.T) {
	f := newGitConnFake(t, "table")
	runCaptured(t, newPaaSCmd(), "repository", "connect", "--app", "shop", "--git-connection", "17", "--repo", "acme/shop", "--commit-status=false")
	if got := f.take(); len(got) != 2 || got[1] != "PUT /apps/shop/services/web/repository map[commit_status:false git_account_id:17 repo:acme/shop]" {
		t.Errorf("connect sent %q", got)
	}
	out := runCaptured(t, newPaaSCmd(), "repository", "update", "--app", "shop", "--commit-status=false")
	if got := f.take(); len(got) != 1 || got[0] != "PUT /apps/shop/services/web/repository map[commit_status:false]" {
		t.Errorf("update sent %q", got)
	}
	if !strings.Contains(out, "Commit statuses") {
		t.Errorf("update output:\n%s", out)
	}
	runCaptured(t, newPaaSCmd(), "repository", "update", "--app", "shop", "--branch", "release", "--auto-deploy=false")
	if got := f.take(); len(got) != 1 || got[0] != "PUT /apps/shop/services/web/repository map[auto_deploy:false branch:release]" {
		t.Errorf("update sent %q", got)
	}
	if _, err := runErrCaptured(t, newPaaSCmd(), "repository", "update", "--app", "shop"); err == nil || !strings.Contains(err.Error(), "nothing to change") {
		t.Errorf("update without flags: err = %v", err)
	}
}

func TestReleaseRollbackColumn(t *testing.T) {
	raw := json.RawMessage(`{"data":[{"id":5,"live":true,"image_ref":"registry.apps.internal/apps/7@sha256:88f41c2f0011223344556677","rollback_modes":["code","code_and_settings"]},` +
		`{"id":4,"live":false,"rollback_modes":["code","code_and_settings"]},{"id":3,"live":false,"rollback_modes":["code"]},` +
		`{"id":2,"live":false,"image_pruned":true,"rollback_modes":[]}]}`)
	var out struct {
		Data []struct {
			ID       int    `json:"id"`
			Rollback string `json:"rollback"`
			Digest   string `json:"digest"`
		} `json:"data"`
	}
	shown := releaseRollbackColumn(raw)
	if strings.Contains(string(shown), "registry.apps.internal") {
		t.Fatalf("the internal registry is shown: %s", shown)
	}
	if err := json.Unmarshal(shown, &out); err != nil {
		t.Fatal(err)
	}
	if out.Data[0].Digest != "sha256:88f41c2f0011…" {
		t.Errorf("digest %q", out.Data[0].Digest)
	}
	want := map[int]string{5: "-", 4: "code, or code + settings (--with-settings)", 3: "code", 2: "no longer possible (image pruned)"}
	for _, r := range out.Data {
		if r.Rollback != want[r.ID] {
			t.Errorf("release %d: rollback %q, want %q", r.ID, r.Rollback, want[r.ID])
		}
	}
}
