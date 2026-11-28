package commands

import (
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"os"
	"strconv"
	"strings"

	"github.com/ariaservice/arianet-cli/internal/api"
	"github.com/ariaservice/arianet-cli/internal/printer"
	"github.com/spf13/cobra"
)

// Storage beyond buckets and files (arianet-infra-tasks#1373): copy, move,
// signed URLs, resumable uploads of large files, the row level security
// policies of storage and the S3 access keys. Writes need
// baas:storage:manage.

// resumableChunkBytes is the default chunk of a resumable upload (the
// service takes at most 64 MiB a chunk).
const resumableChunkBytes = 16 << 20

func storageBucketPath(id, bucket string) string {
	return "/projects/" + id + "/storage/buckets/" + url.PathEscape(bucket)
}

// objectCmd is a command on one object of a bucket: POST
// <bucket>/<suffix> with the body built from the arguments (object paths
// hold slashes, so they cannot be endpoint arguments).
func (p *product) objectCmd(use, short, example, suffix string, rest int, done string,
	build func(args []string) map[string]any, flags func(*cobra.Command)) *cobra.Command {
	cmd := &cobra.Command{
		Use:     use,
		Short:   short,
		Example: example,
		Args:    projectArgsRange(rest, rest),
		RunE: func(cmd *cobra.Command, args []string) error {
			args, err := withProject(args, rest, rest)
			if err != nil {
				return err
			}
			for i := 2; i < len(args); i++ {
				args[i] = strings.TrimPrefix(args[i], "/")
			}
			return p.sendChange(http.MethodPost, storageBucketPath(args[0], args[1])+suffix, build(args), fill(done, args))
		},
	}
	if flags != nil {
		flags(cmd)
	}
	return cmd
}

