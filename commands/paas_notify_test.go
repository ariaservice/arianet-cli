package commands

import (
	"bytes"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"strings"
	"sync"
	"testing"

	"github.com/ariaservice/arianet-cli/internal/api"
)

// Deploy timeline (#5972), notifications and alerts (#5970) and the budget
// (#5980) against a fake paas-service, recorded as "METHOD /path?query body".

const paasNotifyJSON = `{"channels":{"email":true,"sms":false,"web":true,"webhook":true},
	"events":{"deploy_failed":true,"deploy_succeeded":false,"crash":true,"oom":true,"domain_failed":true,"high_cpu":false,"high_memory":false,"budget":true},
	"cpu_percent":90,"memory_percent":85,"webhook_url":"https://hooks.slack.com/services/T0/B0/X","webhook_secret_hint":"…a1b2"`

type paasNotifyFake struct {
	mu     sync.Mutex
	got    []string
	budget string // the budget's monthly_rial ("null": none)
}

func (f *paasNotifyFake) take() []string {
	f.mu.Lock()
	defer f.mu.Unlock()
	got := f.got
	f.got = nil
	return got
}

func newPaaSNotifyFake(t *testing.T) *paasNotifyFake {
	f := &paasNotifyFake{budget: "5000000"}
	productTestServer(t, "table", api.PaaSPrefix, func(w http.ResponseWriter, r *http.Request) {
		path := strings.TrimPrefix(r.URL.Path, api.PaaSPrefix)
		raw, _ := io.ReadAll(r.Body)
		line := r.Method + " " + path
		if r.URL.RawQuery != "" {
			line += "?" + r.URL.RawQuery
		}
		if len(raw) > 0 {
			var body any
			dec := json.NewDecoder(bytes.NewReader(raw))
			dec.UseNumber()
			if err := dec.Decode(&body); err != nil {
				t.Errorf("%s: body %q: %v", line, raw, err)
			}
			line += " " + fmt.Sprint(body)
		}
		f.mu.Lock()
		f.got = append(f.got, line)
		f.mu.Unlock()
		answer := func(status int, body string) {
			w.WriteHeader(status)
			_, _ = io.WriteString(w, body)
		}
		switch {
		case path == "/apps/shop/deploys":
			answer(200, `{"data":[{"build_id":42,"service":"web","cause":"git","ref":"main","commit_sha":"abc123","actor_id":7,
				"status":"failed","failed_stage":"rollout","error_code":"crash_loop","error":"The app exited with status 1 right after start",
				"previous_kept":true,"started_at":"2026-12-30T10:00:00Z","finished_at":"2026-12-30T10:03:05Z","duration_ms":185000,
				"stages":[{"stage":"build","status":"passed","started_at":"2026-12-30T10:00:00Z","finished_at":"2026-12-30T10:01:20Z","duration_ms":80000,"code":null,"message":null},
				{"stage":"release","status":"skipped","started_at":null,"finished_at":null,"duration_ms":null,"code":null,"message":null},
				{"stage":"rollout","status":"failed","started_at":"2026-12-30T10:01:20Z","finished_at":"2026-12-30T10:03:05Z","duration_ms":105000,"code":"crash_loop","message":"x"}]},
				{"build_id":41,"service":"web","cause":"upload","ref":null,"commit_sha":null,"actor_id":7,"status":"live","failed_stage":null,"error_code":null,
				"error":null,"previous_kept":false,"started_at":"2026-12-29T09:00:00Z","finished_at":"2026-12-29T09:02:00Z","duration_ms":120000,
				"stages":[{"stage":"build","status":"passed","duration_ms":90000},{"stage":"release","status":"passed","duration_ms":500},{"stage":"rollout","status":"passed","duration_ms":29500}]}]}`)
		case path == "/apps/shop/events":
			answer(200, `{"data":[{"id":9,"type":"build.failed","service":"web","build_id":42,"release_id":null,"code":"build_failed","message":"npm ERR! missing script: build",
				"actor_id":null,"data":{},"created_at":"2026-12-30T10:01:20Z"},{"id":8,"type":"env.changed","service":null,"build_id":null,"release_id":null,"code":null,
				"message":null,"actor_id":7,"data":{},"created_at":"2026-12-30T09:00:00Z"}],"next_before":8}`)
		case path == "/apps/shop/notifications" && r.Method == http.MethodGet:
			answer(200, `{"data":`+paasNotifyJSON+`}}`)
		case path == "/apps/shop/notifications" && r.Method == http.MethodPut:
			answer(200, `{"data":`+paasNotifyJSON+`,"webhook_secret":"whsec_new1"}}`)
		case path == "/apps/shop/notifications/webhook/rotate":
			answer(200, `{"data":`+paasNotifyJSON+`,"webhook_secret":"whsec_rot2"}}`)
		case path == "/apps/shop/notifications/test":
			answer(202, `{"data":{"alert_id":77}}`)
		case path == "/apps/shop/alerts":
			answer(200, `{"data":[{"id":77,"kind":"test","service":null,"title":"اعلان آزمایشی","message":"x","build_id":null,
				"channels":["email","web","webhook"],"status":"sent","webhook_status":"failed","created_at":"2026-12-30T11:00:00Z","sent_at":"2026-12-30T11:00:01Z"}]}`)
		case path == "/apps/shop/budget":
			f.mu.Lock()
			monthly := f.budget
			f.mu.Unlock()
			answer(200, `{"data":{"monthly_rial":`+monthly+`,"pause":true,"currency":"IRR","month_to_date":1234567,"forecast":3456789,"percent":24,
				"levels_notified":[50],"paused_by_budget":true,"month":"2026-12"}}`)
		default:
			answer(404, `{"error":{"code":"not_found","message":"No such route."}}`)
		}
	})
	return f
}

