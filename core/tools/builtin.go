package tools

// Built-in tools loaded by the tools plugin. The todo tools have moved to
// their own package (@dsh-tool-todo port: go-harness/core/todo, mirroring
// packages/todo/tool-todo in dsh) and now mount as a separate cordis plugin
// — see cordis.yml's `tool-todo` entry and core/todo/plugin.go.
//
// This file is kept as the future home for any other built-in tools that
// belong inside the tools runtime (e.g. session-state inspection helpers
// shipped by the runtime itself, not by a downstream plugin).
