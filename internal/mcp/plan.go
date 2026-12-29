package mcp

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"fmt"
	"net/url"
	"regexp"
	"sort"
	"strings"
	"sync"

	"github.com/ariaservice/arianet-cli/internal/mcp/analyze"
	"github.com/ariaservice/arianet-cli/pkg/mcp/catalog"
)

// Plan is what plan proposes and deploy runs.
type Plan struct {
	ID       string `json:"plan_id"`
	Root     string `json:"root"`
	Name     string `json:"name"`
	Location string `json:"location"`
	Region   string `json:"baas_region,omitempty"`
	Steps    []Step `json:"steps"`
	// Monthly is the estimated monthly cost of what has a known price.
	Monthly      float64  `json:"estimated_monthly"`
	Currency     string   `json:"currency,omitempty"`
	Alternatives []string `json:"alternatives,omitempty"`
	Notes        []string `json:"notes,omitempty"`

	analysis *analyze.Report
	mu       sync.Mutex
}

// Step is one action of a plan.
type Step struct {
	ID        string         `json:"id"`
	Kind      string         `json:"kind"`
	Title     string         `json:"title"`
	Product   string         `json:"product,omitempty"`
	Class     string         `json:"class"`
	Component string         `json:"component,omitempty"`
	Monthly   *float64       `json:"monthly,omitempty"`
	PriceNote string         `json:"price,omitempty"`
	Params    map[string]any `json:"params,omitempty"`
	Status    string         `json:"status"` // pending | done | failed | manual | waiting
	Result    map[string]any `json:"result,omitempty"`
	Error     string         `json:"error,omitempty"`
}

// Step kinds.
const (
	stepBaaSProject = "baas_project"
	stepAppConfig   = "app_config"
	stepSite        = "site"
	stepSiteDeploy  = "site_deploy"
	stepMigrations  = "migrations"
	stepServer      = "server"
	stepManifest    = "manifest"
	stepManual      = "manual"
)

type planStore struct {
	mu    sync.Mutex
	plans map[string]*Plan
}

func newPlanStore() *planStore { return &planStore{plans: map[string]*Plan{}} }

func (ps *planStore) put(p *Plan) {
	ps.mu.Lock()
	defer ps.mu.Unlock()
	ps.plans[p.ID] = p
}

func (ps *planStore) get(id string) *Plan {
	ps.mu.Lock()
	defer ps.mu.Unlock()
	return ps.plans[id]
}

var (
	nameChars = regexp.MustCompile(`[^a-z0-9-]+`)
	dashes    = regexp.MustCompile(`-+`)
)

// slug is a DNS label made of name: lower case letters, digits and dashes.
func slug(name string, maxLen int) string {
	s := strings.ToLower(strings.TrimPrefix(name, "@"))
	s = strings.ReplaceAll(s, "/", "-")
	s = dashes.ReplaceAllString(nameChars.ReplaceAllString(s, "-"), "-")
	s = strings.Trim(s, "-")
	if len(s) > maxLen {
		s = strings.Trim(s[:maxLen], "-")
	}
	for len(s) < 3 {
		s += "app"
		s = s[:min(len(s), maxLen)]
	}
	return s
}

