package commands

import (
	"encoding/json"
	"net/http"
	"strings"
	"testing"

	"github.com/ariaservice/arianet-cli/internal/api"
)

// fakeImageCopy serves both regions of a copy; it records which region each
// request went to and the import body.
type fakeImageCopy struct {
	t          *testing.T
	typ        string
	datacenter []string // codes GET /datacenters lists
	calls      []string // "region METHOD path"
	imported   map[string]any
}

func (f *fakeImageCopy) serve(w http.ResponseWriter, r *http.Request) {
	region := r.Header.Get(api.RegionHeader)
	f.calls = append(f.calls, strings.TrimSpace(region+" "+r.Method+" "+r.URL.Path))
	switch {
	case r.Method == http.MethodGet && r.URL.Path == "/cloud/v1/images/9":
		_ = json.NewEncoder(w).Encode(map[string]any{"data": map[string]any{
			"id": 9, "name": "debian-12", "status": "available", "datacenter": "eu-central-1", "type": f.typ,
		}})
	case r.Method == http.MethodGet && r.URL.Path == "/cloud/v1/datacenters":
		var dcs []any
		for _, c := range f.datacenter {
			dcs = append(dcs, map[string]any{"code": c})
		}
		_ = json.NewEncoder(w).Encode(map[string]any{"data": dcs})
	case r.Method == http.MethodPost && r.URL.Path == "/cloud/v1/images/9/actions/export":
		_ = json.NewEncoder(w).Encode(map[string]any{"data": map[string]any{
			"url": "https://eu.example/api/cloud/public/image-exports/tok", "expires_at": "2026-12-22T10:00:00Z",
			"name": "debian-12", "os_type": "linux", "boot_mode": "uefi", "disk_gb": 10,
		}})
	case r.Method == http.MethodPost && r.URL.Path == "/cloud/v1/images":
		_ = json.NewDecoder(r.Body).Decode(&f.imported)
		w.WriteHeader(http.StatusCreated)
		_ = json.NewEncoder(w).Encode(map[string]any{
			"data":      map[string]any{"id": 31, "name": f.imported["name"], "status": "importing"},
			"action_id": 82,
		})
	case r.Method == http.MethodGet && r.URL.Path == "/cloud/v1/actions/82":
		_ = json.NewEncoder(w).Encode(map[string]any{"data": map[string]any{"id": 82, "status": "success", "progress": 100}})
	default:
		f.t.Errorf("unexpected %s %s", r.Method, r.URL.Path)
		w.WriteHeader(404)
	}
}

func TestCloudImageCopyInTheSameRegion(t *testing.T) {
	fastPolling(t)
	f := &fakeImageCopy{t: t, typ: "iso", datacenter: []string{"eu-central-1", "eu-central-2"}}
	cloudTestServer(t, "json", f.serve)
	t.Cleanup(func() { cloudRegion = "" })
	t.Setenv(cloudRegionEnv, "")

	out := runCaptured(t, newCloudCmd(), "images", "copy", "9", "--to-datacenter", "eu-central-2", "--wait")

	want := []string{
		"GET /cloud/v1/images/9", "GET /cloud/v1/datacenters", "POST /cloud/v1/images/9/actions/export",
		"POST /cloud/v1/images", "GET /cloud/v1/actions/82",
	}
	if strings.Join(f.calls, ",") != strings.Join(want, ",") {
		t.Errorf("calls = %q, want %q", f.calls, want)
	}
	wantBody := map[string]any{
		"name": "debian-12", "url": "https://eu.example/api/cloud/public/image-exports/tok", "datacenter": "eu-central-2",
		"os_type": "linux", "boot_mode": "uefi", "type": "iso",
	}
	for k, v := range wantBody {
		if f.imported[k] != v {
			t.Errorf("import body[%s] = %v, want %v", k, f.imported[k], v)
		}
	}
	var resp struct {
		Data    map[string]any    `json:"data"`
		Actions []api.CloudAction `json:"actions"`
	}
	if err := json.Unmarshal([]byte(out), &resp); err != nil {
		t.Fatalf("output is not one JSON document: %v\n%s", err, out)
	}
	if len(resp.Actions) != 1 || resp.Actions[0].Status != "success" {
		t.Errorf("resp = %+v", resp)
	}
}

