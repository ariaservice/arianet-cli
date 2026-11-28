package api

import (
	"bytes"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strings"

	"github.com/ariaservice/arianet-cli/pkg/version"
)

// At is a client for another base URL with the same token, redirect policy
// and limits: a product API reached directly instead of through the
// gateway (a local development stack).
func (c *Client) At(baseURL string) *Client {
	return &Client{baseURL: strings.TrimRight(baseURL, "/"), token: c.token, httpClient: c.httpClient}
}

// transferClient has no overall timeout: an upload or download takes as
// long as the file needs. The redirect policy still keeps the token home.
func (cc *CloudClient) transferClient() *http.Client {
	return &http.Client{CheckRedirect: refuseUnsafeRedirect, Transport: cc.c.httpClient.Transport}
}

func (cc *CloudClient) transferRequest(method, path string, query url.Values, body io.Reader) (*http.Request, error) {
	req, err := http.NewRequest(method, cc.URL(path, query), body)
	if err != nil {
		return nil, fmt.Errorf("build request: %w", err)
	}
	if cc.c.token != "" {
		req.Header.Set("Authorization", "Bearer "+cc.c.token)
	}
	req.Header.Set("User-Agent", "arianet-cli/"+version.Version)
	for k, v := range cc.headers {
		req.Header.Set(k, v)
	}
	return req, nil
}

// Upload sends body (size bytes, or -1 when unknown) as the raw request
// body with contentType, and decodes the JSON answer into out.
func (cc *CloudClient) Upload(method, path string, query url.Values, body io.Reader, size int64, contentType string, out any) error {
	req, err := cc.transferRequest(method, path, query, body)
	if err != nil {
		return err
	}
	req.ContentLength = size
	if contentType == "" {
		contentType = "application/octet-stream"
	}
	req.Header.Set("Content-Type", contentType)
	req.Header.Set("Accept", "application/json")
	resp, err := cc.transferClient().Do(req)
	if err != nil {
		return &transportError{err}
	}
	defer func() { _ = resp.Body.Close() }()
	raw, err := io.ReadAll(io.LimitReader(resp.Body, maxResponseBytes))
	if err != nil {
		return &transportError{err}
	}
	if resp.StatusCode >= 300 {
		return cloudError(resp, raw)
	}
	if out == nil || len(strings.TrimSpace(string(raw))) == 0 {
		return nil
	}
	if rawOut, ok := out.(*json.RawMessage); ok {
		*rawOut = append((*rawOut)[:0], raw...)
		return nil
	}
	if err := json.Unmarshal(raw, out); err != nil {
		return badResponse(resp)
	}
	return nil
}

// Download streams a GET answer's body into w and returns the bytes written.
func (cc *CloudClient) Download(path string, query url.Values, w io.Writer) (int64, error) {
	return cc.DownloadWith(http.MethodGet, path, query, nil, w)
}

// DownloadWith streams the answer's body of a request with method and, when
// body is not nil, body as its JSON into w (e.g. a CSV export of a query).
func (cc *CloudClient) DownloadWith(method, path string, query url.Values, body any, w io.Writer) (int64, error) {
	var rd io.Reader
	if body != nil {
		b, err := json.Marshal(body)
		if err != nil {
			return 0, fmt.Errorf("encode request: %w", err)
		}
		rd = bytes.NewReader(b)
	}
	req, err := cc.transferRequest(method, path, query, rd)
	if err != nil {
		return 0, err
	}
	if body != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	resp, err := cc.transferClient().Do(req)
	if err != nil {
		return 0, &transportError{err}
	}
	defer func() { _ = resp.Body.Close() }()
	if resp.StatusCode >= 300 {
		raw, _ := io.ReadAll(io.LimitReader(resp.Body, maxResponseBytes))
		return 0, cloudError(resp, raw)
	}
	n, err := io.Copy(w, resp.Body)
	if err != nil {
		return n, fmt.Errorf("download: %w", err)
	}
	return n, nil
}

// UploadTo sends body (size bytes) to an absolute upload URL the API handed
// out (e.g. a BaaS site deployment's), whose token is in the URL itself: no
// Authorization header, no product headers, and no redirect is followed. The
// URL must be https unless the API itself is reached over http (a local
// stack). headers are the ones the API named for the upload.
func (cc *CloudClient) UploadTo(method, rawURL string, headers map[string]string, body io.Reader, size int64, out any) error {
	u, err := url.Parse(rawURL)
	if err != nil || u.Host == "" || (u.Scheme != "https" && u.Scheme != "http") {
		return fmt.Errorf("the API answered an invalid upload URL")
	}
	if u.Scheme == "http" && !strings.HasPrefix(cc.c.baseURL, "http://") {
		return fmt.Errorf("refusing to upload over plain http to %s", u.Host)
	}
	req, err := http.NewRequest(method, u.String(), body)
	if err != nil {
		return fmt.Errorf("build request: %w", err)
	}
	req.ContentLength = size
	req.Header.Set("User-Agent", "arianet-cli/"+version.Version)
	req.Header.Set("Accept", "application/json")
	for k, v := range headers {
		req.Header.Set(k, v)
	}
	if req.Header.Get("Content-Type") == "" {
		req.Header.Set("Content-Type", "application/octet-stream")
	}
	client := &http.Client{
		Transport:     cc.c.httpClient.Transport,
		CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse },
	}
	resp, err := client.Do(req)
	if err != nil {
		return &transportError{err}
	}
	defer func() { _ = resp.Body.Close() }()
	raw, err := io.ReadAll(io.LimitReader(resp.Body, maxResponseBytes))
	if err != nil {
		return &transportError{err}
	}
	if resp.StatusCode >= 300 {
		return cloudError(resp, raw)
	}
	if out == nil || len(bytes.TrimSpace(raw)) == 0 {
		return nil
	}
	if rawOut, ok := out.(*json.RawMessage); ok {
		*rawOut = append((*rawOut)[:0], raw...)
		return nil
	}
	if err := json.Unmarshal(raw, out); err != nil {
		return badResponse(resp)
	}
	return nil
}
