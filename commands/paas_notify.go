package commands

import (
	"encoding/json"
	"errors"
	"fmt"
	"net/url"
	"sort"
	"strconv"
	"strings"
	"time"

	"github.com/ariaservice/arianet-cli/internal/printer"
	"github.com/spf13/cobra"
)

// Deploy timeline (arianet-infra-tasks#5972), notifications and alerts (#5970)
// and the per-app monthly budget (#5980). Money is in rial only.

// ─── deploy timeline ─────────────────────────────────────────────────────────

type paasDeployStage struct {
	Stage      string  `json:"stage"`
	Status     string  `json:"status"`
	StartedAt  *string `json:"started_at"`
	FinishedAt *string `json:"finished_at"`
	DurationMS *int64  `json:"duration_ms"`
	Code       *string `json:"code"`
	Message    *string `json:"message"`
}

type paasDeploy struct {
	BuildID      int64             `json:"build_id"`
	Service      string            `json:"service"`
	Cause        string            `json:"cause"`
	Ref          *string           `json:"ref"`
	CommitSHA    *string           `json:"commit_sha"`
	Status       string            `json:"status"`
	FailedStage  *string           `json:"failed_stage"`
	ErrorCode    *string           `json:"error_code"`
	Error        *string           `json:"error"`
	PreviousKept bool              `json:"previous_kept"`
	StartedAt    string            `json:"started_at"`
	FinishedAt   *string           `json:"finished_at"`
	DurationMS   *int64            `json:"duration_ms"`
	Stages       []paasDeployStage `json:"stages"`
}

type paasEvent struct {
	ID        int64   `json:"id"`
	Type      string  `json:"type"`
	Service   *string `json:"service"`
	BuildID   *int64  `json:"build_id"`
	ReleaseID *int64  `json:"release_id"`
	Code      *string `json:"code"`
	Message   *string `json:"message"`
	CreatedAt string  `json:"created_at"`
}

// paasDuration is a short duration ("1m20s", "<1s"; "-" when unknown).
func paasDuration(ms *int64) string {
	if ms == nil {
		return "-"
	}
	if *ms < 1000 {
		return "<1s"
	}
	return (time.Duration(*ms) * time.Millisecond).Round(time.Second).String()
}

// paasUTC prints an RFC3339 time as "2006-01-02 15:04:05" UTC.
func paasUTC(s string) string {
	if t, err := time.Parse(time.RFC3339Nano, s); err == nil {
		return t.UTC().Format("2006-01-02 15:04:05")
	}
	return s
}

// stagesLine is a deploy's stages in order: "build 1m20s > release skipped > rollout failed 35s".
func stagesLine(stages []paasDeployStage) string {
	parts := make([]string, 0, len(stages))
	for _, st := range stages {
		p := st.Stage
		if st.Status != "passed" {
			p += " " + st.Status
		}
		if st.DurationMS != nil {
			p += " " + paasDuration(st.DurationMS)
		}
		parts = append(parts, p)
	}
	return strings.Join(parts, " > ")
}

func printDeploys(ds []paasDeploy) {
	if len(ds) == 0 {
		printer.Info("No deploy yet: arianet paas deploy")
		return
	}
	rows := make([][]string, 0, len(ds))
	for _, d := range ds {
		problem := "-"
		if d.FailedStage != nil || d.ErrorCode != nil {
			problem = derefStr(d.FailedStage)
			if d.ErrorCode != nil {
				if problem != "" {
					problem += ": "
				}
				problem += *d.ErrorCode
			}
		}
		rows = append(rows, []string{"#" + strconv.FormatInt(d.BuildID, 10), d.Service, d.Cause, d.Status,
			stagesLine(d.Stages), paasDuration(d.DurationMS), paasUTC(d.StartedAt), problem})
	}
	printer.New(cfg.Output).Table([]string{"Build", "Service", "Cause", "Status", "Stages", "Took", "Started (UTC)", "Failed stage"}, rows)
	for _, d := range ds {
		if d.Status != "failed" {
			continue
		}
		msg := fmt.Sprintf("Build #%d (%s) failed", d.BuildID, d.Service)
		if d.FailedStage != nil {
			msg += " at " + *d.FailedStage
		}
		if d.Error != nil && *d.Error != "" {
			msg += ": " + *d.Error
		}
		if d.PreviousKept {
			msg += ". The previous release keeps running."
		}
		printer.Warn(msg)
	}
}

