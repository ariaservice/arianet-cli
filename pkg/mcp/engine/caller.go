package engine

import (
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/url"
	"time"

	"github.com/ariaservice/arianet-cli/pkg/mcp/catalog"
)

// Caller performs an API request for a product (prefix /baas/v1, /api/v1,
// ...) in a region ("" = the product's default). The CLI calls the API with
// the user's token; a remote server calls the gateway with a token it got
// for the connection.
//
// A refusal of the API (status 300 or more) is returned as an *APIError, so
// the engine can explain it (missing scope, balance, identity).
type Caller interface {
	Call(ctx context.Context, product catalog.Product, region string, req Request) (*Response, error)
	// BaseURL is the API host, for showing the exact action.
	BaseURL() string
}

// Request is one call of a product API described by its OpenAPI
// operation: the body is sent as given.
type Request struct {
	Method      string
	Path        string // under the product prefix, e.g. /projects/12
	Query       url.Values
	Body        io.Reader // nil: no body
	BodySize    int64     // -1 when unknown
	ContentType string    // of Body
	Headers     map[string]string
	// StreamFor bounds how long a text/event-stream answer is read; the
	// events received until then are returned. Zero means 10 seconds.
	StreamFor time.Duration
	// Agent names the channel that makes the call (Options.Agent), for the
	// User-Agent and so the activity log.
	Agent string
}

// Response is the answer of a Request, whatever its content type.
type Response struct {
	Status      int
	ContentType string
	Body        []byte
	// Truncated is true when the body was cut at the response limit or a
	// stream was closed after StreamFor.
	Truncated bool
	Headers   http.Header
}

// APIError is a refusal of the API.
type APIError struct {
	Status  int
	Code    string
	Message string
	// Reason refines Code on some refusals (e.g. identity_hold).
	Reason string
	// RetryAfter is in seconds, from the Retry-After header.
	RetryAfter int
	// Body is the whole error answer, for the fields beyond error and code
	// some refusals carry (e.g. the SQL editor's sql_error).
	Body json.RawMessage
}

func (e *APIError) Error() string { return e.Message }
