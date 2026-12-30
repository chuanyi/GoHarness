package pluginmanagercontroller

import (
	"bytes"
	"fmt"
	"os"
	"path/filepath"
	"strconv"

	"gocordis/loader"
	"gopkg.in/yaml.v3"
)

type profileEntry struct {
	loader.Entry
	include  string
	desired  bool
	writable bool
}

func applyEntryPatch(e loader.Entry, patches []loader.Patch) loader.Entry {
	for _, p := range patches {
		if p.ID != e.ID {
			continue
		}
		if p.Name != "" {
			e.Name = p.Name
		}
		if p.Config != nil {
			e.Config = p.Config
		}
		if p.Disabled != nil {
			e.Disabled = *p.Disabled
		}
	}
	return e
}

// Desktop profiles include the shared composition. Manage direct, named
// children through an override in the active profile, leaving its source
// composition alone. Ambiguous entry IDs stay read-only.
func profileEntries(path string, data []byte, mounted []loader.Entry) []profileEntry {
	disk, _ := loader.ParseEntries(data)
	var out []profileEntry
	counts := map[string]int{}
	for _, parent := range mounted {
		if parent.Include == "" {
			if parent.Group || parent.ID == "" {
				continue
			}
			row := profileEntry{Entry: parent, desired: !parent.Disabled}
			for _, e := range disk {
				if e.ID == parent.ID && e.Include == "" && e.Name == parent.Name {
					row.desired = !e.Disabled
					row.writable = len(entryBlocks(splitLines(data), e.ID)) == 1
				}
			}
			out = append(out, row)
			counts[parent.ID]++
			continue
		}
		if parent.Disabled {
			continue
		}
		raw, err := os.ReadFile(filepath.Join(filepath.Dir(path), parent.Include))
		if err != nil {
			continue
		}
		children, err := loader.ParseEntries(raw)
		if err != nil {
			continue
		}
		var liveOverlay *loader.Entry
		for _, d := range disk {
			if d.ID != parent.ID || d.Include != parent.Include || d.Disabled {
				continue
			}
			if liveOverlay != nil {
				liveOverlay = nil
				break
			}
			liveOverlay = &d
		}
		for _, child := range children {
			if child.ID == "" || child.Group || child.Include != "" {
				continue
			}
			e := applyEntryPatch(child, parent.Patches)
			row := profileEntry{Entry: e, include: parent.ID, desired: !e.Disabled}
			if liveOverlay != nil {
				want := applyEntryPatch(child, liveOverlay.Patches)
				row.desired, row.writable = !want.Disabled, want.Name == e.Name
			}
			counts[e.ID]++
			out = append(out, row)
		}
	}
	for i := range out {
		out[i].writable = out[i].writable && counts[out[i].ID] == 1
	}
	return out
}

func yamlField(node *yaml.Node, key string) *yaml.Node {
	if node.Kind != yaml.MappingNode {
		return nil
	}
	for i := 0; i < len(node.Content); i += 2 {
		if node.Content[i].Value == key {
			return node.Content[i+1]
		}
	}
	return nil
}

func yamlString(value string) *yaml.Node {
	return &yaml.Node{Kind: yaml.ScalarNode, Tag: "!!str", Value: value}
}

func setIncludeDisabled(data []byte, includeID, entryID string, disabled bool) ([]byte, error) {
	var doc yaml.Node
	if err := yaml.Unmarshal(data, &doc); err != nil {
		return nil, err
	}
	if len(doc.Content) != 1 || doc.Content[0].Kind != yaml.SequenceNode {
		return nil, fmt.Errorf("expected a profile sequence")
	}
	for _, parent := range doc.Content[0].Content {
		if id := yamlField(parent, "id"); id == nil || id.Value != includeID {
			continue
		}
		patches := yamlField(parent, "patches")
		if patches == nil {
			patches = &yaml.Node{Kind: yaml.SequenceNode, Tag: "!!seq"}
			parent.Content = append(parent.Content, yamlString("patches"), patches)
		}
		if patches.Kind != yaml.SequenceNode {
			return nil, fmt.Errorf("expected a patch sequence")
		}
		var row *yaml.Node
		// Loader applies matching patches in order. Update the last one.
		for _, patch := range patches.Content {
			if id := yamlField(patch, "id"); id != nil && id.Value == entryID {
				row = patch
			}
		}
		if row == nil {
			row = &yaml.Node{Kind: yaml.MappingNode, Tag: "!!map", Content: []*yaml.Node{yamlString("id"), yamlString(entryID)}}
			patches.Content = append(patches.Content, row)
		}
		flag := yamlField(row, "disabled")
		if flag == nil {
			flag = &yaml.Node{Kind: yaml.ScalarNode}
			row.Content = append(row.Content, yamlString("disabled"), flag)
		}
		flag.Tag, flag.Value, flag.Style = "!!bool", strconv.FormatBool(disabled), 0
		var buf bytes.Buffer
		enc := yaml.NewEncoder(&buf)
		enc.SetIndent(2)
		if err := enc.Encode(&doc); err != nil {
			return nil, err
		}
		return buf.Bytes(), enc.Close()
	}
	return nil, fmt.Errorf("include entry %q no longer exists", includeID)
}
