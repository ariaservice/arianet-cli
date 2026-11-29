package engine

import "github.com/ariaservice/arianet-cli/pkg/mcp/catalog"

// ToolFilter decides which tools a session serves. A tool it refuses is
// neither listed nor callable, and search_api, describe_api and call_api
// do not reach it either.
type ToolFilter interface {
	Allow(t *Tool) bool
}

// Filter is the ToolFilter of a connection: what its granted scopes allow,
// in the products and safety classes it may use.
type Filter struct {
	// Scopes are the granted token scopes. nil does not filter by scope; a
	// tool needs one of its scopes granted, and an operation without scopes
	// that is not public (only an unrestricted token may call it) is
	// refused.
	Scopes []string
	// Products limits the API tools to these product keys (nil: all).
	Products []string
	// Classes are the allowed safety classes (catalog.ClassRead, ...; nil:
	// all).
	Classes []string
}

// Allow implements ToolFilter.
func (f Filter) Allow(t *Tool) bool {
	if len(f.Classes) > 0 && !contains(f.Classes, t.Class) {
		return false
	}
	if t.Product != "" && len(f.Products) > 0 && !contains(f.Products, t.Product) {
		return false
	}
	if f.Scopes == nil {
		return true
	}
	if len(t.Scopes) == 0 {
		return t.Gen == nil || t.Gen.Public
	}
	for _, s := range t.Scopes {
		if contains(f.Scopes, s) {
			return true
		}
	}
	return false
}

// ReadOnlyClasses is the Classes of a filter that allows only reads.
var ReadOnlyClasses = []string{catalog.ClassRead}

func contains(list []string, s string) bool {
	for _, x := range list {
		if x == s {
			return true
		}
	}
	return false
}
