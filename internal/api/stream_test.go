package api

import (
	"context"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

func TestStreamReadsEventsAndResumes(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("Last-Event-ID") != "4.2" || r.URL.Path != "/paas/v1/apps/shop/stream" || r.URL.Query().Get("build") != "9" {
			t.Errorf("request %s ?%s Last-Event-ID %q", r.URL.Path, r.URL.RawQuery, r.Header.Get("Last-Event-ID"))
		}
		w.Header().Set("Content-Type", "text/event-stream")
		_, _ = io.WriteString(w, ": heartbeat\n\nid: 5.0\nevent: build.status\ndata: {\"status\":\"building\"}\n\nevent: x\ndata: a\ndata: b\n\n")
	}))
	defer srv.Close()
	st, err := New(srv.URL, "tok").Product(PaaSPrefix, "").Stream(context.Background(), "/apps/shop/stream", map[string][]string{"build": {"9"}}, "4.2")
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()
	ev, err := st.Next()
	if err != nil || ev.ID != "5.0" || ev.Event != "build.status" || string(ev.Data) != `{"status":"building"}` {
		t.Fatalf("first event %+v %v", ev, err)
	}
	ev, err = st.Next()
	if err != nil || ev.Event != "x" || string(ev.Data) != "a\nb" {
		t.Fatalf("second event %+v %v", ev, err)
	}
	if _, err := st.Next(); !errors.Is(err, io.EOF) {
		t.Fatalf("end = %v", err)
	}
}

func TestStreamNoStreamAnswers(t *testing.T) {
	for _, c := range []struct {
		status   int
		ct, body string
		none     bool
	}{
		{200, "application/json", `{"data":[]}`, true},
		{501, "application/json", `{"error":"no","code":"streaming_unsupported"}`, true},
		{404, "text/plain", "404 page not found", true},
		{404, "application/json", `{"error":"No such app.","code":"not_found"}`, false},
		{403, "application/json", `{"error":"forbidden","code":"forbidden"}`, false},
		// Every stream of the token open: follow by reading again, do not fail.
		{429, "application/json", `{"error":"This API token has too many event streams open.","code":"too_many_streams"}`, true},
	} {
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("Content-Type", c.ct)
			w.WriteHeader(c.status)
			_, _ = io.WriteString(w, c.body)
		}))
		_, err := New(srv.URL, "tok").Product(PaaSPrefix, "").Stream(context.Background(), "/apps/shop/stream", nil, "")
		srv.Close()
		if err == nil || IsNoStream(err) != c.none {
			t.Errorf("%d %s: err %v, no stream = %v want %v", c.status, strings.Split(c.ct, ";")[0], err, IsNoStream(err), c.none)
		}
	}
}
