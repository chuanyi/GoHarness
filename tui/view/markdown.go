package view

import (
	"time"

	tui "github.com/grindlemire/go-tui"

	"go-harness/tui/client"
)

// mdCache keeps one Markdown renderer per transcript row so parse and
// element trees are reused across frames (go-tui's <markdown> is a mounted
// component and cannot live in pure templates).
type mdCache struct {
	byKey map[string]*tui.Markdown
	seen  map[string]bool
}

func newMDCache() *mdCache {
	return &mdCache{byKey: map[string]*tui.Markdown{}, seen: map[string]bool{}}
}

// element renders one row's markdown at width.
func (c *mdCache) element(it *client.Item, width int) *tui.Element {
	opts := []tui.MarkdownOption{
		tui.WithMarkdownSource(it.Text),
		tui.WithMarkdownWidth(width),
		tui.WithMarkdownTheme(mdTheme()),
	}
	if it.Streaming {
		opts = append(opts, tui.WithMarkdownParseInterval(50*time.Millisecond))
	}
	fresh := tui.NewMarkdown(opts...)
	c.seen[it.Key] = true
	m := c.byKey[it.Key]
	if m == nil {
		c.byKey[it.Key] = fresh
		return fresh.Render(nil)
	}
	m.UpdateProps(fresh)
	return m.Render(nil)
}

// sweep drops renderers for rows not rendered since the last sweep.
func (c *mdCache) sweep() {
	for k := range c.byKey {
		if !c.seen[k] {
			delete(c.byKey, k)
		}
	}
	c.seen = map[string]bool{}
}

// attach appends an assistant row's markdown tree to parent and returns
// the row's bullet glyph (GSX can only embed element-valued bindings, so
// the template binds an empty container and fills it here). Other rows
// render plain text and get no markdown.
func (c *mdCache) attach(parent *tui.Element, it *client.Item, width int) string {
	if it.Kind != client.ItemAssistant {
		return ""
	}
	parent.AddChild(c.element(it, width))
	return "● "
}

// attach fills a row's body container (assistant markdown, tool output
// lines) and returns the row's bullet glyph (GSX can only embed
// element-valued bindings, so templates bind an empty container).
func (rc *renderCtx) attach(parent *tui.Element, it *client.Item, width int, expanded bool) string {
	if it.Kind == client.ItemTool {
		for _, ln := range toolBodyLines(it, expanded, rc) {
			parent.AddChild(lineElement(ln))
		}
		return ""
	}
	return rc.md.attach(parent, it, width)
}

// renderCtx is what transcript templates need beyond the rows: the
// markdown cache and a lookup for monitored subagent conversations.
type renderCtx struct {
	md    *mdCache
	child func(id string) *client.Conversation
}

func (rc *renderCtx) childConv(id string) *client.Conversation {
	if rc == nil || rc.child == nil || id == "" {
		return nil
	}
	return rc.child(id)
}
