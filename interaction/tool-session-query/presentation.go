// Result presentation: turn the public Go types into a model-facing
// string + a JSON value (canonical for tool results). Includes the
// "no results" empty-state path.

package toolsessionquery

import (
	"fmt"
	"strings"

	"go-harness/core/session-query-sqlite"
)

// formatSearchResultPage turns a SessionSearchPage into the
// model-bound value the tool returns. The shape is:
//
//	{ items: SessionSearchHit[], providers: [], capped: bool }
//
// The "providers" array mirrors dsh's wire shape (a list of installed
// search providers); we emit an empty one until multi-provider
// composition lands.
func formatSearchResultPage(page sessionquerysqlite.SessionSearchPage, maxResults int) any {
	items := page.Items
	capped := false
	if len(items) > maxResults {
		items = items[:maxResults]
		capped = true
	}
	return map[string]any{
		"items":     items,
		"providers": []any{},
		"capped":    capped,
	}
}

// formatEventSearchResultPage turns a SessionEventSearchPage into
// the tool-returned value.
func formatEventSearchResultPage(page sessionquerysqlite.SessionEventSearchPage, maxResults int) any {
	items := page.Items
	capped := false
	if len(items) > maxResults {
		items = items[:maxResults]
		capped = true
	}
	return map[string]any{
		"session":   page.Session,
		"items":     items,
		"providers": []any{},
		"capped":    capped,
	}
}

// formatRender produces the model-visible plain-text rendering of the
// session_search result. Mirrors dsh formatSessionSearch() with a
// trimmed layout suitable for chat.
func formatRender(value map[string]any) string {
	if value == nil {
		return ""
	}
	itemsAny, _ := value["items"].([]any)
	items := make([]sessionquerysqlite.SessionSearchHit, 0, len(itemsAny))
	for _, it := range itemsAny {
		if h, ok := it.(sessionquerysqlite.SessionSearchHit); ok {
			items = append(items, h)
		}
	}
	if len(items) == 0 {
		return "No prior session matches found."
	}
	capped, _ := value["capped"].(bool)
	var sb strings.Builder
	fmt.Fprintf(&sb, "Session search results (%d):\n", len(items))
	for i, hit := range items {
		availability := "unavailable"
		if hit.Record.Live {
			availability = "live"
		}
		if hit.Record.Persisted {
			if availability == "live" {
				availability = "live, persisted"
			} else {
				availability = "persisted"
			}
		}
		fmt.Fprintf(&sb, "\n%d. Session %s — created=%d\n", i+1, hit.Record.Header.ID, hit.Record.Header.CreatedAt)
		fmt.Fprintf(&sb, "   Availability: %s\n", availability)
		fmt.Fprintf(&sb, "   Best match: seq %d | %s | %s\n", hit.BestMatch.Seq, hit.BestMatch.Type, hit.BestMatch.Surface)
		fmt.Fprintf(&sb, "   Snippet: %s\n", hit.BestMatch.Snippet)
	}
	if capped {
		sb.WriteString("\nResult cap reached. Narrow the query or add filters to find additional matches.\n")
	}
	return sb.String()
}