func (s *Server) runPlan(ctx context.Context, args map[string]any) *ToolResult {
	dir := s.projectDir(args)
	rep, err := analyze.Analyze(dir)
	if err != nil {
		return errorResult("plan: " + err.Error())
	}
	name, _ := args["name"].(string)
	if name == "" {
		name = rep.Name
	}
	location, _ := args["location"].(string)
	if location == "" {
		location = "iran"
	}
	if location != "iran" && location != "europe" {
		return errorResult("location must be iran or europe.")
	}
	region, _ := args["baas_region"].(string)
	b := make([]byte, 6)
	_, _ = rand.Read(b)
	p := &Plan{ID: "plan_" + hex.EncodeToString(b), Root: dir, Name: slug(name, 40), Location: location, Region: region, analysis: rep}

	existing, _ := ReadManifest(dir)
	if existing != nil {
		p.Notes = append(p.Notes, ManifestFile+" exists: resources it lists are reused, not created again.")
	}

	// What goes where.
	ssrOn, _ := args["ssr"].(string)
	var sites, servers, mobiles []analyze.Component
	for _, c := range rep.Components {
		switch {
		case c.Kind == "mobile":
			mobiles = append(mobiles, c)
		case c.Kind == "static" || (c.Kind == "frontend" && (c.Rendering == "spa" || c.Rendering == "static")):
			sites = append(sites, c)
		case c.Kind == "frontend" && c.Rendering == "ssr" && ssrOn == "baas" && sitePresetFor(c) != "":
			// A BaaS site with its own Node.js server (runtime node, #5796).
			sites = append(sites, c)
			p.Notes = append(p.Notes, fmt.Sprintf("%s (%s) renders on a server: it runs as a BaaS site server (runtime node, preset %s); "+
				"the BaaS plan must include site servers.", c.Path, c.Framework, sitePresetFor(c)))
		case c.Kind == "frontend" && c.Rendering == "ssr":
			servers = append(servers, c)
			note := fmt.Sprintf("%s (%s) renders on a server: it runs on the server below.", c.Path, c.Framework)
			if sitePresetFor(c) != "" {
				note += " On a BaaS plan with site servers it can run as a BaaS site instead: plan again with ssr baas."
			}
			p.Notes = append(p.Notes, note)
		case c.Kind == "backend":
			servers = append(servers, c)
		}
	}
	// SQL migrations go to a BaaS database when they are the BaaS project's
	// (arianet/migrations) or when no server of the app owns a database.
	sqlMigrations := ""
	for _, m := range rep.Migrations {
		if m.SQL && (len(servers) == 0 || m.Path == "arianet/migrations" || strings.HasSuffix(m.Path, "/arianet/migrations")) {
			sqlMigrations = m.Path
			break
		}
	}
	for _, m := range rep.Migrations {
		if !m.SQL && len(servers) == 0 {
			p.Notes = append(p.Notes, fmt.Sprintf("%s holds %s migrations (not plain SQL): run them against the BaaS database with your tool, using the connection string from baas_revealProjectKey (database).", m.Path, m.Tool))
		}
	}
	// A backend on a server brings its own data and auth; BaaS is planned
	// for what has no server: browser and mobile apps, functions, or a data
	// layer an app without a backend needs.
	needs := rep.Needs
	needBaaS := len(sites) > 0 || len(mobiles) > 0 || needs.Functions || sqlMigrations != "" ||
		(len(servers) == 0 && (needs.Database || needs.Auth || needs.Storage || needs.Realtime || needs.SMS))
	if len(servers) > 0 && len(rep.Databases) > 0 {
		p.Notes = append(p.Notes, "The compose file runs its own "+strings.Join(rep.Databases, ", ")+"; it keeps running on the server. A BaaS project can replace it (managed Postgres, backups) if you prefer.")
	}

	if needBaaS {
		s.planBaaS(ctx, p, args, existing)
		for _, c := range append(append([]analyze.Component{}, sites...), mobiles...) {
			p.Steps = append(p.Steps, Step{
				ID: "config:" + c.Path, Kind: stepAppConfig, Class: catalog.ClassWrite, Component: c.Path, Status: "pending",
				Title: fmt.Sprintf("Write the BaaS endpoint and anon key into %s as %s (%s); never a service key",
					joinPath(c.Path, envTargetFor(c).File), strings.Join(envNames(envTargetFor(c)), ", "), firstNonEmptyStr(c.Framework, c.Kind)),
				Params: map[string]any{"component": c},
			})
		}
		for _, c := range sites {
			site := slug(p.Name+"-"+lastPart(c.Path, p.Name), 40)
			if c.Path == "." {
				site = slug(p.Name, 40)
			}
			if preset := sitePresetFor(c); c.Rendering == "ssr" && preset != "" {
				p.Steps = append(p.Steps, Step{
					ID: "site:" + c.Path, Kind: stepSite, Product: "baas", Class: catalog.ClassWrite, Component: c.Path, Status: "pending",
					Title:     fmt.Sprintf("Create the site %s for %s (%s, its own Node.js server: runtime node)", site, c.Path, c.Framework),
					PriceNote: "needs a BaaS plan with site servers (requests and compute are metered beyond the plan's limits)",
					Params:    map[string]any{"name": site, "runtime": "node"},
				})
				p.Steps = append(p.Steps, Step{
					ID: "deploy:" + c.Path, Kind: stepSiteDeploy, Product: "baas", Class: catalog.ClassWrite, Component: c.Path, Status: "pending",
					Title: fmt.Sprintf("Upload the server build of %s (%s) with its static files and make it live (build it first: %s)",
						c.Path, preset, firstNonEmptyStr(c.Build, "no build step")),
					Params: map[string]any{"name": site, "output": c.Path, "build": c.Build, "server_preset": preset},
				})
				continue
			}
			p.Steps = append(p.Steps, Step{
				ID: "site:" + c.Path, Kind: stepSite, Product: "baas", Class: catalog.ClassWrite, Component: c.Path, Status: "pending",
				Title:     fmt.Sprintf("Create the site %s for %s (%s, SPA fallback %v)", site, c.Path, firstNonEmptyStr(c.Framework, "static"), c.Rendering == "spa"),
				PriceNote: "included in the BaaS plan (site storage and traffic are metered beyond the plan's limits)",
				Params:    map[string]any{"name": site, "spa_fallback": c.Rendering == "spa"},
			})
			p.Steps = append(p.Steps, Step{
				ID: "deploy:" + c.Path, Kind: stepSiteDeploy, Product: "baas", Class: catalog.ClassWrite, Component: c.Path, Status: "pending",
				Title:  fmt.Sprintf("Upload %s and make it live (build it first: %s)", joinPath(c.Path, c.Output), firstNonEmptyStr(c.Build, "no build step")),
				Params: map[string]any{"name": site, "output": joinPath(c.Path, c.Output), "build": c.Build},
			})
		}
		if sqlMigrations != "" {
			p.Steps = append(p.Steps, Step{
				ID: "migrations", Kind: stepMigrations, Product: "baas", Class: catalog.ClassDestructive, Status: "pending",
				Title:  "Apply the SQL migrations in " + sqlMigrations + " to the BaaS database (checked with a dry run first)",
				Params: map[string]any{"dir": sqlMigrations},
			})
		}
	}
	if needs.SMS {
		note := "SMS (OTP sign-in, notifications): BaaS Auth sends sign-in codes by SMS; for your own messages use the SMS product (sms_postMessages)."
		if t := s.toolByOperation("sms", "getPrices"); t != nil {
			if pr := s.priceText(ctx, &catalog.Tool{Price: &catalog.PriceRef{Tool: t.Name}}, map[string]any{}); pr != "" {
				note += " Per-message prices " + pr
			}
		}
		p.Steps = append(p.Steps, Step{ID: "sms", Kind: stepManual, Product: "sms", Class: catalog.ClassRead, Status: "manual", Title: note, PriceNote: "per message"})
	}
	if len(servers) > 0 {
		s.planServer(ctx, p, args, servers, rep, existing)
	}
	domains := rep.Domains
	if d, _ := args["domain"].(string); d != "" {
		domains = []string{d}
	}
	for _, d := range domains {
		title := "Domain " + d + ": register or manage it in the panel (Domains); then point it at the app"
		if len(sites) > 0 {
			title += " (a site's custom domain: baas_addProjectDomain on a paid BaaS plan, then the CNAME and TXT records it answers)"
		} else if len(servers) > 0 {
			title += " (an A record to the server's IPv4)"
		}
		p.Steps = append(p.Steps, Step{ID: "domain:" + d, Kind: stepManual, Product: "domains", Class: catalog.ClassRead, Status: "manual", Title: title})
	}
	p.Steps = append(p.Steps, Step{ID: "manifest", Kind: stepManifest, Class: catalog.ClassWrite, Status: "pending",
		Title: "Write " + ManifestFile + " (the app's infrastructure, no secrets) in " + dir})

	if len(p.Steps) == 1 {
		p.Notes = append(p.Notes, "Nothing deployable was found: no frontend, backend, Docker file or mobile app. Point plan at the app's directory.")
	}
	for _, st := range p.Steps {
		if st.Monthly != nil {
			p.Monthly += *st.Monthly
		}
	}
	s.plans.put(p)
	return jsonResult(p, "Nothing was created. Show this plan (steps, prices, estimated monthly total) to the user. "+
		"If they agree, call deploy with plan_id "+p.ID+"; each step that creates or costs something asks for their confirmation again.")
}

