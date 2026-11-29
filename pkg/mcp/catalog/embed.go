package catalog

import (
	_ "embed"
	"encoding/json"
	"fmt"
	"sync"
)

//go:generate go run ./specgen -specs ../../../specs -out catalog.json

//go:embed catalog.json
var embedded []byte

var (
	loadOnce sync.Once
	loaded   *Catalog
	loadErr  error
)

// Load returns the catalog generated from the vendored specs.
func Load() (*Catalog, error) {
	loadOnce.Do(func() {
		var c Catalog
		if err := json.Unmarshal(embedded, &c); err != nil {
			loadErr = fmt.Errorf("embedded MCP catalog: %w", err)
			return
		}
		loaded = &c
	})
	return loaded, loadErr
}

// Embedded is the catalog file as built into the binary.
func Embedded() []byte { return embedded }
