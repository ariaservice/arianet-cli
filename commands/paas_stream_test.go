package commands

import (
	"bytes"
	"fmt"
	"net/http"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/ariaservice/arianet-cli/internal/api"
)

// sseScript serves each connection to a stream one list of events (id,
// event, data) and then ends that connection; the Last-Event-ID of each
// connection is kept.
type sseScript struct {
	mu      sync.Mutex
	conns   [][][3]string
	lastIDs []string
	queries []string
}

func (s *sseScript) serve(t *testing.T) func(w http.ResponseWriter, r *http.Request) {
	return func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("Accept") != "text/event-stream" {
			t.Errorf("stream request Accept = %q", r.Header.Get("Accept"))
		}
		s.mu.Lock()
		s.lastIDs = append(s.lastIDs, r.Header.Get("Last-Event-ID"))
		s.queries = append(s.queries, r.URL.Path+"?"+r.URL.RawQuery)
		var evs [][3]string
		if len(s.conns) > 0 {
			evs, s.conns = s.conns[0], s.conns[1:]
		}
		s.mu.Unlock()
		w.Header().Set("Content-Type", "text/event-stream")
		w.WriteHeader(http.StatusOK)
		fmt.Fprint(w, ": hello\n\n")
		for _, e := range evs {
			if e[0] != "" {
				fmt.Fprintf(w, "id: %s\n", e[0])
			}
			fmt.Fprintf(w, "event: %s\ndata: %s\n\n", e[1], e[2])
			w.(http.Flusher).Flush()
		}
	}
}

func shortStreamBackoff(t *testing.T) {
	old := paasStreamBackoff
	paasStreamBackoff = time.Millisecond
	t.Cleanup(func() { paasStreamBackoff = old })
}

func TestPaaSDeployFollowsTheBuildOverOneStream(t *testing.T) {
	f := newPaaSFake(t)
	sc := &sseScript{conns: [][][3]string{{
		{"", "ready", `{"app":"shop"}`},
		{"9.0", "build.status", `{"id":17,"status":"building"}`},
		{"9.7", "build.log", `{"build_id":17,"offset":0,"text":"step 1\n"}`},
		// A repeat (e.g. after a reconnect) prints only what is new.
		{"9.14", "build.log", `{"build_id":17,"offset":0,"text":"step 1\nstep 2\n"}`},
		{"10.14", "build.status", `{"id":17,"status":"succeeded"}`},
	}}}
	f.stream = sc.serve(t)
	var trace bytes.Buffer
	api.Trace = &trace
	t.Cleanup(func() { api.Trace = nil })
	out := runCaptured(t, newPaaSCmd(), "deploy", "--dir", appDir(t, nil), "--app", "shop")
	got := f.take()
	for _, g := range got {
		if strings.Contains(g, "/builds/17") {
			t.Errorf("the build is read again although it streams: %q", got)
		}
	}
	if n := strings.Count(strings.Join(got, "\n"), "/stream"); n != 1 {
		t.Errorf("want one stream connection, got %d: %q", n, got)
	}
	if strings.Count(out, "step 1") != 1 || strings.Count(out, "step 2") != 1 || !strings.Contains(out, "Live at") {
		t.Errorf("deploy output:\n%s", out)
	}
	if !strings.Contains(trace.String(), "/apps/shop/stream?build=17") || !strings.Contains(trace.String(), "text/event-stream") {
		t.Errorf("trace:\n%s", trace.String())
	}
}

func TestPaaSBuildsLogFollowResumesAfterABreak(t *testing.T) {
	f := newPaaSFake(t)
	shortStreamBackoff(t)
	sc := &sseScript{conns: [][][3]string{
		{{"3.6", "build.log", `{"build_id":17,"offset":0,"text":"one\n"}`}},
		{{"3.10", "build.log", `{"build_id":17,"offset":4,"text":"two\n"}`}, {"4.10", "build.status", `{"id":17,"status":"failed","error":"exit 1"}`}},
	}}
	f.stream = sc.serve(t)
	var note bytes.Buffer
	verbose, verboseOut = true, &note
	t.Cleanup(func() { verbose, verboseOut = false, nil })
	out := runCaptured(t, newPaaSCmd(), "builds", "log", "17", "--app", "shop", "--follow")
	if strings.Count(out, "one") != 1 || strings.Count(out, "two") != 1 || !strings.Contains(out, "Build 17: failed: exit 1") {
		t.Errorf("follow output:\n%s", out)
	}
	if len(sc.lastIDs) != 2 || sc.lastIDs[0] != "" || sc.lastIDs[1] != "3.6" {
		t.Errorf("Last-Event-ID per connection = %q", sc.lastIDs)
	}
	if !strings.Contains(note.String(), "over one event stream") {
		t.Errorf("verbose note: %q", note.String())
	}
	for _, g := range f.take() {
		if !strings.Contains(g, "/stream") {
			t.Errorf("follow read %q besides the stream", g)
		}
	}
}

func TestPaaSBuildsLogFollowFallsBackWithANote(t *testing.T) {
	f := newPaaSFake(t)
	var note bytes.Buffer
	verbose, verboseOut = true, &note
	t.Cleanup(func() { verbose, verboseOut = false, nil })
	out := runCaptured(t, newPaaSCmd(), "builds", "log", "17", "--app", "shop", "--follow")
	if !strings.Contains(out, "step 1") || !strings.Contains(out, "Build 17: succeeded") {
		t.Errorf("fallback output:\n%s", out)
	}
	if !strings.Contains(note.String(), "no event stream") {
		t.Errorf("verbose note: %q", note.String())
	}
	if got := f.take(); len(got) < 2 || got[0] != "GET /apps/shop/stream?build=17" {
		t.Errorf("requests: %q", got)
	}
}