func (s *paas) deploysCmd() *cobra.Command {
	var service string
	var limit int
	cmd := &cobra.Command{
		Use: "deploys [app]", Aliases: []string{"deployments", "timeline"},
		Short: "The app's deploy timeline: each deploy's stages (build, release command, rollout) with durations and why one failed",
		Long: `Print one row per deploy (newest first): the build, the service, what started it, its status
(queued, building, releasing, rolling_out, live, failed, canceled, superseded), its stages in order
with their durations (build, release command, rollout; release is skipped without a release
command) and, on failure, the stage and reason. When a deploy fails the previous release keeps
running and serving; superseded means a newer deploy of the service went out first.`,
		Example: "  arianet paas deploys\n  arianet paas deploys shop --service web --limit 5\n  arianet paas deploys -o json",
		Args:    cobra.MaximumNArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			app, err := s.resolveApp(args)
			if err != nil {
				return err
			}
			cc, err := s.client()
			if err != nil {
				return nil
			}
			q := url.Values{}
			if service != "" {
				q.Set("service", service)
			}
			if limit > 0 {
				q.Set("limit", strconv.Itoa(limit))
			}
			var ds []paasDeploy
			raw, err := paasGet(cc, appPath(app)+"/deploys", q, &ds)
			if err != nil {
				return paasAPIError(err)
			}
			if jsonMode() {
				printRawJSON(raw)
				return nil
			}
			printDeploys(ds)
			return nil
		},
	}
	cmd.Flags().StringVar(&service, "service", "", "only this service's deploys")
	cmd.Flags().IntVar(&limit, "limit", 0, "how many deploys (default 20)")
	return cmd
}

func (s *paas) eventsCmd() *cobra.Command {
	var service string
	var limit int
	var before int64
	cmd := &cobra.Command{
		Use: "events [app]", Aliases: []string{"history"},
		Short: "The app's event history (newest first): builds, release commands, rollouts, crashes, scaling, env and domain changes",
		Long: `Print the app's raw event history, newest first: build.*, release_command.*, rollout.*,
service.crashed/oom/recovered/rolled_back/paused/resumed/redeployed/scaled, env.changed,
domain.active/failed and budget.alert/paused. --before <id> pages back from an event.`,
		Example: "  arianet paas events\n  arianet paas events shop --service web --limit 100\n  arianet paas events --before 120",
		Args:    cobra.MaximumNArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			app, err := s.resolveApp(args)
			if err != nil {
				return err
			}
			cc, err := s.client()
			if err != nil {
				return nil
			}
			q := url.Values{}
			if service != "" {
				q.Set("service", service)
			}
			if limit > 0 {
				q.Set("limit", strconv.Itoa(limit))
			}
			if before > 0 {
				q.Set("before", strconv.FormatInt(before, 10))
			}
			var evs []paasEvent
			raw, err := paasGet(cc, appPath(app)+"/events", q, &evs)
			if err != nil {
				return paasAPIError(err)
			}
			if jsonMode() {
				printRawJSON(raw)
				return nil
			}
			if len(evs) == 0 {
				printer.Info("No event.")
				return nil
			}
			rows := make([][]string, 0, len(evs))
			for _, e := range evs {
				build := "-"
				if e.BuildID != nil {
					build = "#" + strconv.FormatInt(*e.BuildID, 10)
				}
				svc := derefStr(e.Service)
				if svc == "" {
					svc = "-"
				}
				code := derefStr(e.Code)
				if code == "" {
					code = "-"
				}
				rows = append(rows, []string{strconv.FormatInt(e.ID, 10), paasUTC(e.CreatedAt), e.Type, svc, build, code, printer.CleanLine(derefStr(e.Message))})
			}
			printer.New(cfg.Output).Table([]string{"ID", "Time (UTC)", "Event", "Service", "Build", "Code", "Message"}, rows)
			var page struct {
				NextBefore *int64 `json:"next_before"`
			}
			if json.Unmarshal(raw, &page) == nil && page.NextBefore != nil && *page.NextBefore > 0 {
				more := "arianet paas events " + app + " --before " + strconv.FormatInt(*page.NextBefore, 10)
				if service != "" {
					more += " --service " + service
				}
				printer.Info("Older: " + more)
			}
			return nil
		},
	}
	cmd.Flags().StringVar(&service, "service", "", "only this service's events")
	cmd.Flags().IntVar(&limit, "limit", 0, "how many events (default 50)")
	cmd.Flags().Int64Var(&before, "before", 0, "only events older than this event ID (paging)")
	return cmd
}

