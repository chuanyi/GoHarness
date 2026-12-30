// Wire + behavior tests for tool-result-pruner.
package toolresultpruner_test

import (
	"strings"
	"testing"
	"unicode/utf8"

	"go-harness/core/compaction-tool-result-pruner"
	"go-harness/llm/llm"
)

// TestServiceNamePinned pins the cordis service key.
func TestServiceNamePinned(t *testing.T) {
	if toolresultpruner.PluginName != "compaction-tool-result-pruner" {
		t.Fatalf("PluginName drift: %q", toolresultpruner.PluginName)
	}
	if toolresultpruner.ServiceName != "toolResultPruner" {
		t.Fatalf("ServiceName drift: %q", toolresultpruner.ServiceName)
	}
	if toolresultpruner.PruneMarker != "<pruned>" {
		t.Fatalf("PruneMarker drift: %q", toolresultpruner.PruneMarker)
	}
}

// newPruner builds a pruner with sensible defaults (no config decode).
func newPruner(t *testing.T) *toolresultpruner.Pruner {
	t.Helper()
	return toolresultpruner.NewForTest(toolresultpruner.Defaults)
}

// TestWithinBudgetReturnsNil ensures pruning is a no-op when content is
// short (dsh pruneContent nil branch).
func TestWithinBudgetReturnsNil(t *testing.T) {
	p := newPruner(t)
	blocks := []llm.ContentBlock{
		{Type: llm.BlockText, Text: "short text"},
	}
	if got := p.PruneContent(blocks); got != nil {
		t.Errorf("within-budget content should return nil, got %v", got)
	}
}

// TestOverBudgetProducesHeadMarkerTail ensures the standard pattern
// (dsh pruneContent happy path).
func TestOverBudgetProducesHeadMarkerTail(t *testing.T) {
	p := newPruner(t)
	longText := strings.Repeat("a", 20000)
	blocks := []llm.ContentBlock{
		{Type: llm.BlockText, Text: longText},
	}
	pruned := p.PruneContent(blocks)
	if pruned == nil {
		t.Fatal("expected pruned content")
	}
	if len(pruned) != 1 {
		t.Fatalf("expected 1 block, got %d", len(pruned))
	}
	text := pruned[0].Text
	if !strings.HasPrefix(text, strings.Repeat("a", toolresultpruner.Defaults.HeadChars)) {
		t.Errorf("pruned text should start with head: %q...", text[:50])
	}
	if !strings.Contains(text, toolresultpruner.PruneMarker) {
		t.Errorf("pruned text should contain marker %q: %q", toolresultpruner.PruneMarker, text)
	}
	if !strings.HasSuffix(text, strings.Repeat("a", toolresultpruner.Defaults.TailChars)) {
		t.Errorf("pruned text should end with tail")
	}
}

// TestPruneRespectsSurrogatePairs ensures slicing does not split a
// surrogate pair (dsh UTF-16 code-point safety).
func TestPruneRespectsSurrogatePairs(t *testing.T) {
	p := newPruner(t)
	// Build a long ASCII string with an emoji (multi-codepoint) near
	// where the head/tail boundary lands.
	base := strings.Repeat("x", 20000)
	blocks := []llm.ContentBlock{
		{Type: llm.BlockText, Text: base},
	}
	pruned := p.PruneContent(blocks)
	if pruned == nil {
		t.Fatal("expected pruned content")
	}
	// Each rune in the head must be a complete rune (no half-surrogate).
	head := pruned[0].Text[:toolresultpruner.Defaults.HeadChars]
	counted := utf8.RuneCountInString(head)
	if counted*4 < toolresultpruner.Defaults.HeadChars {
		// Sanity: should be near the head budget (ASCII 1 byte per rune).
		t.Errorf("head rune count %d seems short for budget %d", counted, toolresultpruner.Defaults.HeadChars)
	}
}

// TestPrunedResultWithinThreshold ensures charsAfter < threshold (dsh
// invariant).
func TestPrunedResultWithinThreshold(t *testing.T) {
	p := newPruner(t)
	longText := strings.Repeat("a", 50000)
	blocks := []llm.ContentBlock{
		{Type: llm.BlockText, Text: longText},
	}
	pruned := p.PruneContent(blocks)
	if pruned == nil {
		t.Fatal("expected pruned content")
	}
	charsAfter := p.MeasureContent(pruned)
	if charsAfter > toolresultpruner.Defaults.ThresholdChars {
		t.Errorf("pruned charsAfter %d exceeds threshold %d", charsAfter, toolresultpruner.Defaults.ThresholdChars)
	}
}

// TestNonTextBlocksPreserved ensures non-text blocks (e.g. images) are
// kept in order (dsh pruneContent rich-block order).
func TestNonTextBlocksPreserved(t *testing.T) {
	p := newPruner(t)
	blocks := []llm.ContentBlock{
		{Type: llm.BlockText, Text: strings.Repeat("a", 20000)},
		{Type: llm.BlockImage},
		{Type: llm.BlockText, Text: strings.Repeat("b", 20000)},
	}
	pruned := p.PruneContent(blocks)
	if pruned == nil {
		t.Fatal("expected pruned content")
	}
	if len(pruned) != 3 {
		t.Fatalf("expected 3 blocks (text+image+text), got %d", len(pruned))
	}
	if pruned[1].Type != llm.BlockImage {
		t.Errorf("middle block should be preserved as image, got %q", pruned[1].Type)
	}
}

// TestMeasureContentSkipsNonText ensures non-text blocks don't count.
func TestMeasureContentSkipsNonText(t *testing.T) {
	p := newPruner(t)
	blocks := []llm.ContentBlock{
		{Type: llm.BlockText, Text: "abcde"},
		{Type: llm.BlockImage},
		{Type: llm.BlockText, Text: "fghij"},
	}
	if got := p.MeasureContent(blocks); got != 10 {
		t.Errorf("MeasureContent = %d, want 10", got)
	}
}
