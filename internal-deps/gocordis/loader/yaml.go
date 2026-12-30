package loader

import (
	"fmt"
	"os"
	"path/filepath"

	"gopkg.in/yaml.v3"
)

// ParseEntries decodes a cordis.yml document (a list of entries) from YAML.
// Two group shapes are accepted:
//
//   - id: g          - id: g
//     group: true      group: true
//     entries: [...]   config:        # the upstream shape
//   - ...
func ParseEntries(data []byte) ([]Entry, error) {
	var raw []yaml.Node
	if err := yaml.Unmarshal(data, &raw); err != nil {
		return nil, err
	}
	entries := make([]Entry, len(raw))
	for i := range raw {
		if err := raw[i].Decode(&entries[i]); err != nil {
			return nil, fmt.Errorf("entry %d: %w", i, err)
		}
	}
	return entries, nil
}

// UnmarshalYAML implements the upstream config shapes. For group entries, a
// `config:` value that is a list is treated as the child entries (the
// upstream cordis.yml shape); otherwise config must be a map.
func (e *Entry) UnmarshalYAML(node *yaml.Node) error {
	var raw struct {
		ID       string   `yaml:"id"`
		Name     string   `yaml:"name"`
		Group    bool     `yaml:"group"`
		Disabled bool     `yaml:"disabled"`
		Inject   []string `yaml:"inject"`
		Include  string   `yaml:"include"`
		Patches  []Patch  `yaml:"patches"`
		Config   yaml.Node
		Entries  []Entry `yaml:"entries"`
	}
	if err := node.Decode(&raw); err != nil {
		return err
	}
	e.ID = raw.ID
	e.Name = raw.Name
	e.Group = raw.Group
	e.Disabled = raw.Disabled
	e.Inject = raw.Inject
	e.Include = raw.Include
	e.Patches = raw.Patches
	e.Entries = raw.Entries
	if raw.Config.Kind == 0 {
		return nil // no config key
	}
	if raw.Config.Kind == yaml.SequenceNode {
		// Upstream group shape: children inside config.
		if err := raw.Config.Decode(&e.Entries); err != nil {
			return err
		}
		e.Group = true
		return nil
	}
	e.Config = map[string]any{}
	return raw.Config.Decode(&e.Config)
}

// yamlMarshalEntries serializes the entry tree (used by persist).
func yamlMarshalEntries(entries []Entry) ([]byte, error) {
	return yaml.Marshal(entries)
}

// atomicWriteFile writes data to path via a temp file + rename (the
// upstream include write() contract).
func atomicWriteFile(path string, data []byte) error {
	dir := filepath.Dir(path)
	tmp, err := os.CreateTemp(dir, filepath.Base(path)+".tmp*")
	if err != nil {
		return err
	}
	tmpName := tmp.Name()
	_, werr := tmp.Write(data)
	cerr := tmp.Close()
	if werr != nil || cerr != nil {
		os.Remove(tmpName)
		if werr != nil {
			return werr
		}
		return cerr
	}
	if err := os.Rename(tmpName, path); err != nil {
		os.Remove(tmpName)
		return err
	}
	return nil
}