func TestPaaSWaitRunningFollowsTheServices(t *testing.T) {
	f := newPaaSFake(t)
	f.services = `[` + strings.Replace(paasSvcJSON, `"status":"running"`, `"status":"deploying"`, 1) + `]`
	sc := &sseScript{conns: [][][3]string{{
		{"5.0", "service.status", `{"service":"web","status":"deploying","previous":null}`},
		{"6.0", "service.status", `{"service":"web","status":"running","previous":"deploying"}`},
	}}}
	sc2 := sc.serve(t)
	f.stream = func(w http.ResponseWriter, r *http.Request) {
		f.mu.Lock()
		f.services = "[" + paasSvcJSON + "]"
		f.mu.Unlock()
		sc2(w, r)
	}
	a, err := (&paas{}).waitRunning(mustPaaSClient(t), "shop", time.Now().Add(time.Minute))
	if err != nil || a == nil || a.Services[0].Status != "running" {
		t.Fatalf("waitRunning = %+v, %v", a, err)
	}
	if got := f.take(); strings.Join(got, "\n") != "GET /apps/shop\nGET /apps/shop/stream\nGET /apps/shop" {
		t.Errorf("requests: %q", got)
	}

	// A service that fails ends the wait with the stream's reason.
	f.services = `[` + strings.Replace(paasSvcJSON, `"status":"running"`, `"status":"deploying"`, 1) + `]`
	sc.conns = [][][3]string{{{"7.0", "service.status", `{"service":"web","status":"failed","reason":"CrashLoopBackOff"}`}}}
	f.stream = sc.serve(t)
	if _, err := (&paas{}).waitRunning(mustPaaSClient(t), "shop", time.Now().Add(time.Minute)); err == nil || !strings.Contains(err.Error(), "CrashLoopBackOff") {
		t.Errorf("failed service: %v", err)
	}
}

// A template's services start "created" (their images still to import): the
// deploy waits for them instead of printing the URL at once (2027-01-01).
func TestPaaSWaitRunningWaitsForCreatedServices(t *testing.T) {
	f := newPaaSFake(t)
	f.services = `[` + strings.Replace(paasSvcJSON, `"status":"running"`, `"status":"created"`, 1) + `]`
	sc := &sseScript{conns: [][][3]string{{
		{"5.0", "service.status", `{"service":"web","status":"building","previous":"created"}`},
		{"6.0", "service.status", `{"service":"web","status":"running","previous":"deploying"}`},
	}}}
	sc2 := sc.serve(t)
	f.stream = func(w http.ResponseWriter, r *http.Request) {
		f.mu.Lock()
		f.services = "[" + paasSvcJSON + "]"
		f.mu.Unlock()
		sc2(w, r)
	}
	a, err := (&paas{}).waitRunning(mustPaaSClient(t), "shop", time.Now().Add(time.Minute))
	if err != nil || a == nil || a.Services[0].Status != "running" {
		t.Fatalf("waitRunning = %+v, %v", a, err)
	}
	if got := f.take(); strings.Join(got, "\n") != "GET /apps/shop\nGET /apps/shop/stream\nGET /apps/shop" {
		t.Errorf("a created service is waited for over the stream, requests: %q", got)
	}
}

func TestPaaSLogsFollowStreams(t *testing.T) {
	f := newPaaSFake(t)
	t1 := time.Now().UTC().Add(-time.Minute).Truncate(time.Second)
	f.logs = []string{`{"data":[{"time":"` + t1.Format(time.RFC3339) + `","service":"web","instance":"web-1","line":"hello"}]}`}
	t2 := t1.Add(time.Second)
	sc := &sseScript{conns: [][][3]string{{
		{"1", "log", `{"time":"` + t2.Format(time.RFC3339) + `","service":"web","instance":"web-1","line":"again"}`},
		{"2", "log", `{"time":"` + t2.Add(time.Second).Format(time.RFC3339) + `","service":"web","instance":"web-1","line":"third"}`},
	}}}
	f.stream = sc.serve(t)
	n := 0
	paasLogFollowDone = func() bool { n++; return n >= 2 }
	t.Cleanup(func() { paasLogFollowDone = nil })
	out := runCaptured(t, newPaaSCmd(), "logs", "--app", "shop", "--service", "web", "--follow")
	for _, w := range []string{"hello", "again", "third"} {
		if strings.Count(out, w) != 1 {
			t.Errorf("%q printed %d times:\n%s", w, strings.Count(out, w), out)
		}
	}
	got := f.take()
	if len(got) != 2 || !strings.HasPrefix(got[1], "GET /apps/shop/logs/stream?") || !strings.Contains(got[1], "service=web") || !strings.Contains(got[1], "since=") {
		t.Errorf("logs requests: %q", got)
	}
}

func mustPaaSClient(t *testing.T) *api.CloudClient {
	t.Helper()
	cc := (&product{name: "arianet paas", prefix: api.PaaSPrefix}).client()
	if cc == nil {
		t.Fatal("no client")
	}
	return cc
}