// sitePresetFor is the BaaS site server preset of a server-rendered
// frontend (baas-service docs/ssr.md); "" when BaaS cannot run it.
func sitePresetFor(c analyze.Component) string {
	switch c.Framework {
	case "next":
		return "next-server"
	case "nuxt":
		return "nuxt-server"
	case "sveltekit":
		return "sveltekit-node"
	case "astro":
		return "astro-node"
	}
	return ""
}

func (s *Server) planBaaS(ctx context.Context, p *Plan, args map[string]any, existing *Manifest) {
	if existing != nil && existing.BaaS != nil && existing.BaaS.ProjectID > 0 {
		p.Region = firstNonEmptyStr(p.Region, existing.BaaS.Region)
		p.Steps = append(p.Steps, Step{ID: "baas", Kind: stepBaaSProject, Product: "baas", Class: catalog.ClassRead, Status: "done",
			Title:  fmt.Sprintf("Use the existing BaaS project #%d from %s", existing.BaaS.ProjectID, ManifestFile),
			Result: map[string]any{"project_id": existing.BaaS.ProjectID, "endpoint": existing.BaaS.Endpoint, "region": existing.BaaS.Region}})
		return
	}
	want, _ := args["baas_plan"].(string)
	v, err := s.direct(ctx, "baas", p.Region, "GET", "/plans", nil, nil)
	step := Step{ID: "baas", Kind: stepBaaSProject, Product: "baas", Class: catalog.ClassBillable, Status: "pending"}
	var chosen map[string]any
	if err != nil {
		p.Notes = append(p.Notes, "Could not read the BaaS plans: "+err.Error())
	} else {
		plans := list(v)
		sort.SliceStable(plans, func(i, j int) bool {
			a, _, _ := monthlyPrice(plans[i])
			b, _, _ := monthlyPrice(plans[j])
			return a < b
		})
		for _, pl := range plans {
			if want != "" && str(pl["code"]) == want {
				chosen = pl
			}
		}
		if chosen == nil && want == "" {
			for _, pl := range plans {
				if free, _ := pl["free"].(bool); free {
					chosen = pl
					break
				}
			}
			if chosen == nil && len(plans) > 0 {
				chosen = plans[0]
			}
		}
		if want != "" && chosen == nil {
			p.Notes = append(p.Notes, "No BaaS plan "+want+"; choose one of the plans listed by baas_listPlans.")
		}
		var codes []string
		for _, pl := range plans {
			price, cur, ok := monthlyPrice(pl)
			if ok {
				codes = append(codes, fmt.Sprintf("%s %s %s/month", str(pl["code"]), formatMoney(price), cur))
			} else {
				codes = append(codes, str(pl["code"]))
			}
		}
		if len(codes) > 1 {
			p.Alternatives = append(p.Alternatives, "BaaS plans: "+strings.Join(codes, "; "))
		}
	}
	code := want
	if chosen != nil {
		code = str(chosen["code"])
		if price, cur, ok := monthlyPrice(chosen); ok {
			step.Monthly = &price
			p.Currency = firstNonEmptyStr(p.Currency, cur)
			step.PriceNote = fmt.Sprintf("%s %s per month (plan %s); usage beyond the plan's limits is metered", formatMoney(price), cur, code)
			if free, _ := chosen["free"].(bool); free {
				step.PriceNote = "free plan (hard limits); upgrade later with baas_changeProjectPlan"
			}
		}
	}
	if code == "" {
		code = "free"
	}
	step.Title = fmt.Sprintf("Create the BaaS project %s on plan %s (database, auth, storage, functions, sites)", p.Name, code)
	step.Params = map[string]any{"name": p.Name, "plan": code}
	p.Steps = append(p.Steps, step)
}