func TestCloudImageCopyToAnotherRegion(t *testing.T) {
	f := &fakeImageCopy{t: t, typ: "disk"}
	cloudTestServer(t, "table", f.serve)
	t.Cleanup(func() { cloudRegion = "" })
	t.Setenv(cloudRegionEnv, "")

	out := runCaptured(t, newCloudCmd(), "custom-images", "copy", "9", "--from-region", "eu-central-1",
		"--to-datacenter", "thr-1", "--to-region", "iran-1", "--name", "debian-12-ir", "--description", "copy")

	want := []string{
		"eu-central-1 GET /cloud/v1/images/9", "eu-central-1 POST /cloud/v1/images/9/actions/export",
		"iran-1 POST /cloud/v1/images",
	}
	if strings.Join(f.calls, ",") != strings.Join(want, ",") {
		t.Errorf("calls = %q, want %q", f.calls, want)
	}
	if f.imported["name"] != "debian-12-ir" || f.imported["description"] != "copy" || f.imported["type"] != "disk" ||
		f.imported["datacenter"] != "thr-1" {
		t.Errorf("import body = %v", f.imported)
	}
	for _, s := range []string{"Copy of custom image #9 to thr-1 accepted", "ID: 31 (debian-12-ir)", "arianet cloud actions wait 82"} {
		if !strings.Contains(out, s) {
			t.Errorf("output lacks %q:\n%s", s, out)
		}
	}
}

func TestCloudImageCopyFromTheGlobalRegion(t *testing.T) {
	f := &fakeImageCopy{t: t, typ: "disk", datacenter: []string{"thr-1", "thr-2"}}
	cloudTestServer(t, "table", f.serve)
	t.Cleanup(func() { cloudRegion = "" })
	t.Setenv(cloudRegionEnv, "")

	runCaptured(t, newCloudCmd(), "images", "copy", "9", "--region", "iran-1", "--to-datacenter", "thr-2")
	for _, c := range f.calls {
		if !strings.HasPrefix(c, "iran-1 ") {
			t.Errorf("call %q did not go to iran-1", c)
		}
	}
}

func TestCloudImageCopyNeedsToRegionForAnUnknownDatacenter(t *testing.T) {
	f := &fakeImageCopy{t: t, typ: "disk", datacenter: []string{"eu-central-1"}}
	cloudTestServer(t, "table", f.serve)
	t.Cleanup(func() { cloudRegion = "" })
	t.Setenv(cloudRegionEnv, "")

	err := runCloudErr(t, "images", "copy", "9", "--to-datacenter", "thr-1")
	if err == nil || !strings.Contains(err.Error(), "--to-region") {
		t.Fatalf("err = %v", err)
	}
	if f.imported != nil {
		t.Errorf("imported without a region: %v", f.imported)
	}
	for _, c := range f.calls {
		if strings.Contains(c, "export") {
			t.Errorf("exported although the copy could not go anywhere: %q", f.calls)
		}
	}
}

func TestCloudImageCopyRefusesItsOwnDatacenter(t *testing.T) {
	f := &fakeImageCopy{t: t, typ: "disk", datacenter: []string{"eu-central-1"}}
	cloudTestServer(t, "table", f.serve)
	err := runCloudErr(t, "images", "copy", "9", "--to-datacenter", "eu-central-1")
	if err == nil || !strings.Contains(err.Error(), "already in") {
		t.Fatalf("err = %v", err)
	}
}

func TestCloudImageExportPrintsLinkAndExpiry(t *testing.T) {
	f := &fakeImageCopy{t: t}
	cloudTestServer(t, "table", f.serve)
	out := runCaptured(t, newCloudCmd(), "images", "export", "9")
	for _, s := range []string{"https://eu.example/api/cloud/public/image-exports/tok", "2026-12-22T10:00:00Z", "debian-12"} {
		if !strings.Contains(out, s) {
			t.Errorf("output lacks %q:\n%s", s, out)
		}
	}
}

