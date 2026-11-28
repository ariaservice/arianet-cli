package catalog

import (
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
)

// LegacySpecFile is the /api/v1 spec's file name in specs/.
const LegacySpecFile = "api.yaml"

// ReadSpecDir loads <dir>/gateway.json and the spec of /api/v1 and of
// every product the gateway relays (<dir>/<key>.json).
func ReadSpecDir(dir string) (*Gateway, []Spec, error) {
	raw, err := os.ReadFile(filepath.Join(dir, "gateway.json"))
	if err != nil {
		return nil, nil, err
	}
	var gw Gateway
	if err := json.Unmarshal(raw, &gw); err != nil {
		return nil, nil, fmt.Errorf("gateway.json: %w", err)
	}
	files := []struct{ key, name string }{{LegacyKey, LegacySpecFile}}
	for _, s := range gw.Services {
		files = append(files, struct{ key, name string }{s.Key, s.Key + ".json"})
	}
	var specs []Spec
	for _, f := range files {
		data, err := os.ReadFile(filepath.Join(dir, f.name))
		if err != nil {
			return nil, nil, fmt.Errorf("gateway product %s: %w (run scripts/refresh-specs.sh)", f.key, err)
		}
		specs = append(specs, Spec{Key: f.key, File: "specs/" + f.name, Data: data})
	}
	return &gw, specs, nil
}
