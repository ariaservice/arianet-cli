package api

import (
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

func TestUploadToSendsNoTokenAndReadsRefusals(t *testing.T) {
	var got []string
	up := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		b, _ := io.ReadAll(r.Body)
		got = append(got, r.Method+" "+r.URL.RequestURI()+" "+r.Header.Get("Content-Type")+" "+string(b))
		if r.Header.Get("Authorization") != "" || r.Header.Get(RegionHeader) != "" {
			t.Errorf("upload headers %v", r.Header)
		}
		w.Header().Set("Content-Type", "application/json")
		if strings.Contains(r.URL.RawQuery, "bad") {
			w.WriteHeader(http.StatusRequestEntityTooLarge)
			_, _ = io.WriteString(w, `{"code":"too_many_files","message":"The deployment has too many files."}`)
			return
		}
		if r.URL.Path == "/moved" {
			http.Redirect(w, r, "/elsewhere", http.StatusTemporaryRedirect)
			return
		}
		w.WriteHeader(http.StatusCreated)
		_, _ = io.WriteString(w, `{"deployment_id":45,"file_count":1,"bytes":3}`)
	}))
	defer up.Close()
	cc := New(up.URL, "tok").Product("/baas/v1", "thr-1")

	var out struct {
		DeploymentID int64 `json:"deployment_id"`
	}
	hdr := map[string]string{"Content-Type": "application/gzip"}
	if err := cc.UploadTo(http.MethodPut, up.URL+"/sites/v1/upload/45?token=ok", hdr, strings.NewReader("abc"), 3, &out); err != nil || out.DeploymentID != 45 {
		t.Fatalf("upload: %v %+v", err, out)
	}
	if got[0] != "PUT /sites/v1/upload/45?token=ok application/gzip abc" {
		t.Errorf("sent %q", got[0])
	}

	err := cc.UploadTo(http.MethodPut, up.URL+"/sites/v1/upload/45?token=bad", hdr, strings.NewReader("abc"), 3, nil)
	apiErr, ok := err.(*APIError)
	if !ok || apiErr.Code != "too_many_files" || apiErr.Status != 413 || !strings.Contains(apiErr.Message, "too many files") {
		t.Errorf("refusal: %#v", err)
	}

	if err := cc.UploadTo(http.MethodPut, up.URL+"/moved", hdr, strings.NewReader("abc"), 3, nil); err == nil {
		t.Error("a redirect is not followed")
	}
	if len(got) != 3 {
		t.Errorf("requests %q", got)
	}

	for _, bad := range []string{"", "/relative", "ftp://x/y", "https://"} {
		if err := cc.UploadTo(http.MethodPut, bad, hdr, strings.NewReader("abc"), 3, nil); err == nil {
			t.Errorf("%q accepted", bad)
		}
	}
	secure := New("https://api.example", "tok").Product("/baas/v1", "")
	if err := secure.UploadTo(http.MethodPut, up.URL+"/x", hdr, strings.NewReader("abc"), 3, nil); err == nil || !strings.Contains(err.Error(), "plain http") {
		t.Errorf("http upload from an https API: %v", err)
	}
}
