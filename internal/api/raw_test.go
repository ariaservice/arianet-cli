package api

import (
	"context"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"
)

func TestRaw(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/baas/v1/ok":
			if r.Header.Get("Arianet-Region") != "iran-1" || !strings.HasSuffix(r.Header.Get("User-Agent"), "(mcp)") || r.Header.Get("Authorization") != "Bearer tok" {
				t.Errorf("headers: %v", r.Header)
			}
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write([]byte(`{"data":1}`))
		case "/baas/v1/bad":
			w.WriteHeader(422)
			_, _ = w.Write([]byte(`{"error":"name taken","code":"conflict"}`))
		case "/baas/v1/events":
			w.Header().Set("Content-Type", "text/event-stream")
			w.(http.Flusher).Flush()
			_, _ = w.Write([]byte("data: one\n\n"))
			w.(http.Flusher).Flush()
			<-r.Context().Done()
		}
	}))
	defer srv.Close()
	cc := New(srv.URL, "tok").Product(BaaSPrefix, "iran-1")
	ctx := context.Background()

	resp, err := cc.Raw(ctx, RawRequest{Method: "GET", Path: "/ok", Agent: "mcp"})
	if err != nil || string(resp.Body) != `{"data":1}` || resp.Status != 200 {
		t.Fatalf("ok: %v %+v", err, resp)
	}
	_, err = cc.Raw(ctx, RawRequest{Method: "POST", Path: "/bad"})
	apiErr, ok := err.(*APIError)
	if !ok || apiErr.Status != 422 || apiErr.Message != "name taken" {
		t.Fatalf("error: %v", err)
	}
	start := time.Now()
	resp, err = cc.Raw(ctx, RawRequest{Method: "GET", Path: "/events", StreamFor: 200 * time.Millisecond})
	if err != nil || !strings.Contains(string(resp.Body), "data: one") || !resp.Truncated || time.Since(start) > 5*time.Second {
		t.Fatalf("stream: %v %+v", err, resp)
	}
}
