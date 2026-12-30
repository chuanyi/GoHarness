package pluginmanagercontroller

import (
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"gocordis/loader"
)

func TestIncludedPluginToggleWritesOnlyOverlay(t *testing.T) {
	dir := t.TempDir()
	base := []byte("- id: example\n  name: mcp-client\n  config: {serverName: test, transport: stdio}\n")
	if err := os.WriteFile(filepath.Join(dir, "base.yml"), base, 0600); err != nil {
		t.Fatal(err)
	}
	source := []byte("- id: base\n  include: base.yml\n  patches:\n    - id: example\n      config: {serverName: fixture, transport: stdio}\n")
	file := filepath.Join(dir, "desktop.yml")
	if err := os.WriteFile(file, source, 0600); err != nil {
		t.Fatal(err)
	}
	startup, err := loader.ParseEntries(source)
	if err != nil {
		t.Fatal(err)
	}
	p := &profile{entries: func() []loader.Entry { return startup }, configPath: func() string { return file }}
	row := p.listPlugins()
	if len(row) != 1 || row[0].PatchID != "example" || row[0].MCPServer != "fixture" || !row[0].ConfiguredEnabled {
		t.Fatalf("wrong included row: %+v", row)
	}
	if changed, err := p.write("example", false); !changed || err != nil {
		t.Fatalf("toggle changed=%v err=%v", changed, err)
	}
	if row = p.listPlugins(); !row[0].Enabled || row[0].ConfiguredEnabled {
		t.Fatalf("running and configured state were conflated: %+v", row)
	}
	disk, err := os.ReadFile(file)
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(disk), "serverName: fixture") {
		t.Fatalf("lost existing patch fields: %s", disk)
	}
	diskBase, err := os.ReadFile(filepath.Join(dir, "base.yml"))
	if err != nil || !slices.Equal(base, diskBase) {
		t.Fatalf("base composition modified: %s, %v", diskBase, err)
	}
	startup, err = loader.ParseEntries(disk)
	if err != nil {
		t.Fatal(err)
	}
	if row = p.listPlugins(); row[0].Enabled || row[0].ConfiguredEnabled {
		t.Fatalf("override was not reapplied on restart: %+v", row)
	}
}
