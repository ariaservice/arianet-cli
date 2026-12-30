package commands

import (
	"fmt"
	"strconv"

	"github.com/ariaservice/arianet-cli/internal/printer"
	"github.com/spf13/cobra"
)

// ─── quota ───────────────────────────────────────────────────────────────────

// Quotas (owner 2026-12-30): the account's limits and usage, every app's own
// quota, and the region's free room. A size is allowed up to the smallest of
// them (the service's maximum included); the API refuses past any with
// app_quota_exceeded, apps_resource_limit, service_limit or region_capacity.

type paasQuotaUsage struct {
	Services  int64 `json:"services"`
	CPUMillis int64 `json:"cpu_millis"`
	MemoryMB  int64 `json:"memory_mb"`
	VolumeGB  int64 `json:"volume_gb"`
}

type paasAppQuota struct {
	ID    int64  `json:"id"`
	Name  string `json:"name"`
	Quota struct {
		paasQuotaUsage
		Custom bool `json:"custom"`
	} `json:"quota"`
	Usage paasQuotaUsage `json:"usage"`
}

type paasQuotas struct {
	Account struct {
		Limits map[string]int64 `json:"limits"`
		Usage  map[string]int64 `json:"usage"`
	} `json:"account"`
	Apps   []paasAppQuota `json:"apps"`
	App    *paasAppQuota  `json:"app"`
	Region *struct {
		CPUMillis         *int64 `json:"cpu_millis"`
		MemoryMB          *int64 `json:"memory_mb"`
		VolumeGB          *int64 `json:"volume_gb"`
		InstanceCPUMillis *int64 `json:"instance_cpu_millis"`
		InstanceMemoryMB  *int64 `json:"instance_memory_mb"`
	} `json:"region"`
}

func (s *paas) quotaCmd() *cobra.Command {
	return &cobra.Command{
		Use: "quota", Aliases: []string{"quotas"},
		Short: "Your quotas: the account's, each app's, what one service may be and the region's free room",
		Long: `Print what the account holds against its quotas (apps, CPU, memory, volume), every app's own
quota and usage (or one app's with --app), the most one service may be, and the region's free room.
CPU and memory count each service at its most instances. A size is allowed up to the smallest of
these; ask support for a larger quota.`,
		Example: "  arianet paas quota\n  arianet paas quota --app shop\n  arianet paas quota -o json",
		Args:    cobra.NoArgs,
		RunE: func(cmd *cobra.Command, args []string) error {
			path := "/apps/quotas"
			if s.app != "" {
				path = appPath(s.app) + "/quota"
			}
			cc, err := s.client()
			if err != nil {
				return nil
			}
			var q paasQuotas
			raw, err := paasGet(cc, path, nil, &q)
			if err != nil {
				return paasAPIError(err)
			}
			if jsonMode() {
				printRawJSON(raw)
				return nil
			}
			printPaaSQuotas(q)
			return nil
		},
	}
}

func printPaaSQuotas(q paasQuotas) {
	l, u := q.Account.Limits, q.Account.Usage
	gb := func(n int64) string { return strconv.FormatInt(n, 10) + " GB" }
	count := func(n int64) string { return strconv.FormatInt(n, 10) }
	left := func(limit, used int64) int64 { return max(0, limit-used) }
	out := printer.New(cfg.Output)
	fmt.Println("Account")
	out.Table([]string{"Resource", "In use", "Quota", "Left"}, [][]string{
		{"apps", count(u["apps"]), count(l["max_apps"]), count(left(l["max_apps"], u["apps"]))},
		{"cpu (reserved)", paasCPU(u["cpu_millis"]), paasCPU(l["total_cpu_millis"]), paasCPU(left(l["total_cpu_millis"], u["cpu_millis"]))},
		{"memory (reserved)", paasMem(u["memory_mb"]), paasMem(l["total_memory_mb"]), paasMem(left(l["total_memory_mb"], u["memory_mb"]))},
		{"volume", gb(u["volume_gb"]), gb(l["total_volume_gb"]), gb(left(l["total_volume_gb"], u["volume_gb"]))},
	})
	apps := q.Apps
	if q.App != nil {
		apps = []paasAppQuota{*q.App}
	}
	if len(apps) > 0 {
		fmt.Println()
		fmt.Println("Apps")
		rows := make([][]string, 0, len(apps))
		for _, a := range apps {
			custom := ""
			if a.Quota.Custom {
				custom = "yes"
			}
			rows = append(rows, []string{a.Name,
				count(a.Usage.Services) + " / " + count(a.Quota.Services),
				paasCPU(a.Usage.CPUMillis) + " / " + paasCPU(a.Quota.CPUMillis),
				paasMem(a.Usage.MemoryMB) + " / " + paasMem(a.Quota.MemoryMB),
				gb(a.Usage.VolumeGB) + " / " + gb(a.Quota.VolumeGB), custom})
		}
		out.Table([]string{"App", "Services", "CPU", "Memory", "Volume", "Own quota"}, rows)
	}
	fmt.Println()
	fmt.Printf("One service at most: %s and %s per instance, %s instances, %s volume\n",
		paasCPU(l["max_service_cpu_millis"]), paasMem(l["max_service_memory_mb"]), count(l["max_instances"]), gb(l["max_service_volume_gb"]))
	if v, ok := l["app_cpu_millis"]; ok {
		fmt.Printf("A new app's quota: %s services, %s, %s, %s volume\n", count(l["max_services_per_app"]),
			paasCPU(min(v, l["total_cpu_millis"])), paasMem(min(l["app_memory_mb"], l["total_memory_mb"])), gb(min(l["app_volume_gb"], l["total_volume_gb"])))
	}
	if r := q.Region; r != nil && (r.CPUMillis != nil || r.MemoryMB != nil || r.VolumeGB != nil) {
		val := func(p *int64, f func(int64) string) string {
			if p == nil {
				return "unknown"
			}
			return f(*p)
		}
		fmt.Printf("Free in the region (every account): %s, %s, %s volume\n", val(r.CPUMillis, paasCPU), val(r.MemoryMB, paasMem), val(r.VolumeGB, gb))
	}
	printer.Info("A larger quota: open a support ticket in the panel (https://panel.ariaservice.net).")
}
