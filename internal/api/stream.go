package api

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strings"
	"time"

	"github.com/ariaservice/arianet-cli/pkg/version"
)

// Event streams (arianet-infra-tasks#6092): a product answers what a client
// follows (a build, a deploy, live logs) as server-sent events, so the CLI
// holds one connection instead of reading the resource again and again.

// ErrNoStream means the server has no event stream there (an older
// install): the caller may fall back to reading the resource.
var ErrNoStream = errors.New("the server has no event stream for this")

// Event is one server-sent event.
type Event struct {
	ID    string
	Event string
	Data  []byte
}

// EventStream is an open stream; Next reads it event by event.
type EventStream struct {
	body io.ReadCloser
	r    *bufio.Reader
}

// Stream opens the server-sent event stream at path (under the client's
// prefix), resuming after lastID when it is set. A refusal is an
// *APIError; ErrNoStream (wrapped) when the server answers no stream.
func (cc *CloudClient) Stream(ctx context.Context, path string, q url.Values, lastID string) (*EventStream, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, cc.URL(path, q), nil)
	if err != nil {
		return nil, fmt.Errorf("build request: %w", err)
	}
	if cc.c.token != "" {
		req.Header.Set("Authorization", "Bearer "+cc.c.token)
	}
	req.Header.Set("User-Agent", "arianet-cli/"+version.Version)
	req.Header.Set("Accept", "text/event-stream")
	req.Header.Set("Cache-Control", "no-cache")
	if lastID != "" {
		req.Header.Set("Last-Event-ID", lastID)
	}
	for k, v := range cc.headers {
		req.Header.Set(k, v)
	}
	// The client's own timeout would cut the stream; ctx bounds it.
	hc := &http.Client{CheckRedirect: refuseUnsafeRedirect, Transport: cc.c.httpClient.Transport}
	resp, err := hc.Do(req)
	if err != nil {
		if ctx.Err() != nil {
			return nil, ctx.Err()
		}
		return nil, &transportError{err}
	}
	ct := resp.Header.Get("Content-Type")
	if resp.StatusCode < 300 && strings.HasPrefix(ct, "text/event-stream") {
		return &EventStream{body: resp.Body, r: bufio.NewReaderSize(resp.Body, 64<<10)}, nil
	}
	defer resp.Body.Close()
	raw, _ := io.ReadAll(io.LimitReader(resp.Body, 64<<10))
	switch {
	case resp.StatusCode < 300:
		return nil, fmt.Errorf("%w (answered %s)", ErrNoStream, ct)
	case resp.StatusCode == http.StatusNotImplemented, resp.StatusCode == http.StatusMethodNotAllowed:
		return nil, fmt.Errorf("%w (answered %d)", ErrNoStream, resp.StatusCode)
	case resp.StatusCode == http.StatusTooManyRequests:
		// Every event stream of the token is in use (the panel's tabs, another
		// deploy): the command follows by reading again instead of failing.
		return nil, fmt.Errorf("%w (answered 429: every event stream of this token is open)", ErrNoStream)
	case resp.StatusCode == http.StatusNotFound && !hasErrorCode(raw):
		// No such route (an older install), not a resource that is not found.
		return nil, fmt.Errorf("%w (answered 404)", ErrNoStream)
	}
	return nil, cloudError(resp, raw)
}

// hasErrorCode is whether an answer is the services' JSON error, with a code.
func hasErrorCode(raw []byte) bool {
	var e struct {
		Code string `json:"code"`
	}
	return json.Unmarshal(raw, &e) == nil && e.Code != ""
}

// Next is the next event (comments and heartbeats skipped); io.EOF when
// the server ended the stream.
func (s *EventStream) Next() (Event, error) {
	var ev Event
	var data [][]byte
	for {
		line, err := s.r.ReadBytes('\n')
		if err != nil {
			if errors.Is(err, io.EOF) {
				return Event{}, io.EOF
			}
			return Event{}, &transportError{err}
		}
		line = bytes.TrimRight(line, "\r\n")
		if len(line) == 0 {
			if ev.Event == "" && len(data) == 0 {
				continue // a heartbeat, or an event without a name or data
			}
			if ev.Event == "" {
				ev.Event = "message"
			}
			ev.Data = bytes.Join(data, []byte("\n"))
			return ev, nil
		}
		if line[0] == ':' {
			continue
		}
		field, value, _ := bytes.Cut(line, []byte(":"))
		value = bytes.TrimPrefix(value, []byte(" "))
		switch string(field) {
		case "id":
			ev.ID = string(value)
		case "event":
			ev.Event = string(value)
		case "data":
			data = append(data, append([]byte(nil), value...))
		}
	}
}

// Close ends the stream.
func (s *EventStream) Close() error { return s.body.Close() }

// IsNoStream reports whether err is ErrNoStream.
func IsNoStream(err error) bool { return errors.Is(err, ErrNoStream) }

// Trace, when set (--verbose), gets one line per request and per answer.
var Trace io.Writer

// traceTransport writes each request and answer to Trace.
type traceTransport struct{ next http.RoundTripper }

func (t traceTransport) RoundTrip(r *http.Request) (*http.Response, error) {
	next := t.next
	if next == nil {
		next = http.DefaultTransport
	}
	w := Trace
	if w == nil {
		return next.RoundTrip(r)
	}
	start := time.Now()
	fmt.Fprintf(w, "> %s %s\n", r.Method, r.URL.Redacted())
	resp, err := next.RoundTrip(r)
	if err != nil {
		fmt.Fprintf(w, "< %s %s: %v\n", r.Method, r.URL.Path, err)
		return resp, err
	}
	fmt.Fprintf(w, "< %d %s (%s, %s)\n", resp.StatusCode, r.URL.Path, resp.Header.Get("Content-Type"), time.Since(start).Round(time.Millisecond))
	return resp, nil
}
