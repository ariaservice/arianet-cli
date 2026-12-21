package commands

import (
	"encoding/json"
	"fmt"
	"strings"

	"github.com/ariaservice/arianet-cli/internal/api"
	"github.com/ariaservice/arianet-cli/internal/printer"
	"github.com/spf13/cobra"
)

// A custom image is kept in one datacenter. To use it in another, its region
// signs a download link (POST /images/{id}/actions/export, valid 24 h) and the
// destination's region imports that link like any URL (POST /images). The two
// datacenters may be served by different regional installs, so the export and
// the import can go to different regions.

// imageExport is the answer of POST /images/{id}/actions/export.
type imageExport struct {
	URL       string `json:"url"`
	ExpiresAt string `json:"expires_at"`
	Name      string `json:"name"`
	OSType    string `json:"os_type"`
	BootMode  string `json:"boot_mode"`
	DiskGB    int64  `json:"disk_gb"`
}

// cloudClientFor is the cloud API client of one region ("" = the default).
func cloudClientFor(region string) *api.CloudClient {
	client, err := requireAuth()
	if err != nil {
		handleAPIError(err)
		return nil
	}
	return client.Product(api.CloudPrefix, strings.TrimSpace(region))
}

func exportCustomImage(cc *api.CloudClient, id int64) (json.RawMessage, imageExport, error) {
	var raw json.RawMessage
	if err := cc.Post(cloudCustomImage.itemPath(id)+"/actions/export", nil, &raw); err != nil {
		return nil, imageExport{}, err
	}
	var out struct {
		Data imageExport `json:"data"`
	}
	if err := json.Unmarshal(raw, &out); err != nil {
		return nil, imageExport{}, fmt.Errorf("decode response: %w", err)
	}
	if out.Data.URL == "" {
		return nil, imageExport{}, fmt.Errorf("the API answered no export link for custom image #%d", id)
	}
	return raw, out.Data, nil
}

// newCloudImageExportCmd signs a download link of a custom image.
func newCloudImageExportCmd() *cobra.Command {
	return &cobra.Command{
		Use:   "export <id>",
		Short: "Make a 24-hour download link of a custom image",
		Long: `Sign a download link of an available custom image. Anyone with the link can
download the image until it expires, so treat it like a password. "copy"
uses such a link to bring the image to another datacenter.`,
		Example: `  arianet cloud images export 9
  arianet cloud images export 9 --region iran-1 -o json`,
		Args: cobra.ExactArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			id, err := parseCloudID(args[0], "custom image")
			if err != nil {
				return err
			}
			raw, link, err := exportCustomImage(requireCloud(), id)
			if err != nil {
				handleAPIError(err)
				return nil
			}
			if jsonMode() {
				printRawJSON(raw)
				return nil
			}
			printer.Success(fmt.Sprintf("Download link of custom image #%d (%s):", id, printer.CleanLine(link.Name)))
			fmt.Println(printer.CleanLine(link.URL))
			printer.Info("Expires: " + printer.CleanLine(link.ExpiresAt) + ". Anyone with the link can download the image until then.")
			return nil
		},
	}
}

