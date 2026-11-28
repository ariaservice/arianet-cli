package commands

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"reflect"
	"sort"
	"strconv"
	"strings"

	"github.com/ariaservice/arianet-cli/internal/api"
	"github.com/ariaservice/arianet-cli/internal/printer"
	toml "github.com/pelletier/go-toml/v2"
	"github.com/spf13/cobra"
)

// push: what a production deployment from git does to the backend
// (arianet-infra-tasks#1373, baas-service docs/git.md), from a local
// directory: arianet/migrations (as db push), arianet/config.toml (diffed
// here against the project and applied through the console's own
// endpoints: the service has no config-apply endpoint) and
// arianet/functions (as functions deploy, with the file's settings).

// maxConfigBytes is the largest config file (the service's limit).
const maxConfigBytes = 256 << 10

// baasConfig is arianet/config.toml: what it names; nil or empty is "leave it".
type baasConfig struct {
	Auth      *authConfig
	Buckets   []bucketConfig
	Cron      []cronConfig
	Functions map[string]functionConfig
}

type authConfig struct {
	SiteURL          *string
	RedirectURLs     *[]string
	EmailEnabled     *bool
	PhoneEnabled     *bool
	AnonymousEnabled *bool
	DisableSignup    *bool
	Providers        map[string]providerConfig
}

type providerConfig struct {
	Enabled  *bool
	ClientID *string
}

type bucketConfig struct {
	Name             string
	Public           bool
	FileSizeLimit    *int64
	AllowedMimeTypes []string
}

type cronHTTP struct {
	URL       string            `json:"url"`
	Method    string            `json:"method"`
	Headers   map[string]string `json:"headers"`
	Body      string            `json:"body"`
	TimeoutMS int64             `json:"timeout_ms"`
}

type cronConfig struct {
	Name     string
	Schedule string
	SQL      string
	HTTP     *cronHTTP
	Enabled  bool
}

type functionConfig struct {
	VerifyJWT  *bool
	Entrypoint string
}

func configErr(format string, args ...any) error {
	return fmt.Errorf("config.toml: "+format, args...)
}

// tomlTable reads one table strictly: a key it was not asked for is an error.
type tomlTable struct {
	path string
	t    map[string]any
	seen map[string]bool
	err  error
}

func newTOMLTable(path string, v any) *tomlTable {
	r := &tomlTable{path: path, seen: map[string]bool{}}
	t, ok := v.(map[string]any)
	if !ok && v != nil {
		r.err = configErr("%s must be a table", path)
	}
	r.t = t
	return r
}

func (r *tomlTable) name(k string) string {
	if r.path == "" {
		return k
	}
	return r.path + "." + k
}

func (r *tomlTable) get(k string) (any, bool) {
	r.seen[k] = true
	v, ok := r.t[k]
	return v, ok && r.err == nil
}

func (r *tomlTable) str(k string) *string {
	v, ok := r.get(k)
	if !ok {
		return nil
	}
	s, ok := v.(string)
	if !ok {
		r.err = configErr("%s must be a string", r.name(k))
		return nil
	}
	return &s
}

func (r *tomlTable) boolean(k string) *bool {
	v, ok := r.get(k)
	if !ok {
		return nil
	}
	b, ok := v.(bool)
	if !ok {
		r.err = configErr("%s must be true or false", r.name(k))
		return nil
	}
	return &b
}

func (r *tomlTable) integer(k string) *int64 {
	v, ok := r.get(k)
	if !ok {
		return nil
	}
	n, ok := v.(int64)
	if !ok {
		r.err = configErr("%s must be a whole number", r.name(k))
		return nil
	}
	return &n
}

func (r *tomlTable) strings(k string) *[]string {
	v, ok := r.get(k)
	if !ok {
		return nil
	}
	list, ok := v.([]any)
	out := make([]string, 0, len(list))
	for _, e := range list {
		s, isStr := e.(string)
		ok = ok && isStr
		out = append(out, s)
	}
	if !ok {
		r.err = configErr("%s must be an array of strings", r.name(k))
		return nil
	}
	return &out
}

