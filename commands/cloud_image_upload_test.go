package commands

import (
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"
)

// fakeImageUpload is the cloud API's side of one custom image upload.
type fakeImageUpload struct {
	t         *testing.T
	mu        sync.Mutex
	size      int64
	pieceSize int64
	got       []byte
	puts      []string // "offset+len" of every PUT, in order
	// hook answers a PUT itself when it returns true (to inject failures).
	hook func(w http.ResponseWriter, offset int64, n int) bool
}

func (f *fakeImageUpload) state() map[string]any {
	st := "uploading"
	if int64(len(f.got)) == f.size {
		st = "processing"
	}
	return map[string]any{"size": f.size, "received": len(f.got), "piece_size": f.pieceSize, "state": st}
}

func (f *fakeImageUpload) serve(w http.ResponseWriter, r *http.Request) bool {
	if r.URL.Path != "/cloud/v1/images/9/upload" {
		return false
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	if r.Method == http.MethodGet {
		_ = json.NewEncoder(w).Encode(map[string]any{"data": f.state()})
		return true
	}
	if r.Method != http.MethodPut {
		return false
	}
	if ct := r.Header.Get("Content-Type"); ct != "application/octet-stream" {
		f.t.Errorf("Content-Type = %q", ct)
	}
	offset, err := strconv.ParseInt(r.URL.Query().Get("offset"), 10, 64)
	if err != nil {
		f.t.Errorf("offset = %q", r.URL.Query().Get("offset"))
	}
	body, _ := io.ReadAll(r.Body)
	if r.ContentLength != int64(len(body)) {
		f.t.Errorf("Content-Length %d, body %d bytes", r.ContentLength, len(body))
	}
	f.puts = append(f.puts, fmt.Sprintf("%d+%d", offset, len(body)))
	if f.hook != nil && f.hook(w, offset, len(body)) {
		return true
	}
	if offset != int64(len(f.got)) {
		w.WriteHeader(http.StatusConflict)
		_ = json.NewEncoder(w).Encode(map[string]any{"code": "wrong_offset", "error": "wrong offset", "received": len(f.got)})
		return true
	}
	f.got = append(f.got, body...)
	_ = json.NewEncoder(w).Encode(map[string]any{"data": f.state()})
	return true
}

func writeImageFile(t *testing.T, content string) string {
	t.Helper()
	p := filepath.Join(t.TempDir(), "disk.qcow2")
	if err := os.WriteFile(p, []byte(content), 0o600); err != nil {
		t.Fatal(err)
	}
	return p
}

func noUploadSleep(t *testing.T) *[]time.Duration {
	t.Helper()
	var waits []time.Duration
	old := imageUploadSleep
	imageUploadSleep = func(d time.Duration) { waits = append(waits, d) }
	t.Cleanup(func() { imageUploadSleep = old })
	return &waits
}

func TestCloudImageImportFileUploadsPiecesInOrderAndRetriesA500(t *testing.T) {
	const content = "0123456789"
	waits := noUploadSleep(t)
	up := &fakeImageUpload{t: t, size: 10, pieceSize: 4}
	failed := false
	up.hook = func(w http.ResponseWriter, offset int64, _ int) bool {
		if offset == 4 && !failed {
			failed = true
			w.WriteHeader(http.StatusInternalServerError)
			_ = json.NewEncoder(w).Encode(map[string]any{"error": "boom"})
			return true
		}
		return false
	}
	cloudTestServer(t, "json", func(w http.ResponseWriter, r *http.Request) {
		if up.serve(w, r) {
			return
		}
		if r.Method == http.MethodPost && r.URL.Path == "/cloud/v1/images" {
			var body map[string]any
			_ = json.NewDecoder(r.Body).Decode(&body)
			if _, has := body["url"]; has {
				t.Errorf("url sent with --file: %v", body)
			}
			u, _ := body["upload"].(map[string]any)
			if u["size"] != float64(10) || u["file_name"] != "disk.qcow2" {
				t.Errorf("upload = %v", body["upload"])
			}
			if body["name"] != "debian-12" || body["os_type"] != "linux" || body["boot_mode"] != "bios" {
				t.Errorf("body = %v", body)
			}
			w.WriteHeader(http.StatusCreated)
			_ = json.NewEncoder(w).Encode(map[string]any{
				"data":      map[string]any{"id": 9, "image": "custom:9", "name": "debian-12", "status": "uploading"},
				"action_id": 81,
				"upload":    map[string]any{"size": 10, "received": 0, "piece_size": 4, "state": "uploading"},
			})
			return
		}
		t.Errorf("unexpected %s %s", r.Method, r.URL)
		w.WriteHeader(404)
	})

	out := runCaptured(t, newCloudCmd(), "images", "import", "--name", "debian-12", "--file", writeImageFile(t, content),
		"--datacenter", "eu-central-1", "--os-type", "linux", "--boot-mode", "bios")

	if string(up.got) != content {
		t.Errorf("server got %q", up.got)
	}
	if want := "0+4 4+4 4+4 8+2"; strings.Join(up.puts, " ") != want {
		t.Errorf("PUTs = %v, want %s", up.puts, want)
	}
	if len(*waits) != 1 {
		t.Errorf("waits = %v, want one backoff", *waits)
	}
	var resp struct {
		Data     map[string]any   `json:"data"`
		ActionID int64            `json:"action_id"`
		Upload   imageUploadState `json:"upload"`
	}
	if err := json.Unmarshal([]byte(out), &resp); err != nil {
		t.Fatalf("output is not one JSON document: %v\n%s", err, out)
	}
	if resp.Data["image"] != "custom:9" || resp.ActionID != 81 || resp.Upload.State != "processing" || resp.Upload.Received != 10 {
		t.Errorf("resp = %+v", resp)
	}
}

func TestCloudImageUploadJumpsToTheOffsetTheAPIHas(t *testing.T) {
	noUploadSleep(t)
	up := &fakeImageUpload{t: t, size: 10, pieceSize: 4}
	jumped := false
	up.hook = func(w http.ResponseWriter, offset int64, n int) bool {
		// The second piece's first two bytes arrived but its answer was a
		// wrong_offset: the API has 6 bytes, so the CLI goes on from 6.
		if offset == 4 && !jumped {
			jumped = true
			up.got = append(up.got, []byte("45")...)
			w.WriteHeader(http.StatusConflict)
			_ = json.NewEncoder(w).Encode(map[string]any{"code": "wrong_offset", "error": "wrong offset", "received": 6})
			return true
		}
		return false
	}
	cloudTestServer(t, "json", func(w http.ResponseWriter, r *http.Request) {
		if !up.serve(w, r) {
			t.Errorf("unexpected %s %s", r.Method, r.URL)
		}
	})
	st, err := uploadImagePieces(requireCloud(), 9, strings.NewReader("0123456789"),
		imageUploadState{Size: 10, PieceSize: 4, State: "uploading"}, nil)
	if err != nil {
		t.Fatal(err)
	}
	if string(up.got) != "0123456789" || st.State != "processing" {
		t.Errorf("got %q, state %+v", up.got, st)
	}
	if want := "0+4 4+4 6+4"; strings.Join(up.puts, " ") != want {
		t.Errorf("PUTs = %v, want %s", up.puts, want)
	}
}

func TestCloudImageUploadStopsWhenClosedOrRefused(t *testing.T) {
	noUploadSleep(t)
	for code, status := range map[string]int{"upload_closed": http.StatusConflict, "too_large": http.StatusUnprocessableEntity} {
		up := &fakeImageUpload{t: t, size: 10, pieceSize: 4}
		up.hook = func(w http.ResponseWriter, _ int64, _ int) bool {
			w.WriteHeader(status)
			_ = json.NewEncoder(w).Encode(map[string]any{"code": code, "error": "no"})
			return true
		}
		cloudTestServer(t, "json", func(w http.ResponseWriter, r *http.Request) {
			if !up.serve(w, r) {
				t.Errorf("unexpected %s %s", r.Method, r.URL)
			}
		})
		_, err := uploadImagePieces(requireCloud(), 9, strings.NewReader("0123456789"),
			imageUploadState{Size: 10, PieceSize: 4, State: "uploading"}, nil)
		if err == nil || len(up.puts) != 1 {
			t.Errorf("%s: err = %v, puts = %v", code, err, up.puts)
		}
	}
}

func TestCloudImageUploadGivesUpAfterRetries(t *testing.T) {
	waits := noUploadSleep(t)
	up := &fakeImageUpload{t: t, size: 10, pieceSize: 4}
	up.hook = func(w http.ResponseWriter, _ int64, _ int) bool {
		w.WriteHeader(http.StatusConflict)
		_ = json.NewEncoder(w).Encode(map[string]any{"code": "upload_busy", "error": "busy"})
		return true
	}
	cloudTestServer(t, "json", func(w http.ResponseWriter, r *http.Request) {
		if !up.serve(w, r) {
			t.Errorf("unexpected %s %s", r.Method, r.URL)
		}
	})
	_, err := uploadImagePieces(requireCloud(), 9, strings.NewReader("0123456789"),
		imageUploadState{Size: 10, PieceSize: 4, State: "uploading"}, nil)
	if err == nil || len(up.puts) != imageUploadRetries+1 || len(*waits) != imageUploadRetries {
		t.Errorf("err = %v, puts = %d, waits = %v", err, len(up.puts), *waits)
	}
}

func TestCloudImageUploadResumeContinuesFromReceived(t *testing.T) {
	noUploadSleep(t)
	up := &fakeImageUpload{t: t, size: 10, pieceSize: 4, got: []byte("0123")}
	cloudTestServer(t, "table", func(w http.ResponseWriter, r *http.Request) {
		if !up.serve(w, r) {
			t.Errorf("unexpected %s %s", r.Method, r.URL)
		}
	})
	out := runCaptured(t, newCloudCmd(), "custom-images", "upload-resume", "9", "--file", writeImageFile(t, "0123456789"))
	if string(up.got) != "0123456789" {
		t.Errorf("server got %q", up.got)
	}
	if want := "4+4 8+2"; strings.Join(up.puts, " ") != want {
		t.Errorf("PUTs = %v, want %s", up.puts, want)
	}
	if !strings.Contains(out, "being imported") || !strings.Contains(out, "custom-images get 9") {
		t.Errorf("out = %s", out)
	}
}

// runCloudErr runs a cloud command and returns its error, output discarded.
func runCloudErr(t *testing.T, args ...string) error {
	t.Helper()
	devNull, _ := os.Open(os.DevNull)
	oldOut, oldErr := os.Stdout, os.Stderr
	os.Stdout, os.Stderr = devNull, devNull
	defer func() {
		os.Stdout, os.Stderr = oldOut, oldErr
		_ = devNull.Close()
	}()
	cmd := newCloudCmd()
	cmd.SetArgs(args)
	cmd.SetOut(io.Discard)
	cmd.SetErr(io.Discard)
	return cmd.Execute()
}

func TestCloudImageUploadResumeRefusesAnotherFile(t *testing.T) {
	up := &fakeImageUpload{t: t, size: 10, pieceSize: 4, got: []byte("0123")}
	cloudTestServer(t, "table", func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodGet || !up.serve(w, r) {
			t.Errorf("unexpected %s %s", r.Method, r.URL)
		}
	})
	err := runCloudErr(t, "images", "upload-resume", "9", "--file", writeImageFile(t, "012345678"))
	if err == nil || !strings.Contains(err.Error(), "same file") {
		t.Errorf("err = %v", err)
	}
}