// newCloudImageCopyCmd copies a custom image to another datacenter: export
// in the image's region, import the link in the destination's region.
func newCloudImageCopyCmd() *cobra.Command {
	var (
		toDatacenter, name, description, fromRegion, toRegion string
		w                                                     waitFlags
	)
	cmd := &cobra.Command{
		Use:   "copy <id>",
		Short: "Copy a custom image to another datacenter (or region)",
		Long: `Copy an available custom image to another datacenter, also one in another
region: the image's region makes a download link and the destination's region
imports it as a new custom image (same OS type, boot mode and type). The new
image is "importing" until it is "available"; --wait follows it.

--from-region is the region the image is in (default: --region, or
$ARIANET_CLOUD_REGION). --to-region is the region of --to-datacenter; without
it the copy stays in the image's region when that region has the datacenter,
otherwise pass it.`,
		Example: `  arianet cloud images copy 9 --to-datacenter eu-central-2 --wait
  arianet cloud images copy 9 --to-datacenter thr-1 --to-region iran-1 --name debian-12-ir
  arianet cloud custom-images copy 9 --from-region iran-1 --to-datacenter eu-central-1 --to-region eu-central-1`,
		Args: cobra.ExactArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			id, err := parseCloudID(args[0], "custom image")
			if err != nil {
				return err
			}
			toDatacenter = strings.TrimSpace(toDatacenter)
			if toDatacenter == "" {
				return fmt.Errorf("--to-datacenter is required")
			}
			if !cmd.Flags().Changed("from-region") {
				fromRegion = selectedCloudRegion()
			}
			src := cloudClientFor(fromRegion)

			// The source's type (disk or iso) is not in the export.
			var view struct {
				Data struct {
					Type       string `json:"type"`
					Status     string `json:"status"`
					Datacenter string `json:"datacenter"`
				} `json:"data"`
			}
			if err := src.Get(cloudCustomImage.itemPath(id), nil, &view); err != nil {
				handleAPIError(err)
				return nil
			}
			if view.Data.Datacenter == toDatacenter && (!cmd.Flags().Changed("to-region") || strings.TrimSpace(toRegion) == strings.TrimSpace(fromRegion)) {
				return fmt.Errorf("custom image #%d is already in %s", id, toDatacenter)
			}

			if !cmd.Flags().Changed("to-region") {
				found, err := regionHasDatacenter(src, toDatacenter)
				if err != nil {
					handleAPIError(err)
					return nil
				}
				if !found {
					return fmt.Errorf("datacenter %s is not in %s; pass its region with --to-region (e.g. --to-region iran-1)",
						toDatacenter, regionLabel(fromRegion))
				}
				toRegion = fromRegion
			}

			_, link, err := exportCustomImage(src, id)
			if err != nil {
				handleAPIError(err)
				return nil
			}
			body := imageCopyBody(link, view.Data.Type, toDatacenter, name, description)

			dst := cloudClientFor(toRegion)
			var raw json.RawMessage
			if err := dst.Post(cloudCustomImage.path, body, &raw); err != nil {
				handleAPIError(err)
				return nil
			}
			reportMutation(dst, raw, fmt.Sprintf("Copy of custom image #%d to %s accepted.", id, toDatacenter), w)
			return nil
		},
	}
	cmd.Flags().StringVar(&toDatacenter, "to-datacenter", "", "datacenter to copy the image to (required)")
	cmd.Flags().StringVar(&name, "name", "", "name of the copy (default: the image's name)")
	cmd.Flags().StringVar(&description, "description", "", "description of the copy")
	cmd.Flags().StringVar(&fromRegion, "from-region", "", "region the image is in (default: --region)")
	cmd.Flags().StringVar(&toRegion, "to-region", "", "region of --to-datacenter (default: the image's region, when it has that datacenter)")
	_ = cmd.MarkFlagRequired("to-datacenter")
	w.add(cmd)
	return cmd
}

// imageCopyBody is the POST /images body that imports an export link.
func imageCopyBody(link imageExport, typ, datacenter, name, description string) map[string]any {
	if name = strings.TrimSpace(name); name == "" {
		name = link.Name
	}
	if typ = strings.TrimSpace(typ); typ == "" {
		typ = "disk"
	}
	body := map[string]any{
		"name": name, "url": link.URL, "datacenter": datacenter,
		"os_type": link.OSType, "boot_mode": link.BootMode, "type": typ,
	}
	if d := strings.TrimSpace(description); d != "" {
		body["description"] = d
	}
	return body
}

// regionHasDatacenter says whether a region's GET /datacenters lists code.
func regionHasDatacenter(cc *api.CloudClient, code string) (bool, error) {
	var out struct {
		Data []struct {
			Code string `json:"code"`
		} `json:"data"`
	}
	if err := cc.Get("/datacenters", nil, &out); err != nil {
		return false, err
	}
	for _, d := range out.Data {
		if strings.EqualFold(d.Code, code) {
			return true, nil
		}
	}
	return false, nil
}

func regionLabel(region string) string {
	if region = strings.TrimSpace(region); region == "" {
		return "the default region"
	}
	return "region " + region
}