func TestPaaSNotifyRequests(t *testing.T) {
	f := newPaaSNotifyFake(t)
	cases := []struct {
		args []string
		want []string
	}{
		{[]string{"deploys", "shop"}, []string{"GET /apps/shop/deploys"}},
		{[]string{"deploys", "--app", "shop", "--service", "web", "--limit", "5"}, []string{"GET /apps/shop/deploys?limit=5&service=web"}},
		{[]string{"events", "shop", "--service", "web", "--limit", "100", "--before", "120"}, []string{"GET /apps/shop/events?before=120&limit=100&service=web"}},
		{[]string{"notifications", "shop"}, []string{"GET /apps/shop/notifications"}},
		{[]string{"notifications", "set", "shop", "--email", "off", "--sms", "on"}, []string{"PUT /apps/shop/notifications map[channels:map[email:false sms:true]]"}},
		{[]string{"notifications", "set", "--app", "shop", "--event", "deploy_succeeded=on", "--event", "high_cpu=on,oom=off", "--cpu-percent", "85", "--memory-percent", "95"},
			[]string{"PUT /apps/shop/notifications map[cpu_percent:85 events:map[deploy_succeeded:true high_cpu:true oom:false] memory_percent:95]"}},
		{[]string{"notifications", "set", "shop", "--webhook-url", "https://hooks.slack.com/x", "--webhook", "on", "--web", "off"},
			[]string{"PUT /apps/shop/notifications map[channels:map[web:false webhook:true] webhook_url:https://hooks.slack.com/x]"}},
		{[]string{"notifications", "set", "shop", "--webhook-url", ""}, []string{"PUT /apps/shop/notifications map[webhook_url:]"}},
		{[]string{"notifications", "rotate-secret", "shop", "--yes"}, []string{"POST /apps/shop/notifications/webhook/rotate"}},
		{[]string{"notifications", "test", "shop"}, []string{"POST /apps/shop/notifications/test"}},
		{[]string{"alerts", "shop", "--limit", "50"}, []string{"GET /apps/shop/alerts?limit=50"}},
		{[]string{"budget", "shop"}, []string{"GET /apps/shop/budget"}},
		{[]string{"budget", "set", "shop", "--monthly-rial", "50000000", "--pause", "on"}, []string{"PUT /apps/shop/budget map[monthly_rial:50000000 pause:true]"}},
		{[]string{"budget", "set", "shop", "--monthly-rial", "50000000"}, []string{"PUT /apps/shop/budget map[monthly_rial:50000000]"}},
		{[]string{"budget", "set", "shop", "--pause", "off"}, []string{"GET /apps/shop/budget", "PUT /apps/shop/budget map[monthly_rial:5000000 pause:false]"}},
		{[]string{"budget", "remove", "shop"}, []string{"PUT /apps/shop/budget map[monthly_rial:<nil>]"}},
	}
	for _, c := range cases {
		f.take()
		runCaptured(t, newPaaSCmd(), c.args...)
		if got := f.take(); strings.Join(got, "\n") != strings.Join(c.want, "\n") {
			t.Errorf("%s\n got: %q\nwant: %q", strings.Join(c.args, " "), got, c.want)
		}
	}
}