func (r *tomlTable) table(k string) *tomlTable {
	v, _ := r.get(k)
	sub := newTOMLTable(r.name(k), v)
	if r.err != nil {
		sub.err = r.err
	}
	return sub
}

// tables is a table of named tables, in name order.
func (r *tomlTable) tables(k string) (map[string]*tomlTable, []string) {
	out := map[string]*tomlTable{}
	v, ok := r.get(k)
	if !ok {
		return out, nil
	}
	t, ok := v.(map[string]any)
	if !ok {
		r.err = configErr("%s must be a table", r.name(k))
		return out, nil
	}
	names := make([]string, 0, len(t))
	for name, sub := range t {
		names = append(names, name)
		out[name] = newTOMLTable(r.name(k)+"."+name, sub)
	}
	sort.Strings(names)
	return out, names
}

// done is the first error, or the unknown keys.
func (r *tomlTable) done() error {
	if r.err != nil {
		return r.err
	}
	var unknown []string
	for k := range r.t {
		if !r.seen[k] {
			unknown = append(unknown, r.name(k))
		}
	}
	if len(unknown) > 0 {
		sort.Strings(unknown)
		return configErr("unknown setting %s", strings.Join(unknown, ", "))
	}
	return nil
}

func validBucketName(name string) bool {
	if name == "" || len(name) > 63 || name[0] == '_' || name[0] == '.' {
		return false
	}
	return strings.Trim(name, "abcdefghijklmnopqrstuvwxyz0123456789._-") == ""
}

// parseBaaSConfig reads and checks a config file: the subset of docs/git.md
// ([auth] with [auth.providers.<name>], [storage.buckets.<name>],
// [cron.<name>] with sql or http, [functions.<name>]).
func parseBaaSConfig(src []byte) (*baasConfig, error) {
	if len(src) > maxConfigBytes {
		return nil, configErr("the file is larger than %d bytes", maxConfigBytes)
	}
	tree := map[string]any{}
	if err := toml.Unmarshal(src, &tree); err != nil {
		var de *toml.DecodeError
		if errors.As(err, &de) {
			row, col := de.Position()
			return nil, configErr("line %d, column %d: %v", row, col, err)
		}
		return nil, configErr("%v", err)
	}
	root := newTOMLTable("", tree)
	cfg := &baasConfig{Functions: map[string]functionConfig{}}

	if _, ok := tree["auth"]; ok {
		a := root.table("auth")
		cfg.Auth = &authConfig{SiteURL: a.str("site_url"), RedirectURLs: a.strings("redirect_urls"), EmailEnabled: a.boolean("email_enabled"),
			PhoneEnabled: a.boolean("phone_enabled"), AnonymousEnabled: a.boolean("anonymous_enabled"), DisableSignup: a.boolean("disable_signup"),
			Providers: map[string]providerConfig{}}
		providers, names := a.tables("providers")
		for _, name := range names {
			pr := providers[name]
			if pr.t["secret"] != nil || pr.t["client_secret"] != nil {
				return nil, configErr("auth.providers.%s: secrets never go in the repository; set them with arianet baas auth providers set --secret-file", name)
			}
			cfg.Auth.Providers[name] = providerConfig{Enabled: pr.boolean("enabled"), ClientID: pr.str("client_id")}
			if err := pr.done(); err != nil {
				return nil, err
			}
		}
		if err := a.done(); err != nil {
			return nil, err
		}
	}
	if _, ok := tree["storage"]; ok {
		st := root.table("storage")
		buckets, names := st.tables("buckets")
		for _, name := range names {
			b := buckets[name]
			bc := bucketConfig{Name: name, FileSizeLimit: b.integer("file_size_limit")}
			if v := b.boolean("public"); v != nil {
				bc.Public = *v
			}
			if v := b.strings("allowed_mime_types"); v != nil {
				bc.AllowedMimeTypes = *v
			}
			if err := b.done(); err != nil {
				return nil, err
			}
			if !validBucketName(name) {
				return nil, configErr("storage.buckets.%s: a bucket name is 1-63 lowercase letters, digits, dots, dashes or underscores, not starting with _", name)
			}
			if bc.FileSizeLimit != nil && *bc.FileSizeLimit < 0 {
				return nil, configErr("storage.buckets.%s.file_size_limit must not be negative", name)
			}
			cfg.Buckets = append(cfg.Buckets, bc)
		}
		if err := st.done(); err != nil {
			return nil, err
		}
	}
	if _, ok := tree["cron"]; ok {
		jobs, names := root.tables("cron")
		for _, name := range names {
			j := jobs[name]
			cc := cronConfig{Name: name, Enabled: true}
			if v := j.str("schedule"); v != nil {
				cc.Schedule = *v
			}
			if v := j.str("sql"); v != nil {
				cc.SQL = *v
			}
			if v := j.boolean("enabled"); v != nil {
				cc.Enabled = *v
			}
			if _, ok := j.t["http"]; ok {
				h := j.table("http")
				cc.HTTP = &cronHTTP{Headers: map[string]string{}}
				if v := h.str("url"); v != nil {
					cc.HTTP.URL = *v
				}
				if v := h.str("method"); v != nil {
					cc.HTTP.Method = *v
				}
				if v := h.str("body"); v != nil {
					cc.HTTP.Body = *v
				}
				if v := h.integer("timeout_ms"); v != nil {
					cc.HTTP.TimeoutMS = *v
				}
				if raw, ok := h.get("headers"); ok {
					t, ok := raw.(map[string]any)
					if !ok {
						return nil, configErr("cron.%s.http.headers must be a table of strings", name)
					}
					for k, v := range t {
						s, ok := v.(string)
						if !ok {
							return nil, configErr("cron.%s.http.headers.%s must be a string", name, k)
						}
						cc.HTTP.Headers[k] = s
					}
				}
				if err := h.done(); err != nil {
					return nil, err
				}
			}
			if err := j.done(); err != nil {
				return nil, err
			}
			switch {
			case cc.Schedule == "":
				return nil, configErr("cron.%s.schedule is required", name)
			case (cc.SQL == "") == (cc.HTTP == nil):
				return nil, configErr("cron.%s needs exactly one of sql or [cron.%s.http]", name, name)
			}
			cfg.Cron = append(cfg.Cron, cc)
		}
	}
	if _, ok := tree["functions"]; ok {
		fns, names := root.tables("functions")
		for _, name := range names {
			f := fns[name]
			fc := functionConfig{VerifyJWT: f.boolean("verify_jwt")}
			if v := f.str("entrypoint"); v != nil {
				fc.Entrypoint = *v
			}
			if err := f.done(); err != nil {
				return nil, err
			}
			if validateFunctionName(name) != nil {
				return nil, configErr("functions.%s: not a function name", name)
			}
			cfg.Functions[name] = fc
		}
	}
	root.get("project_id")
	if err := root.done(); err != nil {
		return nil, err
	}
	return cfg, nil
}