func TestCloudImageImportNeedsExactlyOneOfURLAndFile(t *testing.T) {
	cloudTestServer(t, "table", func(w http.ResponseWriter, r *http.Request) {
		t.Errorf("no request expected, got %s %s", r.Method, r.URL)
	})
	base := []string{"images", "import", "--name", "x", "--datacenter", "eu", "--os-type", "linux", "--boot-mode", "bios"}
	file := writeImageFile(t, "data")
	for name, extra := range map[string][]string{
		"both":    {"--url", "https://example.com/a.qcow2", "--file", file},
		"neither": {},
	} {
		if err := runCloudErr(t, append(append([]string{}, base...), extra...)...); err == nil {
			t.Errorf("%s: no error", name)
		}
	}
	empty := filepath.Join(t.TempDir(), "empty.raw")
	_ = os.WriteFile(empty, nil, 0o600)
	if err := runCloudErr(t, append(append([]string{}, base...), "--file", empty)...); err == nil || !strings.Contains(err.Error(), "empty") {
		t.Errorf("empty file: err = %v", err)
	}
}

func TestUploadProgressLine(t *testing.T) {
	line := uploadProgressLine(30<<20, 10<<20, 100<<20, 2*time.Second)
	for _, want := range []string{"30%", "30.0 MiB / 100.0 MiB", "10.0 MiB/s", "ETA 0:07"} {
		if !strings.Contains(line, want) {
			t.Errorf("line %q lacks %q", line, want)
		}
	}
}