func (s *Server) planServer(ctx context.Context, p *Plan, args map[string]any, comps []analyze.Component, rep *analyze.Report, existing *Manifest) {
	product, region := "vps", "iran-1"
	other := "cloud"
	if p.Location == "europe" {
		product, region, other = "cloud", "", "vps"
	}
	name := slug(p.Name+"-app", 50)
	var paths []string
	for _, c := range comps {
		paths = append(paths, c.Path)
	}
	if existing != nil {
		if sv := existing.server(name); sv != nil {
			p.Steps = append(p.Steps, Step{ID: "server", Kind: stepServer, Product: sv.Product, Class: catalog.ClassRead, Status: "done",
				Title: fmt.Sprintf("Use the existing %s server #%d (%s) from %s", sv.Product, sv.ID, sv.Name, ManifestFile)})
			return
		}
	}
	minRAM := 1024
	if len(comps) > 1 || len(rep.Databases) > 0 || rep.Docker != nil {
		minRAM = 2048
	}
	wantPlan, _ := asInt(args["server_plan"])
	pick := func(prod, reg string) (map[string]any, string, error) {
		v, err := s.direct(ctx, prod, reg, "GET", "/plans", nil, nil)
		if err != nil {
			return nil, "", err
		}
		var best map[string]any
		bestPrice := -1.0
		dc := ""
		for _, pl := range list(v) {
			id, _ := num(pl["id"])
			if wantPlan > 0 && int(id) != wantPlan {
				continue
			}
			if active, ok := pl["is_active"].(bool); ok && !active {
				continue
			}
			if av, ok := pl["availability"].(map[string]any); ok {
				if a, ok := av["available"].(bool); ok && !a {
					continue
				}
			}
			d := str(pl["datacenter"])
			if dcs, ok := pl["datacenters"].([]any); ok {
				sold := map[string]bool{}
				if so, ok := pl["sold_out_datacenters"].([]any); ok {
					for _, x := range so {
						sold[str(x)] = true
					}
				}
				d = ""
				for _, x := range dcs {
					if !sold[str(x)] {
						d = str(x)
						break
					}
				}
				if d == "" {
					continue
				}
			}
			ram, _ := num(pl["ram_mb"])
			if wantPlan == 0 && int(ram) < minRAM {
				continue
			}
			price, _, ok := monthlyPrice(pl)
			if !ok {
				continue
			}
			if bestPrice < 0 || price < bestPrice {
				best, bestPrice, dc = pl, price, d
			}
		}
		if best == nil {
			return nil, "", fmt.Errorf("no %s plan with at least %d MB RAM is for sale now", prod, minRAM)
		}
		return best, dc, nil
	}
	step := Step{ID: "server", Kind: stepServer, Product: product, Class: catalog.ClassBillable, Status: "pending", Component: strings.Join(paths, ",")}
	plan, dc, err := pick(product, region)
	if err != nil {
		p.Notes = append(p.Notes, "Could not pick a "+product+" plan: "+err.Error())
		step.Status = "failed"
		step.Error = err.Error()
		step.Title = "Create a " + product + " server for " + strings.Join(paths, ", ")
		p.Steps = append(p.Steps, step)
		return
	}
	price, cur, _ := monthlyPrice(plan)
	step.Monthly = &price
	p.Currency = firstNonEmptyStr(p.Currency, cur)
	planID, _ := num(plan["id"])
	image := s.pickImage(ctx, product, region, dc)
	desc := fmt.Sprintf("%s: %v vCPU, %v MB RAM, %v GB disk", str(plan["name"]), firstNonNil(plan["vcpu"], plan["cpu_cores"]), plan["ram_mb"], plan["disk_gb"])
	step.Title = fmt.Sprintf("Create the %s server %s (%s, datacenter %s, image %s) with Docker for %s", product, name, desc, dc, image, strings.Join(paths, ", "))
	step.PriceNote = fmt.Sprintf("%s %s per month (plan #%d)", formatMoney(price), cur, int(planID))
	body := map[string]any{"datacenter": dc, "plan_id": int(planID), "image": image}
	if product == "cloud" {
		body["name"] = name
		body["user_data"] = dockerCloudInit
		if key := readPublicKey(strOr(args["ssh_key_file"])); key != "" {
			body["ssh_keys"] = []string{key}
		}
	} else {
		body["hostname"] = name
		body["billing_mode"] = "monthly"
		p.Notes = append(p.Notes, "The VPS's root password is returned once at creation; deploy saves it to a private local file (never into the conversation). Install Docker on it with: curl -fsSL https://get.docker.com | sh, or apt install docker.io.")
	}
	step.Params = map[string]any{"body": body, "region": region, "name": name, "components": paths, "plan_id": int(planID), "datacenter": dc, "image": image}
	p.Steps = append(p.Steps, step)
	if alt, adc, err := pick(other, map[string]string{"vps": "iran-1", "cloud": ""}[other]); err == nil {
		ap, acur, _ := monthlyPrice(alt)
		p.Alternatives = append(p.Alternatives, fmt.Sprintf("Instead of %s: %s plan %s in %s, %s %s/month (plan with location=%s)", product, other, str(alt["name"]), adc, formatMoney(ap), acur,
			map[string]string{"vps": "iran", "cloud": "europe"}[other]))
	}
}

