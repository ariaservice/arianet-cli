package mcp

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"
	"time"

	"github.com/ariaservice/arianet-cli/pkg/mcp/catalog"
	"github.com/ariaservice/arianet-cli/pkg/mcp/engine"
)

// localFiles is engine.Files on the user's disk: relative paths resolve
// against the project directory, secrets go to a directory only the user
// can read.
type localFiles struct {
	dir        string
	secretsDir string
	now        func() time.Time
}

var _ engine.Files = (*localFiles)(nil)

func (f *localFiles) resolve(p string) string {
	if strings.HasPrefix(p, "~/") {
		if home, err := os.UserHomeDir(); err == nil {
			p = filepath.Join(home, p[2:])
		}
	}
	if !filepath.IsAbs(p) && f.dir != "" {
		p = filepath.Join(f.dir, p)
	}
	return filepath.Clean(p)
}

func (f *localFiles) Read(path string) ([]byte, string, error) {
	fp := f.resolve(path)
	st, err := os.Stat(fp)
	if err != nil {
		return nil, fp, err
	}
	if !st.Mode().IsRegular() {
		return nil, fp, fmt.Errorf("%s is not a file", fp)
	}
	b, err := os.ReadFile(fp)
	return b, fp, err
}

func (f *localFiles) Save(path string, data []byte) (string, error) {
	fp := f.resolve(path)
	if _, err := os.Stat(fp); err == nil {
		return fp, engine.ErrExists
	}
	return fp, os.WriteFile(fp, data, 0o600)
}

// SaveSecret writes an answer with secrets to a file only the user can read.
func (f *localFiles) SaveSecret(tool string, body []byte) (string, error) {
	if f.secretsDir == "" {
		return "", errors.New("no secrets directory")
	}
	if err := os.MkdirAll(f.secretsDir, 0o700); err != nil {
		return "", err
	}
	name := fmt.Sprintf("%s-%s.json", f.now().UTC().Format("20060102T150405Z"), tool)
	fp := filepath.Join(f.secretsDir, name)
	out, err := os.OpenFile(fp, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0o600)
	if err != nil {
		return "", err
	}
	defer out.Close()
	if _, err := io.Copy(out, bytes.NewReader(body)); err != nil {
		return "", err
	}
	return fp, nil
}

// ─── engine helpers under the names the directory tools use ──────────────────

var (
	textResult  = engine.TextResult
	errorResult = engine.ErrorResult
	jsonResult  = engine.JSONResult
	redact      = engine.Redact
	decodeJSON  = engine.DecodeJSON
	render      = engine.Render
	asInt       = engine.AsInt
	schema      = engine.Schema
)

func truncateList(v any, pageArgs []string) (any, string) { return engine.TruncateList(v, pageArgs) }

type confirmation = engine.Confirmation

// confirmTTL is how long a confirmation token stays valid.
const confirmTTL = engine.ConfirmTTL

func (s *Server) resolvePath(p string) string { return s.files.resolve(p) }

func (s *Server) saveSecret(tool string, body []byte) (string, error) {
	return s.files.SaveSecret(tool, body)
}

func (s *Server) approve(ctx context.Context, c confirmation, args map[string]any) (bool, string, *ToolResult) {
	return s.eng.Approve(ctx, c, args)
}

func (s *Server) runGenerated(ctx context.Context, t *catalog.Tool, args map[string]any, approved bool) *ToolResult {
	return s.eng.RunGenerated(ctx, t, args, approved)
}

func (s *Server) priceText(ctx context.Context, t *catalog.Tool, args map[string]any) string {
	return s.eng.PriceText(ctx, t, args)
}

func (s *Server) toolByOperation(product, opID string) *catalog.Tool {
	return s.eng.ToolByOperation(product, opID)
}

func (s *Server) product(key string) catalog.Product {
	p, _ := s.eng.Product(key)
	return p
}

// apiErrorResult explains a failed call made with the CLI's client.
func (s *Server) apiErrorResult(t *catalog.Tool, err error) *ToolResult {
	return s.eng.APIErrorResult(t, engineError(err))
}