// ─── the differences ─────────────────────────────────────────────────────────

// configChange is one difference between the file and the project, and
// the request that applies it.
type configChange struct {
	Section string   `json:"section"` // auth, bucket or cron
	Name    string   `json:"name"`
	Action  string   `json:"action"` // create, update or unchanged
	Fields  []string `json:"fields,omitempty"`
	method  string
	path    string
	body    any
}

func asStrings(v any) []string {
	list, _ := v.([]any)
	out := make([]string, 0, len(list))
	for _, e := range list {
		out = append(out, fmt.Sprint(e))
	}
	return out
}

func asInt(v any) (int64, bool) {
	switch n := v.(type) {
	case json.Number:
		i, err := n.Int64()
		return i, err == nil
	case float64:
		return int64(n), true
	}
	return 0, false
}

func sameStrings(a, b []string) bool {
	if len(a) != len(b) {
		return false
	}
	for i := range a {
		if a[i] != b[i] {
			return false
		}
	}
	return true
}

func sameSet(a, b []string) bool {
	x, y := append([]string(nil), a...), append([]string(nil), b...)
	sort.Strings(x)
	sort.Strings(y)
	return sameStrings(x, y)
}

// diffAuth compares [auth] with the project's settings (GET auth/settings data).
func diffAuth(id string, cur map[string]any, want *authConfig) (configChange, error) {
	c := configChange{Section: "auth", Name: "settings", Action: "unchanged"}
	if want == nil {
		return c, nil
	}
	patch := map[string]any{}
	set := func(field string, differs bool, v any) {
		if differs {
			patch[field] = v
			c.Fields = append(c.Fields, field)
		}
	}
	if want.SiteURL != nil {
		set("site_url", *want.SiteURL != str(cur["site_url"]), *want.SiteURL)
	}
	if want.RedirectURLs != nil {
		set("redirect_allowlist", !sameStrings(*want.RedirectURLs, asStrings(cur["redirect_allowlist"])), *want.RedirectURLs)
	}
	for _, b := range []struct {
		field string
		want  *bool
	}{{"email_enabled", want.EmailEnabled}, {"phone_enabled", want.PhoneEnabled},
		{"anonymous_enabled", want.AnonymousEnabled}, {"disable_signup", want.DisableSignup}} {
		if b.want != nil {
			curB, _ := cur[b.field].(bool)
			set(b.field, *b.want != curB, *b.want)
		}
	}
	if len(want.Providers) > 0 {
		all, _ := cur["providers"].(map[string]any)
		providers := map[string]any{}
		names := make([]string, 0, len(want.Providers))
		for name := range want.Providers {
			names = append(names, name)
		}
		sort.Strings(names)
		for _, name := range names {
			w := want.Providers[name]
			pc, _ := all[name].(map[string]any)
			next := map[string]any{}
			for k, v := range pc {
				next[k] = v
			}
			if w.Enabled != nil {
				next["enabled"] = *w.Enabled
			}
			if w.ClientID != nil {
				next["client_id"] = *w.ClientID
			}
			if reflect.DeepEqual(next, pc) || (pc == nil && w.Enabled != nil && !*w.Enabled && w.ClientID == nil) {
				continue
			}
			if on, _ := next["enabled"].(bool); on && str(next["client_id"]) == "" {
				return c, configErr("auth.providers.%s: set its client_id (here or with arianet baas auth providers set) to turn it on", name)
			}
			providers[name] = next
			c.Fields = append(c.Fields, "providers."+name)
		}
		if len(providers) > 0 {
			patch["providers"] = providers
		}
	}
	if len(patch) > 0 {
		c.Action, c.method, c.path, c.body = "update", http.MethodPut, "/projects/"+id+"/auth/settings", patch
	}
	return c, nil
}

