package commands

import (
	"io"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/spf13/cobra"
)

// Variable scopes, references and groups (arianet-infra-tasks#5975), registry
// credentials (#5976), health and autoscaling (#5977, #5978), log drains and
// downloads (#5981) against the fake App Platform API.

func TestPaaSGapsRequests(t *testing.T) {
	f := newPaaSFake(t)
	cases := []struct {
		args []string
		want []string
	}{
		{[]string{"env", "set", "--app", "shop", "NPM_TOKEN=x", "--scope", "build"}, []string{
			"PUT /apps/shop/env map[vars:[map[name:NPM_TOKEN scope:build secret:true value:x]]]"}},
		{[]string{"env", "set", "--app", "shop", "MODE=prod", "--plain", "--scope", "both"}, []string{
			"PUT /apps/shop/env map[vars:[map[name:MODE scope:both secret:false value:prod]]]"}},
		{[]string{"env", "set", "--app", "shop", "--service", "web", "DB=${{db.PASSWORD}}"}, []string{
			"PUT /apps/shop/services/web/env map[env:map[DB:${{db.PASSWORD}}]]"}},
		{[]string{"env", "resolved", "--app", "shop"}, []string{"GET /apps/shop/services/web/env/resolved"}},
		{[]string{"env", "resolved", "shop", "worker"}, []string{"GET /apps/shop/services/worker/env/resolved"}},
		{[]string{"env", "resolved", "--app", "shop", "--service", "worker"}, []string{"GET /apps/shop/services/worker/env/resolved"}},
		{[]string{"env-groups", "list"}, []string{"GET /app-env-groups"}},
		{[]string{"env-groups", "create", "shared"}, []string{"POST /app-env-groups map[name:shared]"}},
		{[]string{"env-groups", "show", "shared"}, []string{"GET /app-env-groups/shared"}},
		{[]string{"env-groups", "delete", "shared", "--yes"}, []string{"DELETE /app-env-groups/shared"}},
		{[]string{"env-groups", "set", "shared", "A=1", "B=2", "--plain", "--scope", "run"}, []string{
			"PUT /app-env-groups/shared/vars map[vars:[map[name:A scope:run secret:false value:1] map[name:B scope:run secret:false value:2]]]"}},
		{[]string{"env-groups", "set", "shared", "S=x"}, []string{"PUT /app-env-groups/shared/vars map[vars:[map[name:S secret:true value:x]]]"}},
		{[]string{"env-groups", "unset", "shared", "A", "B"}, []string{"DELETE /app-env-groups/shared/vars/A", "DELETE /app-env-groups/shared/vars/B"}},
		{[]string{"env-groups", "link", "shop", "shared"}, []string{"PUT /apps/shop/env-groups/shared"}},
		{[]string{"env-groups", "link", "shared", "--app", "shop"}, []string{"PUT /apps/shop/env-groups/shared"}},
		{[]string{"env-groups", "unlink", "shop", "shared"}, []string{"DELETE /apps/shop/env-groups/shared"}},
		{[]string{"env-groups", "linked", "shop"}, []string{"GET /apps/shop/env-groups"}},
		{[]string{"registry", "list"}, []string{"GET /app-registries"}},
		{[]string{"registry", "add", "ghcr", "--host", "ghcr.io", "--username", "acme", "--token", "tok"}, []string{
			"PUT /app-registries/ghcr map[host:ghcr.io token:tok username:acme]"}},
		{[]string{"registry", "rm", "ghcr", "--yes"}, []string{"DELETE /app-registries/ghcr"}},
		{[]string{"services", "create", "api", "--app", "shop", "--image", "ghcr.io/acme/api:1", "--registry-credential", "ghcr",
			"--health-timeout", "5", "--health-start", "120", "--liveness-path", "/livez", "--shutdown-seconds", "30", "--overlap-seconds", "10",
			"--max", "4", "--autoscale-cpu", "70"}, []string{
			"POST /apps/shop/services map[autoscale:map[cpu_percent:70] health_start_seconds:120 health_timeout_seconds:5 image:ghcr.io/acme/api:1 " +
				"instances_max:4 kind:web liveness_path:/livez name:api overlap_seconds:10 registry_credential:ghcr shutdown_seconds:30]"}},
		{[]string{"services", "update", "web", "--app", "shop", "--autoscale-cpu", "60", "--autoscale-memory", "80"}, []string{
			"PATCH /apps/shop/services/web map[autoscale:map[cpu_percent:60 memory_percent:80]]"}},
		{[]string{"services", "update", "web", "--app", "shop", "--no-autoscale", "--registry-credential", ""}, []string{
			"PATCH /apps/shop/services/web map[autoscale:<nil> registry_credential:]"}},
		{[]string{"drains", "list", "shop"}, []string{"GET /apps/shop/log-drains"}},
		{[]string{"drains", "add", "--app", "shop", "--name", "dd", "--kind", "http", "--url", "https://intake.example.com",
			"--header", "DD-API-KEY=k=1", "--service", "web,worker"}, []string{
			"POST /apps/shop/log-drains map[headers:map[DD-API-KEY:k=1] kind:http name:dd services:[web worker] url:https://intake.example.com]"}},
		{[]string{"drains", "add", "shop", "--name", "pt", "--kind", "syslog", "--url", "syslog+tls://logs.example.com:6514"}, []string{
			"POST /apps/shop/log-drains map[kind:syslog name:pt url:syslog+tls://logs.example.com:6514]"}},
		{[]string{"drains", "update", "shop", "dd", "--enabled=false", "--all-services"}, []string{
			"PATCH /apps/shop/log-drains/dd map[enabled:false services:[]]"}},
		{[]string{"drains", "update", "dd", "--app", "shop", "--url", "https://other.example.com"}, []string{
			"PATCH /apps/shop/log-drains/dd map[url:https://other.example.com]"}},
		{[]string{"drains", "rm", "shop", "dd", "--yes"}, []string{"DELETE /apps/shop/log-drains/dd"}},
		{[]string{"drains", "test", "dd", "--app", "shop"}, []string{"POST /apps/shop/log-drains/dd/test"}},
		{[]string{"logs", "retention", "shop"}, []string{"GET /apps/shop/log-retention"}},
		{[]string{"logs", "retention", "--app", "shop", "--days", "90", "--yes"}, []string{"PUT /apps/shop/log-retention map[days:90]"}},
		{[]string{"logs", "retention", "shop", "--days", "plan", "--yes"}, []string{"PUT /apps/shop/log-retention map[days:0]"}},
		{[]string{"logs", "download", "shop", "--service", "web", "--since", "2026-12-30T00:00:00Z", "--until", "2026-12-31T00:00:00Z", "--out", "-"},
			[]string{"GET /apps/shop/logs/download?service=web&since=2026-12-30T00%3A00%3A00Z&until=2026-12-31T00%3A00%3A00Z"}},
	}
	for _, c := range cases {
		f.take()
		runCaptured(t, newPaaSCmd(), c.args...)
		if got := f.take(); strings.Join(got, "\n") != strings.Join(c.want, "\n") {
			t.Errorf("%s\n got: %q\nwant: %q", strings.Join(c.args, " "), got, c.want)
		}
	}
}

