package mcp

import (
	"bytes"
	"errors"
	"fmt"
	"os"
	"path/filepath"

	toml "github.com/pelletier/go-toml/v2"
)

// ManifestFile is the app's infrastructure on Arianet, kept in the repo.
const ManifestFile = "arianet.toml"

// Manifest is arianet.toml: what `arianet mcp deploy` created for the app,
// so status, logs, rollback and the next deploy find it again. It holds no
// secrets.
type Manifest struct {
	Version int              `toml:"version"`
	Name    string           `toml:"name"`
	BaaS    *ManifestBaaS    `toml:"baas,omitempty"`
	Servers []ManifestServer `toml:"servers,omitempty"`
	Domains []string         `toml:"domains,omitempty"`
}

// ManifestBaaS is the app's BaaS project.
type ManifestBaaS struct {
	ProjectID  int64          `toml:"project_id"`
	Ref        string         `toml:"ref,omitempty"`
	Region     string         `toml:"region,omitempty"`
	Plan       string         `toml:"plan,omitempty"`
	Endpoint   string         `toml:"endpoint,omitempty"`
	Migrations string         `toml:"migrations,omitempty"`
	Sites      []ManifestSite `toml:"sites,omitempty"`
}

// ManifestSite is a frontend served by BaaS Sites.
type ManifestSite struct {
	Name       string `toml:"name"`
	Dir        string `toml:"dir"`
	Output     string `toml:"output"`
	Build      string `toml:"build,omitempty"`
	URL        string `toml:"url,omitempty"`
	Deployment int64  `toml:"deployment,omitempty"`
	EnvFile    string `toml:"env_file,omitempty"`
	// Runtime is node for a site with its own server (Server: its preset).
	Runtime string `toml:"runtime,omitempty"`
	Server  string `toml:"server,omitempty"`
}

// ManifestServer is a Cloud or VPS server running the app's backend.
type ManifestServer struct {
	Product    string   `toml:"product"` // cloud | vps
	ID         int64    `toml:"id"`
	Name       string   `toml:"name"`
	Region     string   `toml:"region,omitempty"`
	Datacenter string   `toml:"datacenter,omitempty"`
	PlanID     int64    `toml:"plan_id,omitempty"`
	Image      string   `toml:"image,omitempty"`
	Components []string `toml:"components,omitempty"`
}

const manifestHeader = `# arianet.toml: this app's infrastructure on Arianet, written by "arianet mcp" (deploy).
# It is the source of truth for status, logs, rollback and the next deploy. It holds no secrets.
`

// ReadManifest reads dir/arianet.toml; a missing file is (nil, nil).
func ReadManifest(dir string) (*Manifest, error) {
	b, err := os.ReadFile(filepath.Join(dir, ManifestFile))
	if errors.Is(err, os.ErrNotExist) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	var m Manifest
	if err := toml.Unmarshal(b, &m); err != nil {
		return nil, fmt.Errorf("%s: %w", ManifestFile, err)
	}
	return &m, nil
}

// WriteManifest writes dir/arianet.toml atomically.
func WriteManifest(dir string, m *Manifest) error {
	if m.Version == 0 {
		m.Version = 1
	}
	var buf bytes.Buffer
	buf.WriteString(manifestHeader)
	enc := toml.NewEncoder(&buf)
	enc.SetIndentTables(false)
	if err := enc.Encode(m); err != nil {
		return err
	}
	tmp := filepath.Join(dir, "."+ManifestFile+".tmp")
	if err := os.WriteFile(tmp, buf.Bytes(), 0o644); err != nil {
		return err
	}
	return os.Rename(tmp, filepath.Join(dir, ManifestFile))
}

func (m *Manifest) site(name string) *ManifestSite {
	if m.BaaS == nil {
		return nil
	}
	for i := range m.BaaS.Sites {
		if m.BaaS.Sites[i].Name == name {
			return &m.BaaS.Sites[i]
		}
	}
	return nil
}

func (m *Manifest) server(name string) *ManifestServer {
	for i := range m.Servers {
		if m.Servers[i].Name == name {
			return &m.Servers[i]
		}
	}
	return nil
}