// ─── notifications and alerts ────────────────────────────────────────────────

// paasNotifyEvents are the alert events in the order they are shown.
var paasNotifyEvents = []string{"deploy_failed", "deploy_succeeded", "crash", "oom", "domain_failed", "high_cpu", "high_memory", "budget"}

var paasNotifyEventHelp = map[string]string{
	"deploy_failed":    "a deploy failed (build, release command or rollout)",
	"deploy_succeeded": "a deploy is live",
	"crash":            "a service keeps crashing (crash loop), once per incident",
	"oom":              "a service ran out of memory, once per incident",
	"domain_failed":    "a custom domain failed",
	"high_cpu":         "CPU above the threshold for 10 minutes, at most once in 6 hours",
	"high_memory":      "memory above the threshold for 10 minutes, at most once in 6 hours",
	"budget":           "the monthly budget reached 50%, 80% or 100%",
}

var paasNotifyChannels = []string{"email", "sms", "web", "webhook"}

type paasNotifications struct {
	Channels          map[string]bool `json:"channels"`
	Events            map[string]bool `json:"events"`
	CPUPercent        int             `json:"cpu_percent"`
	MemoryPercent     int             `json:"memory_percent"`
	WebhookURL        *string         `json:"webhook_url"`
	WebhookSecretHint *string         `json:"webhook_secret_hint"`
	WebhookSecret     *string         `json:"webhook_secret"`
}

func onOff(b bool) string {
	if b {
		return "on"
	}
	return "off"
}

// parseOnOff reads an on/off flag value.
func parseOnOff(flag, v string) (bool, error) {
	switch strings.ToLower(strings.TrimSpace(v)) {
	case "on", "true", "yes", "1":
		return true, nil
	case "off", "false", "no", "0":
		return false, nil
	}
	return false, fmt.Errorf("--%s takes on or off, not %q", flag, v)
}

func printNotifications(n paasNotifications) {
	ch := make([]string, 0, len(paasNotifyChannels))
	for _, c := range paasNotifyChannels {
		ch = append(ch, c+" "+onOff(n.Channels[c]))
	}
	fmt.Println("Channels: " + strings.Join(ch, ", "))
	rows := make([][]string, 0, len(paasNotifyEvents))
	seen := map[string]bool{}
	for _, e := range paasNotifyEvents {
		seen[e] = true
		rows = append(rows, []string{e, onOff(n.Events[e]), paasNotifyEventHelp[e]})
	}
	extra := []string{}
	for e := range n.Events {
		if !seen[e] {
			extra = append(extra, e)
		}
	}
	sort.Strings(extra)
	for _, e := range extra {
		rows = append(rows, []string{e, onOff(n.Events[e]), ""})
	}
	printer.New(cfg.Output).Table([]string{"Event", "On", "When"}, rows)
	fmt.Printf("Thresholds: CPU %d%%, memory %d%% (sustained for 10 minutes)\n", n.CPUPercent, n.MemoryPercent)
	if n.WebhookURL != nil && *n.WebhookURL != "" {
		hint := ""
		if n.WebhookSecretHint != nil && *n.WebhookSecretHint != "" {
			hint = " (signing secret " + *n.WebhookSecretHint + ")"
		}
		fmt.Println("Webhook: " + printer.CleanLine(*n.WebhookURL) + hint)
	} else {
		fmt.Println("Webhook: none")
	}
	if n.WebhookSecret != nil && *n.WebhookSecret != "" {
		printer.Warn("Webhook signing secret, shown only now; keep it to verify X-Arianet-Signature:")
		fmt.Println(*n.WebhookSecret)
	}
}

