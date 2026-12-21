package commands

import (
	"encoding/json"
	"fmt"
	"net/url"
	"slices"
	"strings"

	"github.com/spf13/cobra"
)

// Custom images are disk images the customer brings: the cloud service
// downloads one from an http(s) URL into one datacenter, and a server is then
// created from it with --image custom:<id>, like a snapshot.

// The cloud API serves them under /images: POST /images imports one,
// GET /images?type=custom lists them (in the unified image shape), and
// GET|PATCH|DELETE /images/{id} answer for custom images only.
var cloudCustomImage = cloudResource{
	plural: "custom-images", singular: "custom image", path: "/images",
	cols: imageCols,
	detail: []col{
		{"ID", "id"}, {"Image", "image"}, {"Name", "name"}, {"Description", "description"},
		{"Datacenter", "datacenter"}, {"Status", "status"}, {"Error", "error_message"},
		{"OS type", "os_type"}, {"Boot mode", "boot_mode"}, {"Format", "format"},
		{"Source URL", "source_url"}, {"Size (GB)", "size_gb"}, {"Disk (GB)", "disk_gb"},
		{"Delete protection", "protection_delete"}, {"Labels", "labels"}, {"Project", "project_id"},
		{"Created", "created_at"},
	},
}

var (
	customImageOSTypes   = []string{"linux", "windows"}
	customImageBootModes = []string{"bios", "uefi"}
)

func newCloudCustomImagesCmd() *cobra.Command {
	r := cloudCustomImage
	cmd := &cobra.Command{
		Use:     "custom-images",
		Aliases: []string{"custom-image"},
		Short:   "Import and manage your own disk images (bring your own image)",
		Long: `Custom images are disk images you bring: Arianet Cloud downloads the file from
an http(s) URL into one datacenter, and you create servers from it with
--image custom:<id>, the same way as from a snapshot. The same commands are
under "arianet cloud images" (import, update, delete; list --type custom).

Formats: qcow2, raw, vmdk, vhd and vhdx (no compressed archives, no ISO).
Linux images need cloud-init for the root password, SSH keys and network;
Windows images need the virtio drivers and cloudbase-init.`,
	}
	cmd.AddCommand(
		r.listCmd(`  arianet cloud custom-images list
  arianet cloud custom-images list --label-selector os=debian -o json`, nil, func() url.Values {
			return url.Values{"type": {"custom"}}
		}),
		r.getCmd(),
		newCloudImageImportCmd(),
		customImageUpdateCmd(),
		customImageDeleteCmd(),
	)
	return cmd
}

// customImageUpdateCmd is PATCH /images/{id}: a custom image's name,
// description, delete protection or labels.
func customImageUpdateCmd() *cobra.Command {
	cmd := cloudCustomImage.patchCmd(`  arianet cloud custom-images update 9 --name debian-12-app --description "app base"
  arianet cloud custom-images update 9 --protection-delete=true --labels os=debian`, func(cmd *cobra.Command) {
		cmd.Flags().String("name", "", "new name")
		cmd.Flags().String("description", "", "new description")
		cmd.Flags().Bool("protection-delete", false, "protect against deletion (true/false)")
	}, func(cmd *cobra.Command, body map[string]any) error {
		changedString(cmd, body, "name", "name")
		changedString(cmd, body, "description", "description")
		changedBool(cmd, body, "protection-delete", "protection_delete")
		return nil
	})
	cmd.Short = "Change a custom image's name, description, labels or delete protection"
	// The API cannot move a custom image to another project.
	_ = cmd.Flags().MarkHidden("project-id")
	return cmd
}

// customImageDeleteCmd is DELETE /images/{id}; on an image still importing
// it cancels the import.
func customImageDeleteCmd() *cobra.Command {
	cmd := cloudCustomImage.deleteCmd()
	cmd.Short = "Delete a custom image (cancels the import while it is importing)"
	return cmd
}