func TestCloudImageImportTypeISO(t *testing.T) {
	var bodies []map[string]any
	cloudTestServer(t, "table", func(w http.ResponseWriter, r *http.Request) {
		var body map[string]any
		_ = json.NewDecoder(r.Body).Decode(&body)
		bodies = append(bodies, body)
		w.WriteHeader(http.StatusCreated)
		_ = json.NewEncoder(w).Encode(map[string]any{"data": map[string]any{"id": 9, "status": "importing"}})
	})
	base := []string{"images", "import", "--name", "inst", "--url", "https://example.com/u.iso",
		"--datacenter", "eu", "--os-type", "linux", "--boot-mode", "uefi"}
	runCaptured(t, newCloudCmd(), append(base, "--type", "ISO")...)
	runCaptured(t, newCloudCmd(), base...)
	if len(bodies) != 2 || bodies[0]["type"] != "iso" {
		t.Fatalf("bodies = %v", bodies)
	}
	if _, has := bodies[1]["type"]; has {
		t.Errorf("a disk import sent type: %v", bodies[1])
	}
	if err := runCloudErr(t, append(base, "--type", "cdrom")...); err == nil || !strings.Contains(err.Error(), "--type") {
		t.Errorf("err = %v", err)
	}
}

func TestCloudServerAttachAndDetachISO(t *testing.T) {
	var got []string
	cloudTestServer(t, "table", func(w http.ResponseWriter, r *http.Request) {
		var body map[string]any
		_ = json.NewDecoder(r.Body).Decode(&body)
		got = append(got, r.Method+" "+r.URL.Path+" "+cell(body["image"]))
		w.WriteHeader(http.StatusAccepted)
		_ = json.NewEncoder(w).Encode(map[string]any{"action_id": 90})
	})
	out := runCaptured(t, newCloudCmd(), "servers", "attach-iso", "12", "--image", "custom:9")
	if !strings.Contains(out, "arianet cloud actions wait 90") {
		t.Errorf("output lacks the action:\n%s", out)
	}
	runCaptured(t, newCloudCmd(), "servers", "attach-iso", "12", "--image", "9")
	runCaptured(t, newCloudCmd(), "servers", "detach-iso", "12")
	want := []string{
		"POST /cloud/v1/servers/12/actions/attach_iso custom:9",
		"POST /cloud/v1/servers/12/actions/attach_iso custom:9",
		"POST /cloud/v1/servers/12/actions/detach_iso -",
	}
	if strings.Join(got, ",") != strings.Join(want, ",") {
		t.Errorf("requests = %q, want %q", got, want)
	}
	for _, bad := range []string{"ubuntu-24.04", "snapshot:4", "custom:x"} {
		if err := runCloudErr(t, "servers", "attach-iso", "12", "--image", bad); err == nil {
			t.Errorf("--image %s: no error", bad)
		}
	}
}

func TestCloudShowsISOAndMedia(t *testing.T) {
	cloudTestServer(t, "table", func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/cloud/v1/servers/12":
			_ = json.NewEncoder(w).Encode(map[string]any{"data": map[string]any{"id": 12, "name": "web", "iso": "custom:9"}})
		case "/cloud/v1/images":
			_ = json.NewEncoder(w).Encode(map[string]any{"data": []any{
				map[string]any{"id": 9, "image": "custom:9", "type": "custom", "media": "iso", "name": "inst"},
			}})
		}
	})
	if out := runCaptured(t, newCloudCmd(), "servers", "get", "12"); !strings.Contains(out, "ISO") || !strings.Contains(out, "custom:9") {
		t.Errorf("server get lacks the ISO:\n%s", out)
	}
	if out := runCaptured(t, newCloudCmd(), "images", "list", "--type", "custom"); !strings.Contains(out, "MEDIA") || !strings.Contains(out, "| iso ") {
		t.Errorf("image list lacks the media:\n%s", out)
	}
}