func (s *paas) notificationsCmd() *cobra.Command {
	show := func(cmd *cobra.Command, args []string) error {
		app, err := s.resolveApp(args)
		if err != nil {
			return err
		}
		cc, err := s.client()
		if err != nil {
			return nil
		}
		var n paasNotifications
		raw, err := paasGet(cc, appPath(app)+"/notifications", nil, &n)
		if err != nil {
			return paasAPIError(err)
		}
		if jsonMode() {
			printRawJSON(raw)
			return nil
		}
		printNotifications(n)
		return nil
	}
	cmd := &cobra.Command{
		Use: "notifications [app]", Aliases: []string{"notification", "notify"},
		Short: "The app's alert settings: channels (email, SMS, panel, webhook), events and CPU/memory thresholds",
		Long: `Without a subcommand, print the app's notification settings: which channels alerts go to
(email, sms, web = the panel's notifications, webhook), which events send an alert, the CPU and
memory thresholds (50-100%, sustained for 10 minutes) and the webhook URL. A crash or OOM alert
is sent once per incident, high CPU/memory at most once in 6 hours per service, and at most 10
SMS a day per app. Webhook requests are signed: X-Arianet-Signature is
sha256=HMAC-SHA256(secret, "<X-Arianet-Timestamp>.<raw body>").`,
		Example: "  arianet paas notifications\n  arianet paas notifications shop -o json",
		Args:    cobra.MaximumNArgs(1),
		RunE:    show,
	}

	var email, sms, web, webhook, webhookURL string
	var events []string
	var cpu, mem int
	set := &cobra.Command{
		Use:   "set [app]",
		Short: "Change channels, events, thresholds or the webhook URL (only what you give)",
		Long: `Change the app's notification settings; what you leave out stays. Channels take on or off;
--event NAME=on|off (repeatable or comma-separated) turns one event on or off. --webhook-url must
be https:// on a public host; --webhook-url "" removes it (and turns the webhook channel off).
The first URL creates a signing secret, printed only once.`,
		Example: `  arianet paas notifications set --email on --sms on
  arianet paas notifications set shop --event deploy_succeeded=on --event high_cpu=on --cpu-percent 85
  arianet paas notifications set --webhook-url https://hooks.slack.com/services/T000/B000/XXXX --webhook on
  arianet paas notifications set --webhook-url ""`,
		Args: cobra.MaximumNArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			app, err := s.resolveApp(args)
			if err != nil {
				return err
			}
			body := map[string]any{}
			channels := map[string]bool{}
			for _, c := range []struct {
				flag, val string
			}{{"email", email}, {"sms", sms}, {"web", web}, {"webhook", webhook}} {
				if !cmd.Flags().Changed(c.flag) {
					continue
				}
				on, err := parseOnOff(c.flag, c.val)
				if err != nil {
					return err
				}
				channels[c.flag] = on
			}
			if len(channels) > 0 {
				body["channels"] = channels
			}
			if len(events) > 0 {
				evs := map[string]bool{}
				known := map[string]bool{}
				for _, e := range paasNotifyEvents {
					known[e] = true
				}
				for _, pair := range splitList(events) {
					name, val, ok := strings.Cut(pair, "=")
					name = strings.TrimSpace(name)
					if !ok || name == "" {
						return fmt.Errorf("--event takes NAME=on|off, not %q", pair)
					}
					if !known[name] {
						return fmt.Errorf("unknown event %q (events: %s)", name, strings.Join(paasNotifyEvents, ", "))
					}
					on, err := parseOnOff("event "+name, val)
					if err != nil {
						return err
					}
					evs[name] = on
				}
				body["events"] = evs
			}
			for _, t := range []struct {
				flag, key string
				val       int
			}{{"cpu-percent", "cpu_percent", cpu}, {"memory-percent", "memory_percent", mem}} {
				if !cmd.Flags().Changed(t.flag) {
					continue
				}
				if t.val < 50 || t.val > 100 {
					return fmt.Errorf("--%s must be between 50 and 100", t.flag)
				}
				body[t.key] = t.val
			}
			if cmd.Flags().Changed("webhook-url") {
				u := strings.TrimSpace(webhookURL)
				if u != "" && !strings.HasPrefix(strings.ToLower(u), "https://") {
					return errors.New("--webhook-url must start with https://")
				}
				body["webhook_url"] = u
			}
			if len(body) == 0 {
				return errors.New("nothing to change: give a channel (--email, --sms, --web, --webhook), --event, --cpu-percent, --memory-percent or --webhook-url")
			}
			cc, err := s.client()
			if err != nil {
				return nil
			}
			var n paasNotifications
			raw, err := paasSend(cc, "PUT", appPath(app)+"/notifications", body, &n)
			if err != nil {
				return paasAPIError(err)
			}
			if jsonMode() {
				printRawJSON(raw)
				return nil
			}
			printer.Success("Notification settings of " + app + " saved.")
			printNotifications(n)
			return nil
		},
	}
	set.Flags().StringVar(&email, "email", "", "email alerts: on|off")
	set.Flags().StringVar(&sms, "sms", "", "SMS alerts: on|off (at most 10 a day per app)")
	set.Flags().StringVar(&web, "web", "", "the panel's notifications: on|off")
	set.Flags().StringVar(&webhook, "webhook", "", "webhook alerts: on|off (needs a webhook URL)")
	set.Flags().StringVar(&webhookURL, "webhook-url", "", `the webhook URL (https://, public host); "" removes it`)
	set.Flags().StringSliceVar(&events, "event", nil, "NAME=on|off: "+strings.Join(paasNotifyEvents, ", "))
	set.Flags().IntVar(&cpu, "cpu-percent", 0, "high_cpu threshold, 50-100")
	set.Flags().IntVar(&mem, "memory-percent", 0, "high_memory threshold, 50-100")

	var yes bool
	rotate := &cobra.Command{
		Use:     "rotate-secret [app]",
		Short:   "Replace the webhook signing secret (the old one stops verifying at once; the new one is printed once)",
		Example: "  arianet paas notifications rotate-secret\n  arianet paas notifications rotate-secret shop --yes",
		Args:    cobra.MaximumNArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			app, err := s.resolveApp(args)
			if err != nil {
				return err
			}
			if !yes && !confirm("Replace the webhook signing secret of "+app+"? Requests are signed with the new one at once") {
				printer.Info("Cancelled.")
				return nil
			}
			cc, err := s.client()
			if err != nil {
				return nil
			}
			var n paasNotifications
			raw, err := paasSend(cc, "POST", appPath(app)+"/notifications/webhook/rotate", nil, &n)
			if err != nil {
				return paasAPIError(err)
			}
			if jsonMode() {
				printRawJSON(raw)
				return nil
			}
			if n.WebhookSecret == nil || *n.WebhookSecret == "" {
				printer.Success("Webhook signing secret of " + app + " replaced.")
				return nil
			}
			printer.Success("Webhook signing secret of " + app + " replaced; it is shown only now:")
			fmt.Println(*n.WebhookSecret)
			return nil
		},
	}
	rotate.Flags().BoolVarP(&yes, "yes", "y", false, "skip the confirmation prompt")

	test := &cobra.Command{
		Use:     "test [app]",
		Short:   "Send a test alert on the app's enabled channels",
		Example: "  arianet paas notifications test\n  arianet paas notifications test shop",
		Args:    cobra.MaximumNArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			app, err := s.resolveApp(args)
			if err != nil {
				return err
			}
			cc, err := s.client()
			if err != nil {
				return nil
			}
			var a struct {
				AlertID int64 `json:"alert_id"`
			}
			raw, err := paasSend(cc, "POST", appPath(app)+"/notifications/test", nil, &a)
			if err != nil {
				return paasAPIError(err)
			}
			if jsonMode() {
				printRawJSON(raw)
				return nil
			}
			printer.Success(fmt.Sprintf("Test alert #%d is being sent on the enabled channels; see its delivery with: arianet paas alerts %s", a.AlertID, app))
			return nil
		},
	}

	cmd.AddCommand(set, rotate, test)
	return cmd
}

