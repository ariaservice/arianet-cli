package commands

import (
	"encoding/json"
	"io"
	"net/http"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/ariaservice/arianet-cli/internal/api"
)

func TestCloudImageImportWaitsForItsAction(t *testing.T) {
	fastPolling(t)
	var polls int32
	cloudTestServer(t, "json", func(w http.ResponseWriter, r *http.Request) {
		switch {
		case r.Method == http.MethodPost && r.URL.Path == "/cloud/v1/images":
			var body map[string]any
			_ = json.NewDecoder(r.Body).Decode(&body)
			want := map[string]any{
				"name": "debian-12", "url": "https://example.com/debian-12.qcow2", "datacenter": "eu-central-1",
				"os_type": "linux", "boot_mode": "uefi", "description": "base",
			}
			for k, v := range want {
				if body[k] != v {
					t.Errorf("body[%s] = %v, want %v", k, body[k], v)
				}
			}
			if labels, _ := body["labels"].(map[string]any); labels["os"] != "debian" {
				t.Errorf("labels = %v", body["labels"])
			}
			if _, ok := body["project_id"]; ok {
				t.Errorf("project_id sent without --project-id: %v", body)
			}
			w.WriteHeader(http.StatusCreated)
			_ = json.NewEncoder(w).Encode(map[string]any{
				"data":      map[string]any{"id": 9, "kind": "custom", "image": "custom:9", "name": "debian-12", "status": "importing"},
				"action_id": 81,
			})
		case r.Method == http.MethodGet && r.URL.Path == "/cloud/v1/actions/81":
			status, progress := "running", 30
			if atomic.AddInt32(&polls, 1) >= 2 {
				status, progress = "success", 100
			}
			_ = json.NewEncoder(w).Encode(map[string]any{"data": map[string]any{
				"id": 81, "command": "import_custom_image", "status": status, "progress": progress,
				"resource": map[string]any{"type": "custom_image", "id": 9},
			}})
		default:
			t.Errorf("unexpected %s %s", r.Method, r.URL.Path)
			w.WriteHeader(404)
		}
	})

	out := runCaptured(t, newCloudCmd(), "images", "import", "--name", "debian-12",
		"--url", "https://example.com/debian-12.qcow2", "--datacenter", "eu-central-1",
		"--os-type", "Linux", "--boot-mode", "uefi", "--description", "base", "--labels", "os=debian", "--wait")

	var resp struct {
		Data     map[string]any    `json:"data"`
		ActionID int64             `json:"action_id"`
		Actions  []api.CloudAction `json:"actions"`
	}
	if err := json.Unmarshal([]byte(out), &resp); err != nil {
		t.Fatalf("output is not one JSON document: %v\n%s", err, out)
	}
	if resp.Data["image"] != "custom:9" || resp.ActionID != 81 || len(resp.Actions) != 1 || resp.Actions[0].Status != "success" {
		t.Errorf("resp = %+v", resp)
	}
}

func TestCloudCustomImagesImportTableShowsActionToFollow(t *testing.T) {
	cloudTestServer(t, "table", func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusCreated)
		_ = json.NewEncoder(w).Encode(map[string]any{
			"data": map[string]any{"id": 9, "name": "win-2022", "status": "importing"}, "action_id": 81,
		})
	})
	out := runCaptured(t, newCloudCmd(), "custom-images", "import", "--name", "win-2022",
		"--url", "http://example.com/win.vhdx", "--datacenter", "eu", "--os-type", "windows", "--boot-mode", "bios")
	for _, want := range []string{"import accepted", "ID: 9 (win-2022)", "arianet cloud actions wait 81"} {
		if !strings.Contains(out, want) {
			t.Errorf("output lacks %q:\n%s", want, out)
		}
	}
}

func TestCustomImageImportBodyRejectsBadFlags(t *testing.T) {
	ok := func() (string, string, string, string, string, string) {
		return "img", "", "https://example.com/a.qcow2", "eu", "linux", "bios"
	}
	cases := map[string]func(n, d, u, dc, os, bm string) (map[string]any, error){
		"os-type": func(n, d, u, dc, _, bm string) (map[string]any, error) {
			return customImageImportBody(n, d, u, dc, "freebsd", bm)
		},
		"boot-mode": func(n, d, u, dc, os, _ string) (map[string]any, error) {
			return customImageImportBody(n, d, u, dc, os, "efi")
		},
		"url scheme": func(n, d, _, dc, os, bm string) (map[string]any, error) {
			return customImageImportBody(n, d, "ftp://example.com/a.qcow2", dc, os, bm)
		},
		"url host": func(n, d, _, dc, os, bm string) (map[string]any, error) {
			return customImageImportBody(n, d, "https:///a.qcow2", dc, os, bm)
		},
	}
	for name, call := range cases {
		if _, err := call(ok()); err == nil {
			t.Errorf("%s: no error", name)
		}
	}
	body, err := customImageImportBody(ok())
	if err != nil {
		t.Fatal(err)
	}
	if _, has := body["description"]; has {
		t.Errorf("empty description sent: %v", body)
	}
}