func bucketBody(b bucketConfig) map[string]any {
	body := map[string]any{"public": b.Public}
	if b.FileSizeLimit != nil {
		body["file_size_limit"] = *b.FileSizeLimit
	}
	if b.AllowedMimeTypes != nil {
		body["allowed_mime_types"] = b.AllowedMimeTypes
	}
	return body
}

// diffBuckets compares [storage.buckets] with the project's buckets.
func diffBuckets(id string, cur []map[string]any, want []bucketConfig) []configChange {
	byName := map[string]map[string]any{}
	for _, b := range cur {
		byName[str(b["name"])] = b
	}
	out := []configChange{}
	for _, w := range want {
		c := configChange{Section: "bucket", Name: w.Name, Action: "unchanged"}
		b, ok := byName[w.Name]
		if !ok {
			body := bucketBody(w)
			body["name"] = w.Name
			c.Action, c.method, c.path, c.body = "create", http.MethodPost, "/projects/"+id+"/storage/buckets", body
			out = append(out, c)
			continue
		}
		if pub, _ := b["public"].(bool); pub != w.Public {
			c.Fields = append(c.Fields, "public")
		}
		if w.FileSizeLimit != nil {
			if n, ok := asInt(b["file_size_limit"]); !ok || n != *w.FileSizeLimit {
				c.Fields = append(c.Fields, "file_size_limit")
			}
		}
		if w.AllowedMimeTypes != nil && !sameSet(w.AllowedMimeTypes, asStrings(b["allowed_mime_types"])) {
			c.Fields = append(c.Fields, "allowed_mime_types")
		}
		if len(c.Fields) > 0 {
			c.Action, c.method, c.path, c.body = "update", http.MethodPut, "/projects/"+id+"/storage/buckets/"+url.PathEscape(w.Name), bucketBody(w)
		}
		out = append(out, c)
	}
	return out
}