// newCloudImageImportCmd is POST /custom-images: start importing a disk image
// from a URL. It is both "cloud images import" and "cloud custom-images import".
func newCloudImageImportCmd() *cobra.Command {
	var (
		name, description, source, datacenter, osType, bootMode string
		labels                                                  labelFlags
		projectID                                               int64
		w                                                       waitFlags
	)
	cmd := &cobra.Command{
		Use:     "import",
		Aliases: []string{"create"},
		Short:   "Import a disk image from a URL as a custom image",
		Long: `Import a disk image (qcow2, raw, vmdk, vhd or vhdx) from a public http(s) URL
into one datacenter. The import runs in the background: the image is
"importing" until it is "available", or "error" with the reason. --wait follows
it to the end. Create a server from it with --image custom:<id>.`,
		Example: `  arianet cloud images import --name debian-12 --url https://example.com/debian-12.qcow2 \
    --datacenter eu-central-1 --os-type linux --boot-mode bios --wait
  arianet cloud custom-images import --name win-2022 --url https://example.com/win.vhdx \
    --datacenter eu-central-1 --os-type windows --boot-mode uefi --labels os=windows`,
		Args: cobra.NoArgs,
		RunE: func(cmd *cobra.Command, args []string) error {
			body, err := customImageImportBody(name, description, source, datacenter, osType, bootMode)
			if err != nil {
				return err
			}
			if err := labels.set(body); err != nil {
				return err
			}
			projectFlag(cmd, body, projectID)
			cc := requireCloud()
			var raw json.RawMessage
			if err := cc.Post(cloudCustomImage.path, body, &raw); err != nil {
				handleAPIError(err)
				return nil
			}
			reportMutation(cc, raw, "Custom image import accepted.", w)
			return nil
		},
	}
	cmd.Flags().StringVar(&name, "name", "", "image name")
	cmd.Flags().StringVar(&description, "description", "", "description")
	cmd.Flags().StringVar(&source, "url", "", "public http(s) URL of the image file")
	cmd.Flags().StringVar(&datacenter, "datacenter", "", "datacenter to keep the image in (servers from it are created there)")
	cmd.Flags().StringVar(&osType, "os-type", "", "linux or windows")
	cmd.Flags().StringVar(&bootMode, "boot-mode", "", "bios or uefi (how the image boots)")
	for _, f := range []string{"name", "url", "datacenter", "os-type", "boot-mode"} {
		_ = cmd.MarkFlagRequired(f)
	}
	labels.add(cmd, false)
	cmd.Flags().Int64Var(&projectID, "project-id", 0, "project to keep it in (default: the account's default project)")
	w.add(cmd)
	return cmd
}

// customImageImportBody checks the import flags and builds the request body.
// The service checks the URL itself (reachability, private addresses, size);
// this only catches what is plainly wrong before a request is made.
func customImageImportBody(name, description, source, datacenter, osType, bootMode string) (map[string]any, error) {
	osType = strings.ToLower(strings.TrimSpace(osType))
	bootMode = strings.ToLower(strings.TrimSpace(bootMode))
	if !slices.Contains(customImageOSTypes, osType) {
		return nil, fmt.Errorf("--os-type must be %s", strings.Join(customImageOSTypes, " or "))
	}
	if !slices.Contains(customImageBootModes, bootMode) {
		return nil, fmt.Errorf("--boot-mode must be %s", strings.Join(customImageBootModes, " or "))
	}
	source = strings.TrimSpace(source)
	u, err := url.Parse(source)
	if err != nil || (u.Scheme != "http" && u.Scheme != "https") || u.Host == "" {
		return nil, fmt.Errorf("--url must be an http:// or https:// URL")
	}
	body := map[string]any{
		"name":       strings.TrimSpace(name),
		"url":        source,
		"datacenter": strings.TrimSpace(datacenter),
		"os_type":    osType,
		"boot_mode":  bootMode,
	}
	if d := strings.TrimSpace(description); d != "" {
		body["description"] = d
	}
	return body, nil
}
