package catalog

import (
	"fmt"
	"go/ast"
	"go/parser"
	"go/token"
	"sort"
	"strconv"
	"strings"
)

// Gateway is what the API gateway (api.ariaservice.net) serves, read from
// its source by ScanGateway and vendored as specs/gateway.json: the legacy
// /api/v1 routes with the scope each needs, and the product APIs it relays
// (/<key>/v1/...) with their scopes and order paths.
type Gateway struct {
	Source   string         `json:"source,omitempty"`
	Legacy   []LegacyRoute  `json:"legacy"`
	Services []GatewayRelay `json:"services"`
}

// LegacyRoute is one route of /api/v1.
type LegacyRoute struct {
	Method string `json:"method"`
	Path   string `json:"path"`            // OpenAPI style: /servers/{id}
	Scope  string `json:"scope,omitempty"` // empty: any valid token
	Create bool   `json:"create,omitempty"`
}

// GatewayRelay is one product the gateway relays.
type GatewayRelay struct {
	Key         string       `json:"key"`
	Grants      []ScopeGrant `json:"grants"`
	PublicPaths []string     `json:"public_paths,omitempty"`
	CreatePaths []string     `json:"create_paths,omitempty"`
}

// ScopeGrant is a token scope and the service actions it allows.
type ScopeGrant struct {
	Scope   string   `json:"scope"`
	Actions []string `json:"actions"`
}

// Prefix is where the gateway mounts the product.
func (r GatewayRelay) Prefix() string { return "/" + r.Key + "/v1" }

// ScanGateway reads the gateway's relay table (internal/handler/service_specs.go),
// its scope names (internal/middleware/scopes.go) and its router
// (internal/router/router.go).
func ScanGateway(specsSrc, scopesSrc, routerSrc []byte) (*Gateway, error) {
	fset := token.NewFileSet()
	scopeFile, err := parser.ParseFile(fset, "scopes.go", scopesSrc, 0)
	if err != nil {
		return nil, fmt.Errorf("parse scopes.go: %w", err)
	}
	consts := map[string]string{}
	ast.Inspect(scopeFile, func(n ast.Node) bool {
		vs, ok := n.(*ast.ValueSpec)
		if !ok {
			return true
		}
		for i, name := range vs.Names {
			if i < len(vs.Values) {
				if s, ok := stringLit(vs.Values[i]); ok {
					consts[name.Name] = s
				}
			}
		}
		return true
	})
	scopeOf := func(e ast.Expr) (string, error) {
		if s, ok := stringLit(e); ok {
			return s, nil
		}
		if sel, ok := e.(*ast.SelectorExpr); ok {
			if v, ok := consts[sel.Sel.Name]; ok {
				return v, nil
			}
			return "", fmt.Errorf("unknown scope constant %s", sel.Sel.Name)
		}
		return "", fmt.Errorf("unsupported scope expression %T", e)
	}

	specFile, err := parser.ParseFile(fset, "service_specs.go", specsSrc, 0)
	if err != nil {
		return nil, fmt.Errorf("parse service_specs.go: %w", err)
	}
	vars := map[string]ast.Expr{}
	for _, d := range specFile.Decls {
		gd, ok := d.(*ast.GenDecl)
		if !ok || gd.Tok != token.VAR {
			continue
		}
		for _, s := range gd.Specs {
			vs := s.(*ast.ValueSpec)
			for i, name := range vs.Names {
				if i < len(vs.Values) {
					vars[name.Name] = vs.Values[i]
				}
			}
		}
	}
	list, ok := vars["RelayedServices"].(*ast.CompositeLit)
	if !ok {
		return nil, fmt.Errorf("service_specs.go: RelayedServices not found")
	}
	gw := &Gateway{}
	for _, el := range list.Elts {
		id, ok := el.(*ast.Ident)
		if !ok {
			return nil, fmt.Errorf("RelayedServices: unsupported element %T", el)
		}
		lit, ok := vars[id.Name].(*ast.CompositeLit)
		if !ok {
			return nil, fmt.Errorf("RelayedServices: %s is not a ServiceSpec literal", id.Name)
		}
		relay, err := scanRelay(lit, vars, scopeOf)
		if err != nil {
			return nil, fmt.Errorf("%s: %w", id.Name, err)
		}
		gw.Services = append(gw.Services, relay)
	}

	routerFile, err := parser.ParseFile(fset, "router.go", routerSrc, 0)
	if err != nil {
		return nil, fmt.Errorf("parse router.go: %w", err)
	}
	var scanErr error
	ast.Inspect(routerFile, func(n ast.Node) bool {
		call, ok := n.(*ast.CallExpr)
		if !ok || scanErr != nil {
			return true
		}
		sel, ok := call.Fun.(*ast.SelectorExpr)
		if !ok {
			return true
		}
		method := sel.Sel.Name
		switch method {
		case "GET", "POST", "PUT", "PATCH", "DELETE":
		default:
			return true
		}
		recv, ok := sel.X.(*ast.Ident)
		if !ok || (recv.Name != "reads" && recv.Name != "writes" && recv.Name != "auth" && recv.Name != "v1") || len(call.Args) < 2 {
			return true
		}
		path, ok := stringLit(call.Args[0])
		if !ok {
			return true
		}
		route := LegacyRoute{Method: method, Path: openAPIPath(path)}
		for _, a := range call.Args[1:] {
			c, ok := a.(*ast.CallExpr)
			if !ok {
				continue
			}
			s, ok := c.Fun.(*ast.SelectorExpr)
			if !ok {
				continue
			}
			switch s.Sel.Name {
			case "RequireScope":
				if len(c.Args) == 1 {
					v, err := scopeOf(c.Args[0])
					if err != nil {
						scanErr = err
						return false
					}
					route.Scope = v
				}
			case "Create":
				route.Create = true
			}
		}
		gw.Legacy = append(gw.Legacy, route)
		return true
	})
	if scanErr != nil {
		return nil, scanErr
	}
	if len(gw.Legacy) == 0 {
		return nil, fmt.Errorf("router.go: no /api/v1 routes found")
	}
	sort.Slice(gw.Legacy, func(i, j int) bool {
		if gw.Legacy[i].Path != gw.Legacy[j].Path {
			return gw.Legacy[i].Path < gw.Legacy[j].Path
		}
		return gw.Legacy[i].Method < gw.Legacy[j].Method
	})
	return gw, nil
}