// normalized is the job's HTTP call as the service stores it.
func (h cronHTTP) normalized() cronHTTP {
	h.Method = strings.ToUpper(strings.TrimSpace(h.Method))
	if h.Method == "" {
		h.Method = http.MethodPost
	}
	h.URL = strings.TrimSpace(h.URL)
	if h.Headers == nil {
		h.Headers = map[string]string{}
	}
	if h.TimeoutMS == 0 {
		h.TimeoutMS = 5000
	}
	return h
}

func (c cronConfig) input() map[string]any {
	in := map[string]any{"name": c.Name, "schedule": c.Schedule, "enabled": c.Enabled}
	if c.HTTP != nil {
		in["kind"], in["http"] = "http", c.HTTP.normalized()
	} else {
		in["kind"], in["sql"] = "sql", c.SQL
	}
	return in
}

// diffCron compares [cron] with the project's jobs, by name.
func diffCron(id string, cur []map[string]any, want []cronConfig) []configChange {
	byName := map[string]map[string]any{}
	for _, j := range cur {
		byName[str(j["name"])] = j
	}
	out := []configChange{}
	for _, w := range want {
		c := configChange{Section: "cron", Name: w.Name, Action: "unchanged"}
		j, ok := byName[w.Name]
		if !ok {
			c.Action, c.method, c.path, c.body = "create", http.MethodPost, "/projects/"+id+"/cron/jobs", w.input()
			out = append(out, c)
			continue
		}
		kind := "sql"
		if w.HTTP != nil {
			kind = "http"
		}
		if strings.Join(strings.Fields(w.Schedule), " ") != strings.Join(strings.Fields(str(j["schedule"])), " ") {
			c.Fields = append(c.Fields, "schedule")
		}
		if str(j["kind"]) != kind {
			c.Fields = append(c.Fields, "kind")
		}
		if kind == "sql" && str(j["sql"]) != w.SQL {
			c.Fields = append(c.Fields, "sql")
		}
		if kind == "http" {
			var curHTTP cronHTTP
			raw, _ := json.Marshal(j["http"])
			_ = json.Unmarshal(raw, &curHTTP)
			if !reflect.DeepEqual(curHTTP.normalized(), w.HTTP.normalized()) {
				c.Fields = append(c.Fields, "http")
			}
		}
		if en, _ := j["enabled"].(bool); en != w.Enabled {
			c.Fields = append(c.Fields, "enabled")
		}
		if len(c.Fields) > 0 {
			c.Action, c.method, c.path, c.body = "update", http.MethodPut, "/projects/"+id+"/cron/jobs/"+cell(j["id"]), w.input()
		}
		out = append(out, c)
	}
	return out
}

// planConfig reads what the file names from the project and returns every
// difference, in the order they are applied (auth, buckets, cron).
func planConfig(cc *api.CloudClient, id string, cfgFile *baasConfig) ([]configChange, error) {
	var changes []configChange
	get := func(path string) (any, error) {
		var out struct {
			Data any `json:"data"`
		}
		if err := cc.Get(path, nil, &out); err != nil {
			return nil, err
		}
		return out.Data, nil
	}
	if cfgFile.Auth != nil {
		data, err := get("/projects/" + id + "/auth/settings")
		if err != nil {
			return nil, err
		}
		cur, _ := data.(map[string]any)
		c, err := diffAuth(id, cur, cfgFile.Auth)
		if err != nil {
			return nil, err
		}
		changes = append(changes, c)
	}
	if len(cfgFile.Buckets) > 0 {
		data, err := get("/projects/" + id + "/storage/buckets")
		if err != nil {
			return nil, err
		}
		changes = append(changes, diffBuckets(id, itemsOf(data), cfgFile.Buckets)...)
	}
	if len(cfgFile.Cron) > 0 {
		data, err := get("/projects/" + id + "/cron/jobs")
		if err != nil {
			return nil, err
		}
		changes = append(changes, diffCron(id, itemsOf(data), cfgFile.Cron)...)
	}
	return changes, nil
}