type paasAlert struct {
	ID            int64    `json:"id"`
	Kind          string   `json:"kind"`
	Service       *string  `json:"service"`
	Title         string   `json:"title"`
	Message       string   `json:"message"`
	BuildID       *int64   `json:"build_id"`
	Channels      []string `json:"channels"`
	Status        string   `json:"status"`
	WebhookStatus *string  `json:"webhook_status"`
	CreatedAt     string   `json:"created_at"`
	SentAt        *string  `json:"sent_at"`
}

func (s *paas) alertsCmd() *cobra.Command {
	var limit int
	cmd := &cobra.Command{
		Use: "alerts [app]", Aliases: []string{"alert"},
		Short:   "The alerts the app sent (newest first): kind, channels and delivery",
		Example: "  arianet paas alerts\n  arianet paas alerts shop --limit 50 -o json",
		Args:    cobra.MaximumNArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			app, err := s.resolveApp(args)
			if err != nil {
				return err
			}
			cc, err := s.client()
			if err != nil {
				return nil
			}
			q := url.Values{}
			if limit > 0 {
				q.Set("limit", strconv.Itoa(limit))
			}
			var as []paasAlert
			raw, err := paasGet(cc, appPath(app)+"/alerts", q, &as)
			if err != nil {
				return paasAPIError(err)
			}
			if jsonMode() {
				printRawJSON(raw)
				return nil
			}
			if len(as) == 0 {
				printer.Info("No alert yet. Send a test one: arianet paas notifications test")
				return nil
			}
			rows := make([][]string, 0, len(as))
			for _, a := range as {
				svc := derefStr(a.Service)
				if svc == "" {
					svc = "-"
				}
				hook := derefStr(a.WebhookStatus)
				if hook == "" {
					hook = "-"
				}
				rows = append(rows, []string{strconv.FormatInt(a.ID, 10), paasUTC(a.CreatedAt), a.Kind, svc,
					printer.CleanLine(a.Title), strings.Join(a.Channels, ","), a.Status, hook})
			}
			printer.New(cfg.Output).Table([]string{"ID", "Time (UTC)", "Kind", "Service", "Title", "Channels", "Status", "Webhook"}, rows)
			return nil
		},
	}
	cmd.Flags().IntVar(&limit, "limit", 0, "how many alerts (default 20)")
	return cmd
}