func TestPaaSNotifyPrints(t *testing.T) {
	newPaaSNotifyFake(t)
	for _, c := range []struct {
		args []string
		want []string
	}{
		{[]string{"deploys", "shop"}, []string{"#42", "build 1m20s > release skipped > rollout failed 1m45s", "rollout: crash_loop", "3m5s",
			"Build #42 (web) failed at rollout: The app exited with status 1 right after start. The previous release keeps running.",
			"#41", "build 1m30s > release <1s > rollout 30s", "live"}},
		{[]string{"events", "shop"}, []string{"build.failed", "#42", "build_failed", "npm ERR! missing script: build", "env.changed", "2026-12-30 10:01:20",
			"Older: arianet paas events shop --before 8"}},
		{[]string{"notifications", "shop"}, []string{"email on, sms off, web on, webhook on", "deploy_succeeded", "CPU 90%, memory 85%",
			"https://hooks.slack.com/services/T0/B0/X (signing secret …a1b2)"}},
		{[]string{"notifications", "set", "shop", "--sms", "on"}, []string{"saved", "shown only now", "whsec_new1"}},
		{[]string{"notifications", "rotate-secret", "shop", "--yes"}, []string{"replaced", "whsec_rot2"}},
		{[]string{"notifications", "test", "shop"}, []string{"Test alert #77", "arianet paas alerts shop"}},
		{[]string{"alerts", "shop"}, []string{"77", "test", "اعلان آزمایشی", "email,web,webhook", "sent", "failed"}},
		{[]string{"budget", "shop"}, []string{"Month 2026-12 (UTC)", "1,234,567 rial", "3,456,789 rial", "Monthly budget: 5,000,000 rial (24%)",
			"Auto-pause at the budget: on", "Alerts sent this month: 50%", "The budget paused this app's services"}},
	} {
		out := runCaptured(t, newPaaSCmd(), c.args...)
		for _, w := range c.want {
			if !strings.Contains(out, w) {
				t.Errorf("%s lacks %q:\n%s", strings.Join(c.args, " "), w, out)
			}
		}
		if strings.Contains(out, "toman") || strings.Contains(out, "تومان") {
			t.Errorf("%s prints toman:\n%s", strings.Join(c.args, " "), out)
		}
	}
}

func TestPaaSNotifyBudgetWithoutAmount(t *testing.T) {
	f := newPaaSNotifyFake(t)
	f.budget = "null"
	out := runCaptured(t, newPaaSCmd(), "budget", "shop")
	if !strings.Contains(out, "No budget") || !strings.Contains(out, "--monthly-rial") {
		t.Errorf("budget without one:\n%s", out)
	}
	f.take()
	if err := runPaaSErr(t, "budget", "set", "shop", "--pause", "on"); err == nil || !strings.Contains(err.Error(), "no budget yet") {
		t.Errorf("pause without a budget: %v", err)
	}
	if got := f.take(); strings.Join(got, "\n") != "GET /apps/shop/budget" {
		t.Errorf("pause without a budget sent %q", got)
	}
}

func TestPaaSNotifyRefusesBadInput(t *testing.T) {
	f := newPaaSNotifyFake(t)
	for _, c := range []struct {
		args []string
		want string
	}{
		{[]string{"notifications", "set", "shop"}, "nothing to change"},
		{[]string{"notifications", "set", "shop", "--email", "maybe"}, "on or off"},
		{[]string{"notifications", "set", "shop", "--event", "deploy_failed"}, "NAME=on|off"},
		{[]string{"notifications", "set", "shop", "--event", "reboot=on"}, "unknown event"},
		{[]string{"notifications", "set", "shop", "--cpu-percent", "40"}, "between 50 and 100"},
		{[]string{"notifications", "set", "shop", "--webhook-url", "http://example.com/hook"}, "https://"},
		{[]string{"budget", "set", "shop"}, "--monthly-rial"},
		{[]string{"budget", "set", "shop", "--monthly-rial", "500"}, "from 10000"},
		{[]string{"budget", "set", "shop", "--monthly-rial", "50000000", "--pause", "sometimes"}, "on or off"},
	} {
		f.take()
		err := runPaaSErr(t, c.args...)
		if err == nil || !strings.Contains(err.Error(), c.want) {
			t.Errorf("%s: err = %v, want %q", strings.Join(c.args, " "), err, c.want)
		}
		if got := f.take(); len(got) > 0 {
			t.Errorf("%s sent %q", strings.Join(c.args, " "), got)
		}
	}
}

func TestPaaSDuration(t *testing.T) {
	ms := func(v int64) *int64 { return &v }
	for _, c := range []struct {
		in   *int64
		want string
	}{{nil, "-"}, {ms(300), "<1s"}, {ms(1499), "1s"}, {ms(80000), "1m20s"}, {ms(3_725_000), "1h2m5s"}} {
		if got := paasDuration(c.in); got != c.want {
			t.Errorf("paasDuration(%v) = %q, want %q", c.in, got, c.want)
		}
	}
}

// runPaaSErr runs a paas command and returns its error.
func runPaaSErr(t *testing.T, args ...string) error {
	t.Helper()
	cmd := newPaaSCmd()
	cmd.SetArgs(args)
	cmd.SetOut(io.Discard)
	cmd.SetErr(io.Discard)
	return cmd.Execute()
}