func (p *product) baasStorageExtraCmds() []*cobra.Command {
	var toBucket string
	var upsert bool
	moveCopyFlags := func(cmd *cobra.Command) {
		cmd.Flags().StringVar(&toBucket, "to-bucket", "", "into this bucket (default: the same; its limits apply)")
		cmd.Flags().BoolVar(&upsert, "upsert", false, "replace an object that exists at the destination")
	}
	moveCopyBody := func(args []string) map[string]any {
		body := map[string]any{"from": args[2], "to": args[3]}
		if toBucket != "" {
			body["to_bucket"] = toBucket
		}
		if upsert {
			body["upsert"] = true
		}
		return body
	}
	var expiresIn int
	var uploadURLUpsert bool

	policyBody := []bodyFlag{
		{"template", "template", "string", "public_read, authenticated_read, own_folder, owner_only or custom", true},
		{"bucket", "bucket", "string", "the bucket the policies are for", false},
		{"operation", "operations", "strings", "SELECT, INSERT, UPDATE and/or DELETE (default: the template's)", false},
		{"name", "name", "string", "policy name prefix", false},
		{"table", "table", "string", "objects (default) or buckets", false},
		{"policy-name", "policy.name", "string", "custom: the policy's name", false},
		{"command", "policy.command", "string", "custom: ALL, SELECT, INSERT, UPDATE or DELETE", false},
		{"permissive", "policy.permissive", "bool", "custom: permissive (default) or restrictive", false},
		{"role", "policy.roles", "strings", "custom: the roles it applies to", false},
		{"using", "policy.using", "string", "custom: USING expression", false},
		{"with-check", "policy.with_check", "string", "custom: WITH CHECK expression", false},
	}
	policies := subgroup("policies", "Row level security policies of storage: who reads and writes which objects", []string{"policy"},
		p.command(endpoint{use: "list <project-id>", aliases: []string{"ls"}, short: "List the policies of storage.objects and storage.buckets",
			example: "  arianet baas storage policies list 12", method: http.MethodGet, path: "/projects/{0}/storage/policies", nargs: 1, render: func(pr *printer.Printer, obj map[string]any) {
				for _, t := range itemsOf(obj["data"]) {
					title := fmt.Sprintf("storage.%s (row level security %s)", str(t["table"]), map[bool]string{true: "on", false: "off"}[t["rls_enabled"] == true])
					if len(itemsOf(t["policies"])) == 0 {
						printer.Info(title + ": no policy")
						continue
					}
					printSubtable(pr, title, t["policies"], baasPolicyCols)
				}
			}}),
		p.command(endpoint{use: "create <project-id>", short: "Create storage policies from a template or your own expressions",
			method: http.MethodPost, path: "/projects/{0}/storage/policies", nargs: 1, rawBody: true, body: policyBody, done: "Storage policies created.",
			example: `  arianet baas storage policies create 12 --template public_read --bucket avatars
  arianet baas storage policies create 12 --template own_folder --bucket uploads --operation SELECT,INSERT`}),
		p.command(endpoint{use: "preview <project-id>", short: "Show the SQL a policy request would run (nothing is run)",
			example: "  arianet baas storage policies preview 12 --template public_read --bucket avatars", method: http.MethodPost, path: "/projects/{0}/storage/policies/preview", nargs: 1, rawBody: true, body: policyBody, done: "Nothing was run."}),
		p.command(endpoint{use: "drop <project-id> <table> <policy>", aliases: []string{"rm"}, short: "Drop a storage policy (table: objects or buckets)",
			example: "  arianet baas storage policies drop 12 objects 'avatars read' --yes", method: http.MethodDelete, path: "/projects/{0}/storage/policies/{1}/{2}", nargs: 3,
			confirm: "Drop storage policy {2} of storage.{1}?", done: "Storage policy {2} dropped."}),
	)

	s3keys := subgroup("s3-keys", "S3 access keys (service level: they bypass the storage policies)", []string{"s3-key", "s3"},
		p.command(endpoint{use: "list <project-id>", aliases: []string{"ls"}, short: "List the S3 access keys (never their secrets) and the S3 endpoint",
			example: "  arianet baas storage s3-keys list 12", method: http.MethodGet, path: "/projects/{0}/storage/s3-keys", nargs: 1, render: func(pr *printer.Printer, obj map[string]any) {
				items := itemsOf(obj["data"])
				if len(items) == 0 {
					printer.Info("No S3 access key yet: arianet baas storage s3-keys create")
				} else {
					headers, rows := rowsOf(items, cols("Access key ID", "access_key_id", "Description", "description", "Created", "created_at", "Revoked", "revoked_at"))
					pr.Table(headers, rows)
				}
				if s3, ok := obj["s3"].(map[string]any); ok {
					printFields(pr, s3, cols("S3 endpoint", "endpoint", "Region", "region", "Path style", "force_path_style"))
				}
			}}),
		p.command(endpoint{use: "create <project-id>", short: "Create an S3 access key; its secret is shown once", example: "  arianet baas storage s3-keys create 12 --description 'backup job'", method: http.MethodPost,
			path: "/projects/{0}/storage/s3-keys", nargs: 1, done: "S3 access key created. Its secret is shown only this once - save it now:",
			body: []bodyFlag{{"description", "description", "string", "what the key is for", false}}}),
		p.command(endpoint{use: "revoke <project-id> <access-key-id>", aliases: []string{"rm", "delete"}, short: "Revoke an S3 access key at once",
			example: "  arianet baas storage s3-keys revoke 12 ak_7Q2M9XW4 --yes", method: http.MethodDelete, path: "/projects/{0}/storage/s3-keys/{1}", nargs: 2,
			confirm: "Revoke S3 access key {1}? Clients using it stop working.", done: "S3 access key {1} revoked."}),
	)

	uploads := subgroup("uploads", "Resumable uploads of large files (storage upload --resumable)", []string{"upload-session"},
		p.command(endpoint{use: "status <project-id> <upload-id>", short: "Show where a resumable upload stands", example: "  arianet baas storage uploads status 12 7d3c9a1e", method: http.MethodGet,
			path: "/projects/{0}/storage/uploads/{1}", nargs: 2, cols: cols("ID", "id", "Offset", "offset", "Size", "size", "Expires", "expires_at")}),
		p.command(endpoint{use: "cancel <project-id> <upload-id>", short: "Cancel a resumable upload", example: "  arianet baas storage uploads cancel 12 7d3c9a1e --yes", method: http.MethodDelete,
			path: "/projects/{0}/storage/uploads/{1}", nargs: 2, confirm: "Cancel upload {1}?", done: "Upload {1} cancelled."}),
	)

	return []*cobra.Command{
		p.objectCmd("copy [project-id] <bucket> <from-path> <to-path>", "Copy an object", "  arianet baas storage copy 12 avatars users/1/me.png backup/me.png",
			"/copy", 3, "Copied {2} to {3}.", moveCopyBody, moveCopyFlags),
		p.objectCmd("move [project-id] <bucket> <from-path> <to-path>", "Move or rename an object", "  arianet baas storage move 12 avatars old.png new.png --to-bucket archive",
			"/move", 3, "Moved {2} to {3}.", moveCopyBody, moveCopyFlags),
		p.objectCmd("sign [project-id] <bucket> <object-path>", "Make a time-limited URL of an object", "  arianet baas storage sign 12 invoices 2026/11/42.pdf --expires-in 600",
			"/sign", 2, "Signed URL of {2}:", func(args []string) map[string]any {
				body := map[string]any{"path": args[2]}
				if expiresIn > 0 {
					body["expires_in"] = expiresIn
				}
				return body
			}, func(cmd *cobra.Command) {
				cmd.Flags().IntVar(&expiresIn, "expires-in", 0, "seconds the URL works (default: the service's)")
			}),
		p.objectCmd("upload-url [project-id] <bucket> <object-path>", "Make a signed URL a client can PUT one file to", "  arianet baas storage upload-url 12 avatars users/42/me.png",
			"/upload-url", 2, "Upload URL of {2}:", func(args []string) map[string]any {
				body := map[string]any{"path": args[2]}
				if uploadURLUpsert {
					body["upsert"] = true
				}
				return body
			}, func(cmd *cobra.Command) {
				cmd.Flags().BoolVar(&uploadURLUpsert, "upsert", false, "the upload may replace an object that exists")
			}),
		uploads, policies, s3keys,
	}
}