// ─── budget ──────────────────────────────────────────────────────────────────

// paasMinBudget and paasMaxBudget bound a monthly budget in rial.
const (
	paasMinBudget int64 = 10_000
	paasMaxBudget int64 = 10_000_000_000_000
)

type paasBudget struct {
	MonthlyRial    *int64  `json:"monthly_rial"`
	Pause          bool    `json:"pause"`
	Currency       *string `json:"currency"`
	MonthToDate    float64 `json:"month_to_date"`
	Forecast       float64 `json:"forecast"`
	Percent        *int64  `json:"percent"`
	LevelsNotified []int   `json:"levels_notified"`
	PausedByBudget bool    `json:"paused_by_budget"`
	Month          string  `json:"month"`
}

func printBudget(app string, b paasBudget) {
	cur := paasCurrency(b.Currency)
	if cur == "" {
		cur = "rial"
	}
	mtd, fc := b.MonthToDate, b.Forecast
	fmt.Printf("Month %s (UTC): this month %s %s, forecast for the month %s %s\n", b.Month, paasMoney(&mtd), cur, paasMoney(&fc), cur)
	if b.MonthlyRial == nil {
		printer.Info("No budget. Set one: arianet paas budget set " + app + " --monthly-rial 5000000")
		return
	}
	limit := float64(*b.MonthlyRial)
	pct := ""
	if b.Percent != nil {
		pct = fmt.Sprintf(" (%d%%)", *b.Percent)
	}
	fmt.Printf("Monthly budget: %s %s%s\n", paasMoney(&limit), cur, pct)
	fmt.Println("Auto-pause at the budget: " + onOff(b.Pause))
	if len(b.LevelsNotified) > 0 {
		lv := make([]string, 0, len(b.LevelsNotified))
		for _, l := range b.LevelsNotified {
			lv = append(lv, strconv.Itoa(l)+"%")
		}
		fmt.Println("Alerts sent this month: " + strings.Join(lv, ", "))
	}
	if b.PausedByBudget {
		printer.Warn("The budget paused this app's services. Raise the budget or turn auto-pause off, then resume them: arianet paas resume --app " + app + " --service <name>")
	}
}