func TestPaaSGapsPrints(t *testing.T) {
	newPaaSFake(t)
	for _, c := range []struct {
		args    []string
		want    []string
		notWant []string
	}{
		{[]string{"env", "resolved", "--app", "shop"}, []string{"DB_URL", "service", "postgres://db:5432", "db.HOST", "API_KEY", "group:shared", "both", "•••"}, nil},
		{[]string{"env-groups", "list"}, []string{"shared", "1", "shop"}, nil},
		{[]string{"env-groups", "show", "shared"}, []string{"linked to: shop, blog", "SENTRY_DSN", "LOG_LEVEL", "build", "•••"}, []string{"info"}},
		{[]string{"env-groups", "show", "shared", "--show"}, []string{"info"}, nil},
		{[]string{"registry", "list"}, []string{"ghcr", "ghcr.io", "acme", "x9z1", "shop/api"}, nil},
		{[]string{"drains", "list", "--app", "shop"}, []string{"dd", "http", "https://intake.example.com", "web", "paused", "1234", "502 from destination"}, nil},
		{[]string{"logs", "download", "--app", "shop", "--out", "-"}, []string{"line one", "line two"}, nil},
		{[]string{"logs", "retention", "--app", "shop"}, []string{"kept 7 days", "121,180 rial per GB a month", "166 rial per GB-hour", "7, 30, 90"}, []string{"toman"}},
	} {
		out := runCaptured(t, newPaaSCmd(), c.args...)
		for _, w := range c.want {
			if !strings.Contains(out, w) {
				t.Errorf("%s lacks %q:\n%s", strings.Join(c.args, " "), w, out)
			}
		}
		for _, w := range c.notWant {
			if strings.Contains(out, w) {
				t.Errorf("%s shows %q:\n%s", strings.Join(c.args, " "), w, out)
			}
		}
	}
}