func scanRelay(lit *ast.CompositeLit, vars map[string]ast.Expr, scopeOf func(ast.Expr) (string, error)) (GatewayRelay, error) {
	var r GatewayRelay
	for _, el := range lit.Elts {
		kv, ok := el.(*ast.KeyValueExpr)
		if !ok {
			continue
		}
		key := kv.Key.(*ast.Ident).Name
		val := kv.Value
		if id, ok := val.(*ast.Ident); ok {
			if v, ok := vars[id.Name]; ok {
				val = v
			}
		}
		switch key {
		case "Key":
			s, ok := stringLit(val)
			if !ok {
				return r, fmt.Errorf("Key is not a string")
			}
			r.Key = s
		case "Grants":
			gl, ok := val.(*ast.CompositeLit)
			if !ok {
				return r, fmt.Errorf("Grants is not a literal")
			}
			for _, g := range gl.Elts {
				gc, ok := g.(*ast.CompositeLit)
				if !ok {
					continue
				}
				var grant ScopeGrant
				for _, f := range gc.Elts {
					fkv, ok := f.(*ast.KeyValueExpr)
					if !ok {
						continue
					}
					switch fkv.Key.(*ast.Ident).Name {
					case "Scope":
						s, err := scopeOf(fkv.Value)
						if err != nil {
							return r, err
						}
						grant.Scope = s
					case "Actions":
						if al, ok := fkv.Value.(*ast.CompositeLit); ok {
							for _, a := range al.Elts {
								if s, ok := stringLit(a); ok {
									grant.Actions = append(grant.Actions, s)
								}
							}
						}
					}
				}
				r.Grants = append(r.Grants, grant)
			}
		case "PublicPaths", "CreatePaths":
			ml, ok := val.(*ast.CompositeLit)
			if !ok {
				return r, fmt.Errorf("%s is not a map literal", key)
			}
			var paths []string
			for _, e := range ml.Elts {
				ekv, ok := e.(*ast.KeyValueExpr)
				if !ok {
					continue
				}
				if s, ok := stringLit(ekv.Key); ok {
					paths = append(paths, s)
				}
			}
			sort.Strings(paths)
			if key == "PublicPaths" {
				r.PublicPaths = paths
			} else {
				r.CreatePaths = paths
			}
		}
	}
	if r.Key == "" {
		return r, fmt.Errorf("no Key")
	}
	return r, nil
}

func stringLit(e ast.Expr) (string, bool) {
	bl, ok := e.(*ast.BasicLit)
	if !ok || bl.Kind != token.STRING {
		return "", false
	}
	s, err := strconv.Unquote(bl.Value)
	return s, err == nil
}

// openAPIPath turns a gin path (/servers/:id) into OpenAPI style (/servers/{id}).
func openAPIPath(p string) string {
	parts := strings.Split(p, "/")
	for i, s := range parts {
		if strings.HasPrefix(s, ":") || strings.HasPrefix(s, "*") {
			parts[i] = "{" + s[1:] + "}"
		}
	}
	return strings.Join(parts, "/")
}
