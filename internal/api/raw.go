package api

import (
	"bufio"
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strings"
	"time"

	"github.com/ariaservice/arianet-cli/pkg/version"
)

// RawRequest is one call of a product API described by its OpenAPI
// operation (arianet mcp): the body is sent as given, the answer is returned
// as bytes whatever its content type.
type RawRequest struct {
	Method      string
	Path        string // under the client's prefix, e.g. /projects/12
	Query       url.Values
	Body        io.Reader // nil: no body
	BodySize    int64     // -1 when unknown
	ContentType string    // of Body
	Headers     map[string]string
	// StreamFor bounds how long a text/event-stream answer is read; the
	// events received until then are returned. Zero means 10 seconds.
	StreamFor time.Duration
	// Agent is appended to the User-Agent (e.g. "mcp"), so the activity log
	// shows which channel of the CLI made the call.
	Agent string
}

// RawResponse is the answer of a RawRequest.
type RawResponse struct {
	Status      int
	ContentType string
	Body        []byte
	// Truncated is true when the body was cut at the response limit or a
	// stream was closed after StreamFor.
	Truncated bool
	Headers   http.Header
}

// Raw performs one request. A status of 300 or more is returned as an
// *APIError read from either error shape; reads (GET) are retried like
// every other read of the CLI.
func (cc *CloudClient) Raw(ctx context.Context, r RawRequest) (*RawResponse, error) {
	retries := 0
	var payload []byte
	if r.Body != nil {
		b, err := io.ReadAll(io.LimitReader(r.Body, maxUploadBytes+1))
		if err != nil {
			return nil, fmt.Errorf("read request body: %w", err)
		}
		if len(b) > maxUploadBytes {
			return nil, fmt.Errorf("request body is larger than %d MiB", maxUploadBytes>>20)
		}
		payload = b
	}
	if r.Method == http.MethodGet {
		retries = cloudReadRetries
	}
	for attempt := 0; ; attempt++ {
		resp, err := cc.rawAttempt(ctx, r, payload)
		if err == nil || attempt >= retries || ctx.Err() != nil {
			return resp, err
		}
		wait, ok := cloudRetryWait(err, attempt)
		if !ok {
			return resp, err
		}
		select {
		case <-ctx.Done():
			return nil, ctx.Err()
		case <-time.After(wait):
		}
	}
}

// maxUploadBytes bounds a request body read into memory (a file the MCP
// server is asked to send).
const maxUploadBytes = 256 << 20

func (cc *CloudClient) rawAttempt(ctx context.Context, r RawRequest, payload []byte) (*RawResponse, error) {
	var body io.Reader
	if payload != nil {
		body = bytes.NewReader(payload)
	}
	req, err := http.NewRequestWithContext(ctx, r.Method, cc.URL(r.Path, r.Query), body)
	if err != nil {
		return nil, fmt.Errorf("build request: %w", err)
	}
	if cc.c.token != "" {
		req.Header.Set("Authorization", "Bearer "+cc.c.token)
	}
	ua := "arianet-cli/" + version.Version
	if r.Agent != "" {
		ua += " (" + r.Agent + ")"
	}
	req.Header.Set("User-Agent", ua)
	req.Header.Set("Accept", "application/json")
	if payload != nil {
		ct := r.ContentType
		if ct == "" {
			ct = "application/json"
		}
		req.Header.Set("Content-Type", ct)
	}
	for k, v := range cc.headers {
		req.Header.Set(k, v)
	}
	for k, v := range r.Headers {
		req.Header.Set(k, v)
	}

	// The client's own timeout would cut an event stream; the stream is
	// bounded by StreamFor instead, every other answer by defaultTimeout.
	hc := &http.Client{CheckRedirect: refuseUnsafeRedirect, Transport: cc.c.httpClient.Transport}
	streamFor := r.StreamFor
	if streamFor <= 0 {
		streamFor = 10 * time.Second
	}
	callCtx, cancel := context.WithTimeout(ctx, defaultTimeout+streamFor)
	defer cancel()
	req = req.WithContext(callCtx)

	resp, err := hc.Do(req)
	if err != nil {
		if ctx.Err() != nil {
			return nil, ctx.Err()
		}
		return nil, &transportError{err}
	}
	defer func() { _ = resp.Body.Close() }()

	out := &RawResponse{Status: resp.StatusCode, ContentType: resp.Header.Get("Content-Type"), Headers: resp.Header}
	if strings.HasPrefix(out.ContentType, "text/event-stream") && resp.StatusCode < 300 {
		out.Body, out.Truncated = readStream(resp.Body, streamFor)
		return out, nil
	}
	raw, err := io.ReadAll(io.LimitReader(resp.Body, maxResponseBytes+1))
	if err != nil {
		return nil, &transportError{err}
	}
	if len(raw) > maxResponseBytes {
		raw = raw[:maxResponseBytes]
		out.Truncated = true
	}
	out.Body = raw
	if resp.StatusCode >= 300 {
		return out, cloudError(resp, raw)
	}
	return out, nil
}

// readStream reads server-sent events for at most d.
func readStream(body io.Reader, d time.Duration) ([]byte, bool) {
	var buf bytes.Buffer
	done := make(chan struct{})
	lines := make(chan string)
	go func() {
		defer close(lines)
		sc := bufio.NewScanner(body)
		sc.Buffer(make([]byte, 64<<10), 1<<20)
		for sc.Scan() {
			select {
			case lines <- sc.Text():
			case <-done:
				return
			}
		}
	}()
	timer := time.NewTimer(d)
	defer timer.Stop()
	defer close(done)
	for {
		select {
		case line, ok := <-lines:
			if !ok {
				return buf.Bytes(), false
			}
			if buf.Len()+len(line) > maxResponseBytes {
				return buf.Bytes(), true
			}
			buf.WriteString(line)
			buf.WriteByte('\n')
		case <-timer.C:
			return buf.Bytes(), true
		}
	}
}

// IsTransport reports whether err is a request that got no answer.
func IsTransport(err error) bool {
	var t *transportError
	return errors.As(err, &t)
}