func TestPaaSRegistryAddReadsTheTokenFromStdinAndNeverPrintsIt(t *testing.T) {
	f := newPaaSFake(t)
	f.take()
	cmd := newPaaSCmd()
	cmd.SetIn(strings.NewReader("s3cret-token\n"))
	out := runCaptured(t, cmd, "registry", "add", "ghcr", "--host", "ghcr.io", "--username", "acme", "--token-stdin")
	if got := f.take(); len(got) != 1 || got[0] != "PUT /app-registries/ghcr map[host:ghcr.io token:s3cret-token username:acme]" {
		t.Errorf("registry add sent %q", got)
	}
	if strings.Contains(out, "s3cret") || !strings.Contains(out, "x9z1") {
		t.Errorf("registry add printed:\n%s", out)
	}
}

func TestPaaSLogsDownloadWritesTheFile(t *testing.T) {
	newPaaSFake(t)
	dir := t.TempDir()
	file := filepath.Join(dir, "shop.log")
	runCaptured(t, newPaaSCmd(), "logs", "download", "--app", "shop", "--out", file)
	b, err := os.ReadFile(file)
	if err != nil || !strings.Contains(string(b), "line two") {
		t.Errorf("download wrote %q (%v)", b, err)
	}
	if left, _ := filepath.Glob(filepath.Join(dir, ".arianet-logs-*")); len(left) != 0 {
		t.Errorf("temporary files left: %v", left)
	}
}

func TestPaaSGapsRefusals(t *testing.T) {
	newPaaSFake(t)
	for _, args := range [][]string{
		{"env", "set", "--app", "shop", "A=1", "--scope", "deploy"},
		{"env-groups", "set", "shared", "A=1", "--scope", "x"},
		{"registry", "add", "ghcr", "--host", "ghcr.io", "--username", "acme"},
		{"registry", "add", "ghcr", "--username", "acme", "--token", "t"},
		{"services", "update", "web", "--app", "shop", "--no-autoscale", "--autoscale-cpu", "70"},
		{"drains", "add", "--app", "shop", "--name", "dd", "--kind", "ftp", "--url", "ftp://x"},
		{"drains", "add", "--app", "shop", "--name", "dd", "--kind", "http"},
		{"drains", "add", "--app", "shop", "--name", "dd", "--kind", "http", "--url", "https://x", "--header", "novalue"},
		{"drains", "update", "dd", "--app", "shop"},
		{"logs", "retention", "--app", "shop", "--days", "14", "--yes"},
		{"drains", "update", "dd", "--app", "shop", "--service", "web", "--all-services"},
		{"logs", "download", "--app", "shop", "--since", "yesterday"},
	} {
		if err := paasRunErr(newPaaSCmd(), args...); err == nil {
			t.Errorf("%s must fail", strings.Join(args, " "))
		}
	}
}

func paasRunErr(cmd *cobra.Command, args ...string) error {
	cmd.SetArgs(args)
	cmd.SetOut(io.Discard)
	cmd.SetErr(io.Discard)
	return cmd.Execute()
}