const dockerCloudInit = `#cloud-config
package_update: true
packages:
  - docker.io
  - docker-compose-v2
runcmd:
  - systemctl enable --now docker
`

// pickImage chooses the newest Ubuntu image of the datacenter.
func (s *Server) pickImage(ctx context.Context, product, region, dc string) string {
	q := url.Values{}
	if dc != "" {
		q.Set("datacenter", dc)
	}
	if product == "cloud" {
		q.Set("type", "system")
	}
	v, err := s.direct(ctx, product, region, "GET", "/images", q, nil)
	if err != nil {
		return "ubuntu-24.04"
	}
	best := ""
	for _, im := range list(v) {
		slugV := firstNonEmptyStr(str(im["image"]), str(im["slug"]), str(im["id"]))
		label := strings.ToLower(slugV + " " + str(im["name"]))
		if dep, _ := im["deprecated"].(bool); dep || !strings.Contains(label, "ubuntu") {
			continue
		}
		if slugV > best {
			best = slugV
		}
	}
	if best == "" {
		return "ubuntu-24.04"
	}
	return best
}

func formatMoney(f float64) string {
	if f == float64(int64(f)) {
		s := fmt.Sprintf("%d", int64(f))
		// Thousands separators make rial amounts readable.
		var out []byte
		for i, c := range []byte(s) {
			if i > 0 && (len(s)-i)%3 == 0 && s[0] != '-' {
				out = append(out, ',')
			}
			out = append(out, c)
		}
		return string(out)
	}
	return fmt.Sprintf("%.2f", f)
}

func joinPath(dir, rel string) string {
	if dir == "." || dir == "" {
		return rel
	}
	if rel == "." || rel == "" {
		return dir
	}
	return dir + "/" + rel
}

func lastPart(p, fallback string) string {
	if p == "." || p == "" {
		return fallback
	}
	return p[strings.LastIndex(p, "/")+1:]
}

func firstNonEmptyStr(s ...string) string {
	for _, x := range s {
		if x != "" {
			return x
		}
	}
	return ""
}

func firstNonNil(v ...any) any {
	for _, x := range v {
		if x != nil {
			return x
		}
	}
	return nil
}

func strOr(v any) string {
	s, _ := v.(string)
	return s
}

func envNames(t envTarget) []string {
	var out []string
	for _, v := range t.vars(appConfig{}) {
		out = append(out, v[0])
	}
	return out
}
