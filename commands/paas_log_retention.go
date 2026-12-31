package commands

import (
	"fmt"
	"strconv"
	"strings"

	"github.com/ariaservice/arianet-cli/internal/printer"
	"github.com/spf13/cobra"
)

// Paid longer log retention of an App Platform app (#6037): the plan's days
// (free), or 30 / 90 days; the log kept beyond the plan's days is charged by
// the hour per GB at a volume's price, from the wallet, on the PaaS invoice.

type paasLogRetention struct {
	Days            int64    `json:"days"`
	PlanDays        int64    `json:"plan_days"`
	Extended        bool     `json:"extended"`
	Since           *string  `json:"since"`
	Choices         []int64  `json:"choices"`
	Available       bool     `json:"available"`
	PricePerGBHour  *float64 `json:"price_per_gb_hour"`
	PricePerGBMonth *float64 `json:"price_per_gb_month"`
	Currency        *string  `json:"currency"`
	StoredBytes     int64    `json:"stored_bytes"`
	BilledBytes     int64    `json:"billed_bytes"`
	MonthlyCost     *float64 `json:"monthly_cost"`
}

// paasSize is bytes in GB/MB with one decimal.
func paasSize(b int64) string {
	switch {
	case b >= 1<<30:
		return strconv.FormatFloat(float64(b)/(1<<30), 'f', 1, 64) + " GB"
	case b >= 1<<20:
		return strconv.FormatFloat(float64(b)/(1<<20), 'f', 1, 64) + " MB"
	}
	return strconv.FormatInt(b, 10) + " B"
}

func printLogRetention(app string, r paasLogRetention) {
	cur := paasCurrency(r.Currency)
	fmt.Printf("Logs of %s are kept %d days (the plan's %d days are free).\n", app, r.Days, r.PlanDays)
	choices := make([]string, 0, len(r.Choices))
	for _, d := range r.Choices {
		choices = append(choices, strconv.FormatInt(d, 10))
	}
	fmt.Printf("Choices: %s days.\n", strings.Join(choices, ", "))
	if !r.Available {
		fmt.Println("Longer retention is not sold in this region yet.")
		return
	}
	fmt.Printf("Longer than %d days: %s %s per GB a month (%s %s per GB-hour), on the log kept beyond the free days.\n",
		r.PlanDays, paasMoney(r.PricePerGBMonth), cur, paasMoney(r.PricePerGBHour), cur)
	if r.Extended {
		fmt.Printf("Kept beyond the free days now: %s, about %s %s a month at this size.\n", paasSize(r.BilledBytes), paasMoney(r.MonthlyCost), cur)
	}
}

func (s *paas) logsRetentionCmd() *cobra.Command {
	var days string
	var yes bool
	cmd := &cobra.Command{
		Use:   "retention [app] [--days plan|30|90]",
		Short: "How long the app's logs are kept: the plan's days free, or 30 / 90 days charged per GB",
		Long: `Shows how long the app's logs are kept, or with --days changes it from now on. The plan's days are free;
30 or 90 days keep every line that long, and the log kept beyond the plan's days is charged by the hour per GB at
the price of a volume (shown per GB a month), from the wallet, on the PaaS invoice. --days plan goes back to the
plan's days: older lines are deleted and the charge stops.`,
		Example: "  arianet paas logs retention\n  arianet paas logs retention shop --days 90\n  arianet paas logs retention --days plan --yes",
		Args:    cobra.RangeArgs(0, 1),
		RunE: func(cmd *cobra.Command, args []string) error {
			app, err := s.resolveApp(args)
			if err != nil {
				return err
			}
			cc, err := s.client()
			if err != nil {
				return nil
			}
			path := appPath(app) + "/log-retention"
			var r paasLogRetention
			if !cmd.Flags().Changed("days") {
				raw, err := paasGet(cc, path, nil, &r)
				if err != nil {
					return paasAPIError(err)
				}
				if jsonMode() {
					printRawJSON(raw)
					return nil
				}
				printLogRetention(app, r)
				return nil
			}
			n := int64(0)
			if days != "plan" && days != "0" {
				if n, err = strconv.ParseInt(days, 10, 64); err != nil || (n != 30 && n != 90) {
					return fmt.Errorf("--days is plan, 30 or 90")
				}
			}
			prompt := "Keep the logs of " + app + " for the plan's days? Older lines are deleted and the charge stops."
			if n > 0 {
				prompt = fmt.Sprintf("Keep the logs of %s for %d days? The log kept beyond the plan's days is charged per GB every hour.", app, n)
			}
			if !yes && !confirm(prompt) {
				return nil
			}
			raw, err := paasSend(cc, "PUT", path, map[string]any{"days": n}, &r)
			if err != nil {
				return paasAPIError(err)
			}
			if jsonMode() {
				printRawJSON(raw)
				return nil
			}
			printer.Success(fmt.Sprintf("Logs of %s are kept %d days from now on.", app, r.Days))
			return nil
		},
	}
	cmd.Flags().StringVar(&days, "days", "", "plan (free), 30 or 90")
	cmd.Flags().BoolVar(&yes, "yes", false, "do not ask")
	return cmd
}