func printConfigChanges(changes []configChange) {
	rows := make([][]string, 0, len(changes))
	for _, c := range changes {
		fields := strings.Join(c.Fields, ", ")
		if fields == "" {
			fields = "-"
		}
		rows = append(rows, []string{c.Section, c.Name, c.Action, fields})
	}
	if len(rows) > 0 {
		printer.New(cfg.Output).Table([]string{"Section", "Name", "Action", "Fields"}, rows)
	}
}

// ─── the command ─────────────────────────────────────────────────────────────

func (p *product) baasPushCmd() *cobra.Command {
	var dir, configPath, migrationsDir, functionsDir string
	var dryRun, skipMigrations, skipConfig, skipFunctions bool
	cmd := &cobra.Command{
		Use:   "push [project-id]",
		Short: "Apply the backend of a directory: migrations, config.toml and functions (what a git deploy does)",
		Long: `Apply the backend kept in a directory to the project, in the order a production deployment
from git applies it:

  1. arianet/migrations/*.sql    the files not applied yet, in name order, in one transaction (db push)
  2. arianet/config.toml         every setting it names is compared with the project and only the
                                 differences are applied; nothing it does not name is changed or deleted
  3. arianet/functions/<name>/   every function folder deployed (functions deploy), with the file's
                                 [functions.<name>] verify_jwt and entrypoint

Everything is checked before anything is applied: the config file is parsed and the function
bundles are built first. The site is not part of push: deploy it with arianet baas sites deploy.

config.toml supports the same subset as git deploys:
  [auth]                      site_url, redirect_urls, email_enabled, phone_enabled,
                              anonymous_enabled, disable_signup
  [auth.providers.<name>]     enabled, client_id (secrets never go in the file)
  [storage.buckets.<name>]    public, file_size_limit, allowed_mime_types
  [cron.<name>]               schedule, enabled, and sql = "..." or http = {url, method, headers,
                              body, timeout_ms}
  [functions.<name>]          verify_jwt, entrypoint
An unknown key is refused. The differences are computed and applied here, through the same
requests as auth settings set, storage buckets create/update and cron create/update. Unlike a
git deploy, a failure part way does not undo the steps before it (migrations are still one
transaction).

Scopes: baas:sql:execute (migrations, Cron), baas:projects:manage (auth settings),
baas:storage:manage (buckets), baas:functions:manage (functions).`,
		Example: `  arianet baas push --dry-run       # what would change
  arianet baas push
  arianet baas push 12 --dir apps/shop --skip-functions`,
		Args: projectArgsRange(0, 0),
		RunE: func(cmd *cobra.Command, args []string) error {
			args, err := withProject(args, 0, 0)
			if err != nil {
				return err
			}
			id := args[0]
			resolve := func(flag, v string) string {
				if cmd.Flags().Changed(flag) || filepath.IsAbs(v) {
					return v
				}
				return filepath.Join(dir, v)
			}
			cfgPath, migDir, fnDir := resolve("config", configPath), resolve("migrations-dir", migrationsDir), resolve("functions-dir", functionsDir)

			// The checks: nothing is applied when one fails.
			var cfgFile *baasConfig
			if !skipConfig {
				src, err := os.ReadFile(cfgPath)
				switch {
				case errors.Is(err, fs.ErrNotExist):
					printer.Info(fmt.Sprintf("No %s: no settings to apply.", cfgPath))
				case err != nil:
					return err
				default:
					if cfgFile, err = parseBaaSConfig(src); err != nil {
						return err
					}
				}
			}
			var fnNames []string
			if !skipFunctions {
				if isDir(fnDir) {
					if fnNames, err = functionFolders(fnDir); err != nil {
						return err
					}
				} else {
					printer.Info(fmt.Sprintf("No %s: no functions to deploy.", fnDir))
				}
			}
			if cfgFile != nil {
				for name := range cfgFile.Functions {
					if !isDir(filepath.Join(fnDir, name)) {
						fmt.Fprintf(os.Stderr, "Warning: config.toml sets functions.%s, but %s has no such folder; it is left as it is.\n", name, fnDir)
					}
				}
			}
			cc := p.client()
			if cc == nil {
				return nil
			}
			var bundles []*functionBundle
			if len(fnNames) > 0 {
				var list struct {
					Limits struct {
						BundleBytes int64 `json:"bundle_bytes"`
					} `json:"limits"`
				}
				if err := cc.Get("/projects/"+id+"/functions", nil, &list); err != nil {
					handleAPIError(err)
					return nil
				}
				for _, n := range fnNames {
					var entry string
					if cfgFile != nil {
						entry = cfgFile.Functions[n].Entrypoint
					}
					b, err := buildFunctionBundleFrom(fnDir, n, entry, list.Limits.BundleBytes)
					if err != nil {
						return err
					}
					bundles = append(bundles, b)
				}
			}

			// 1. Migrations, through db push.
			if !skipMigrations {
				if isDir(migDir) {
					printer.Info("Migrations (" + migDir + ")")
					push := p.baasDBPushCmd()
					_ = push.Flags().Set("dir", migDir)
					if dryRun {
						_ = push.Flags().Set("dry-run", "true")
					}
					if err := push.RunE(push, []string{id}); err != nil {
						return err
					}
				} else {
					printer.Info(fmt.Sprintf("No %s: no migrations to apply.", migDir))
				}
			}

			// 2. The config's differences.
			if cfgFile != nil {
				printer.Info("Config (" + cfgPath + ")")
				changes, err := planConfig(cc, id, cfgFile)
				if err != nil {
					return siteErr(err)
				}
				printConfigChanges(changes)
				if !dryRun {
					applied := 0
					for _, c := range changes {
						if c.method == "" {
							continue
						}
						var raw json.RawMessage
						switch c.method {
						case http.MethodPost:
							err = cc.Post(c.path, c.body, &raw)
						default:
							err = cc.Put(c.path, c.body, &raw)
						}
						if err != nil {
							fmt.Fprintf(os.Stderr, "Applying %s %s failed (%d change(s) before it were applied).\n", c.Section, printer.CleanLine(c.Name), applied)
							handleSQLError(err)
							return nil
						}
						applied++
					}
					printer.Success(fmt.Sprintf("Applied %d config change(s).", applied))
				}
			}

			// 3. Functions.
			for i, b := range bundles {
				n := fnNames[i]
				q := url.Values{"entrypoint": {b.Entrypoint}}
				if cfgFile != nil {
					if v := cfgFile.Functions[n].VerifyJWT; v != nil {
						q.Set("verify_jwt", strconv.FormatBool(*v))
					}
				}
				if dryRun {
					printer.Info(fmt.Sprintf("Would deploy function %s (%d files, %d bytes)", n, len(b.Files), len(b.Zip)))
					continue
				}
				var raw json.RawMessage
				if err := cc.Upload(http.MethodPost, functionPath(id, n)+"/deploy", q, bytes.NewReader(b.Zip), int64(len(b.Zip)), "application/zip", &raw); err != nil {
					fmt.Fprintf(os.Stderr, "Deploying %s failed (%d function(s) before it were deployed).\n", n, i)
					handleAPIError(err)
					return nil
				}
				var out struct {
					Data map[string]any `json:"data"`
				}
				_ = json.Unmarshal(raw, &out)
				printer.Success(fmt.Sprintf("Deployed %s version %s: %s", n, cell(out.Data["version"]), cell(out.Data["url"])))
			}
			if dryRun {
				printer.Info("Dry run: nothing was changed.")
			}
			return nil
		},
	}
	cmd.Flags().StringVar(&dir, "dir", ".", "the app's directory (the paths below are relative to it)")
	cmd.Flags().StringVar(&configPath, "config", filepath.Join(baasProjectDir, "config.toml"), "the config file")
	cmd.Flags().StringVar(&migrationsDir, "migrations-dir", baasMigrationsDir, "the migrations directory")
	cmd.Flags().StringVar(&functionsDir, "functions-dir", defaultFunctionsDir, "the functions directory")
	cmd.Flags().BoolVar(&dryRun, "dry-run", false, "show what would change; change nothing")
	cmd.Flags().BoolVar(&skipMigrations, "skip-migrations", false, "leave the migrations out")
	cmd.Flags().BoolVar(&skipConfig, "skip-config", false, "leave config.toml out")
	cmd.Flags().BoolVar(&skipFunctions, "skip-functions", false, "leave the functions out")
	return cmd
}