// baasBucketExtraCmds join storage buckets.
func (p *product) baasBucketExtraCmds() []*cobra.Command {
	return []*cobra.Command{
		p.command(endpoint{use: "get <project-id> <bucket>", aliases: []string{"show"}, short: "Show one bucket", example: "  arianet baas storage buckets get 12 avatars", method: http.MethodGet,
			path: "/projects/{0}/storage/buckets/{1}", nargs: 2}),
		p.command(endpoint{use: "update <project-id> <bucket>", short: "Change a bucket: public, size limit, allowed types", method: http.MethodPut,
			path: "/projects/{0}/storage/buckets/{1}", nargs: 2, done: "Bucket {1} changed.",
			example: "  arianet baas storage buckets update 12 avatars --public=false --size-limit 5242880 --types image/png,image/jpeg",
			body: []bodyFlag{
				{"public", "public", "bool", "objects can be read without a key", false},
				{"size-limit", "file_size_limit", "int", "largest object in bytes", false},
				{"types", "allowed_mime_types", "strings", "allowed content types", false},
			}}),
	}
}

// resumableUpload sends f (size bytes) in chunks through a resumable
// upload: a new one, or resumeID where it stopped.
func resumableUpload(cc *api.CloudClient, id, bucket, object string, f *os.File, size int64, contentType string, upsert bool, resumeID string, chunk int64) (json.RawMessage, error) {
	type state struct {
		Data struct {
			ID     string `json:"id"`
			Offset int64  `json:"offset"`
			Done   bool   `json:"done"`
		} `json:"data"`
	}
	var st state
	if resumeID != "" {
		if err := cc.Get("/projects/"+id+"/storage/uploads/"+url.PathEscape(resumeID), nil, &st); err != nil {
			return nil, err
		}
	} else {
		body := map[string]any{"path": object, "size": size}
		if contentType != "" {
			body["content_type"] = contentType
		}
		if upsert {
			body["upsert"] = true
		}
		if err := cc.Post(storageBucketPath(id, bucket)+"/uploads", body, &st); err != nil {
			return nil, err
		}
	}
	uploadID := st.Data.ID
	fmt.Fprintf(os.Stderr, "Upload %s (resume it with --resume %s)\n", uploadID, uploadID)
	offset := st.Data.Offset
	var raw json.RawMessage
	for offset < size {
		n := chunk
		if size-offset < n {
			n = size - offset
		}
		raw = nil
		q := url.Values{"offset": {strconv.FormatInt(offset, 10)}}
		if err := cc.Upload(http.MethodPatch, "/projects/"+id+"/storage/uploads/"+url.PathEscape(uploadID), q,
			io.NewSectionReader(f, offset, n), n, "application/offset+octet-stream", &raw); err != nil {
			return nil, fmt.Errorf("at byte %d: %w (resume with --resume %s)", offset, err, uploadID)
		}
		var next state
		if err := json.Unmarshal(raw, &next); err != nil {
			return nil, fmt.Errorf("decode response: %w", err)
		}
		if next.Data.Offset <= offset && !next.Data.Done {
			return nil, fmt.Errorf("the upload did not move past byte %d (resume with --resume %s)", offset, uploadID)
		}
		offset = next.Data.Offset
		fmt.Fprintf(os.Stderr, "  %d / %d bytes\n", offset, size)
		if next.Data.Done {
			break
		}
	}
	return raw, nil
}