func (s *paas) budgetCmd() *cobra.Command {
	cmd := &cobra.Command{
		Use:   "budget [app]",
		Short: "The app's monthly budget in rial: spend this month, forecast, alerts at 50/80/100% and optional auto-pause",
		Long: `Without a subcommand, print the app's monthly budget (rial), what it cost this month and the
forecast for the month: the same month to date as arianet paas costs, over the calendar month in
UTC. Alerts go out at 50%, 80% and 100% of the budget (once each a month) on the app's
notification channels (event budget). With auto-pause on, every running service of the app is
paused when the month's cost reaches the budget: volumes and releases are kept, and volumes are
still billed. Resume them yourself (arianet paas resume) after raising the budget or turning
auto-pause off; while the budget is reached with auto-pause on, resume answers budget_reached.`,
		Example: "  arianet paas budget\n  arianet paas budget shop -o json",
		Args:    cobra.MaximumNArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			app, err := s.resolveApp(args)
			if err != nil {
				return err
			}
			cc, err := s.client()
			if err != nil {
				return nil
			}
			var b paasBudget
			raw, err := paasGet(cc, appPath(app)+"/budget", nil, &b)
			if err != nil {
				return paasAPIError(err)
			}
			if jsonMode() {
				printRawJSON(raw)
				return nil
			}
			printBudget(app, b)
			return nil
		},
	}

	var monthly int64
	var pause string
	set := &cobra.Command{
		Use:   "set [app]",
		Short: "Set the monthly budget (rial) and whether reaching it pauses the app's services",
		Example: `  arianet paas budget set --monthly-rial 50000000
  arianet paas budget set shop --monthly-rial 50000000 --pause on
  arianet paas budget set shop --pause off`,
		Args: cobra.MaximumNArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			app, err := s.resolveApp(args)
			if err != nil {
				return err
			}
			hasAmount, hasPause := cmd.Flags().Changed("monthly-rial"), cmd.Flags().Changed("pause")
			if !hasAmount && !hasPause {
				return errors.New("give --monthly-rial <amount in rial> and/or --pause on|off")
			}
			if hasAmount && (monthly < paasMinBudget || monthly > paasMaxBudget) {
				return fmt.Errorf("--monthly-rial must be a whole number of rial from %d to %d", paasMinBudget, paasMaxBudget)
			}
			var pauseOn bool
			if hasPause {
				if pauseOn, err = parseOnOff("pause", pause); err != nil {
					return err
				}
			}
			cc, err := s.client()
			if err != nil {
				return nil
			}
			body := map[string]any{}
			if hasAmount {
				body["monthly_rial"] = monthly
			} else {
				// Only --pause: keep the current amount.
				var cur paasBudget
				if _, err := paasGet(cc, appPath(app)+"/budget", nil, &cur); err != nil {
					return paasAPIError(err)
				}
				if cur.MonthlyRial == nil {
					return errors.New("the app has no budget yet: give --monthly-rial as well")
				}
				body["monthly_rial"] = *cur.MonthlyRial
			}
			if hasPause {
				body["pause"] = pauseOn
			}
			var b paasBudget
			raw, err := paasSend(cc, "PUT", appPath(app)+"/budget", body, &b)
			if err != nil {
				return paasAPIError(err)
			}
			if jsonMode() {
				printRawJSON(raw)
				return nil
			}
			printer.Success("Budget of " + app + " saved.")
			printBudget(app, b)
			return nil
		},
	}
	set.Flags().Int64Var(&monthly, "monthly-rial", 0, fmt.Sprintf("the monthly budget in rial (%d to %d)", paasMinBudget, paasMaxBudget))
	set.Flags().StringVar(&pause, "pause", "", "pause the app's services when the month's cost reaches the budget: on|off")

	remove := &cobra.Command{
		Use: "remove [app]", Aliases: []string{"rm", "delete"},
		Short:   "Remove the app's budget (no more budget alerts or auto-pause)",
		Example: "  arianet paas budget remove\n  arianet paas budget remove shop",
		Args:    cobra.MaximumNArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			app, err := s.resolveApp(args)
			if err != nil {
				return err
			}
			cc, err := s.client()
			if err != nil {
				return nil
			}
			raw, err := paasSend(cc, "PUT", appPath(app)+"/budget", map[string]any{"monthly_rial": nil}, nil)
			if err != nil {
				return paasAPIError(err)
			}
			if jsonMode() {
				printRawJSON(raw)
				return nil
			}
			printer.Success("Budget of " + app + " removed.")
			return nil
		},
	}
	cmd.AddCommand(set, remove)
	return cmd
}