func TestCloudCustomImagesListGetUpdateDelete(t *testing.T) {
	var deleted int32
	cloudTestServer(t, "table", func(w http.ResponseWriter, r *http.Request) {
		switch {
		case r.Method == http.MethodGet && r.URL.Path == "/cloud/v1/images":
			if got := r.URL.Query().Get("label_selector"); got != "os=debian" {
				t.Errorf("label_selector = %q", got)
			}
			if got := r.URL.Query().Get("type"); got != "custom" {
				t.Errorf("type = %q", got)
			}
			_ = json.NewEncoder(w).Encode(map[string]any{
				"data": []any{map[string]any{"id": "9", "image": "custom:9", "type": "custom", "name": "debian-12",
					"datacenters": []any{"eu-central-1"}, "status": "available", "min_disk_gb": 10}},
				"meta": map[string]any{"pagination": map[string]any{"page": 1, "per_page": 100, "last_page": 1, "total_entries": 1}},
			})
		case r.Method == http.MethodGet && r.URL.Path == "/cloud/v1/images/9":
			_ = json.NewEncoder(w).Encode(map[string]any{"data": map[string]any{
				"id": 9, "image": "custom:9", "name": "debian-12", "status": "error",
				"error_message": "the file is not a disk image", "source_url": "https://example.com/debian-12.qcow2",
			}})
		case r.Method == http.MethodPatch && r.URL.Path == "/cloud/v1/images/9":
			var body map[string]any
			_ = json.NewDecoder(r.Body).Decode(&body)
			if body["name"] != "debian-app" || body["description"] != "app base" || body["protection_delete"] != true {
				t.Errorf("patch body = %v", body)
			}
			_ = json.NewEncoder(w).Encode(map[string]any{"data": map[string]any{"id": 9}})
		case r.Method == http.MethodDelete && r.URL.Path == "/cloud/v1/images/9":
			if b, _ := io.ReadAll(r.Body); len(b) != 0 {
				t.Errorf("delete must not send a body: %s", b)
			}
			atomic.AddInt32(&deleted, 1)
			w.WriteHeader(http.StatusAccepted)
			_ = json.NewEncoder(w).Encode(map[string]any{"action_id": 82})
		default:
			t.Errorf("unexpected %s %s", r.Method, r.URL.Path)
			w.WriteHeader(404)
		}
	})

	out := runCaptured(t, newCloudCmd(), "custom-images", "list", "--label-selector", "os=debian")
	for _, want := range []string{"custom:9", "debian-12", "available", "eu-central-1"} {
		if !strings.Contains(out, want) {
			t.Errorf("list lacks %q:\n%s", want, out)
		}
	}
	out = runCaptured(t, newCloudCmd(), "custom-image", "get", "9")
	for _, want := range []string{"the file is not a disk image", "https://example.com/debian-12.qcow2"} {
		if !strings.Contains(out, want) {
			t.Errorf("get lacks %q:\n%s", want, out)
		}
	}
	out = runCaptured(t, newCloudCmd(), "custom-images", "update", "9", "--name", "debian-app",
		"--description", "app base", "--protection-delete=true")
	if !strings.Contains(out, "updated") {
		t.Errorf("update: %s", out)
	}
	out = runCaptured(t, newCloudCmd(), "custom-images", "delete", "9", "--yes")
	if atomic.LoadInt32(&deleted) != 1 || !strings.Contains(out, "arianet cloud actions wait 82") {
		t.Errorf("delete: %s", out)
	}
	out = runCaptured(t, newCloudCmd(), "images", "update", "9", "--name", "debian-app",
		"--description", "app base", "--protection-delete=true")
	if !strings.Contains(out, "updated") {
		t.Errorf("images update: %s", out)
	}
	out = runCaptured(t, newCloudCmd(), "images", "delete", "9", "--yes")
	if atomic.LoadInt32(&deleted) != 2 || !strings.Contains(out, "arianet cloud actions wait 82") {
		t.Errorf("delete: %s", out)
	}
}

func TestCloudImagesListTypeCustom(t *testing.T) {
	cloudTestServer(t, "json", func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/cloud/v1/images" || r.URL.Query().Get("type") != "custom" {
			t.Errorf("%s %s", r.Method, r.URL)
		}
		_ = json.NewEncoder(w).Encode(map[string]any{"data": []any{map[string]any{"id": 9, "image": "custom:9", "type": "custom"}}})
	})
	out := runCaptured(t, newCloudCmd(), "images", "list", "--type", "custom")
	if !strings.Contains(out, `"custom:9"`) {
		t.Errorf("out = %s", out)
	}
}
