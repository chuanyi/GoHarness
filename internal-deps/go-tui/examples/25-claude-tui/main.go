// Package main demonstrates a Claude Code-style fullscreen TUI built with go-tui.
//
// Phases implemented:
//   Phase 1 – Basic fullscreen layout: header, scrollable chat, sticky input bar
//   Phase 2 – Smooth scroll: proportional/adaptive drain via self-scheduling timer
//   Phase 3 – Virtual scroll: HeightCache + binary search + spacer elements
//   Phase 4 – Render stats: frame counter in header, scroll-activity flag
//   Phase 5 – UX polish: new-messages pill, /help modal, /clear command,
//             multi-line TextArea, scrollbar drag, tool-use messages
//
// Run: go run ./examples/25-claude-tui/
package main

import (
	"fmt"
	"math/rand"
	"strings"
	"time"

	tui "github.com/grindlemire/go-tui"
)

func main() {
	app, err := tui.NewApp(
		tui.WithMouse(),
		tui.WithFrameRate(60),
		tui.WithRootComponent(NewChatApp()),
	)
	if err != nil {
		panic(fmt.Sprintf("failed to create app: %v", err))
	}
	if err := app.Run(); err != nil {
		panic(fmt.Sprintf("app error: %v", err))
	}
}

// ── LLM response simulator ────────────────────────────────────────────────────

// responseTemplates holds canned multi-paragraph responses.
// Each entry may be paired with a toolScenario that fires mid-stream.
var responseTemplates = []string{
	"## Rendering Pipeline\n\nIn terminal UI frameworks, rendering runs three stages every frame:\n\n1. **Layout pass** — Flexbox constraints resolve to concrete `(x, y, w, h)` rects for every element\n2. **Render pass** — Each element writes into a 2D cell buffer; text wraps to computed width\n3. **Diff + flush** — New buffer vs previous frame; only changed cells go to stdout\n\n```go\n// Simplified diff loop\nfor y := range back {\n    for x := range back[y] {\n        if back[y][x] != front[y][x] {\n            changes = append(changes, CellChange{x, y, back[y][x]})\n        }\n    }\n}\n```\n\n> The frame is skipped entirely when the dirty flag is clear — zero stdout writes at idle.",

	"## Terminal Scrolling Mechanisms\n\nTwo fundamentally different approaches:\n\n| Method | How it works | Cost |\n|--------|-------------|------|\n| Software scroll | Re-render all visible cells at new offset | O(viewport) bytes |\n| Hardware scroll | `CSI N S` / `CSI N T` — GPU moves pixel rows | ~10 bytes |\n\nHardware scroll escape sequences:\n\n```\nCSI <top>;<bottom> r   — set scroll region\nCSI N S                — scroll up N rows\nCSI N T                — scroll down N rows\n```\n\nClaude Code uses **hardware scroll** when only the scroll position changes (no new content added). This is why it feels instant even on 10 000-line histories.",

	"## Alternate Screen Buffer\n\nThe alternate screen (DEC 1049) is a second terminal canvas isolated from the normal scrollback:\n\n```\n\\x1b[?1049h   — save cursor + switch to alt screen\n\\x1b[?1049l   — restore cursor + switch back\n```\n\n### Properties\n\n- Starts completely empty on every entry\n- No scrollback contamination\n- Original terminal restored on exit — no leftover output\n\n### When to use it\n\n- **Full-screen TUIs** (editors, chat UIs) — always use alt screen\n- **Inline TUIs** (progress bars, pickers) — stay on the main screen\n- **Scripts** — never; alt screen hides output from pipes and logs",

	"## Flexbox in Terminal UIs\n\nFlexbox layout works identically to CSS Flexbox, but with **cells** instead of pixels.\n\n### Key properties\n\n| Property | Effect |\n|----------|--------|\n| `flex-grow` | Share of remaining space this element claims |\n| `flex-shrink` | How aggressively it gives up space when cramped |\n| `flex-direction` | `row` = horizontal, `column` = vertical |\n| `align-items` | Cross-axis alignment (`start`/`center`/`end`/`stretch`) |\n\n### Layout algorithm (simplified)\n\n```go\nfunc layoutFlex(node *Node, available Size) {\n    // 1. Measure intrinsic sizes\n    for _, child := range node.children {\n        child.base = child.measureIntrinsic()\n    }\n    // 2. Distribute free space by flex-grow\n    free := available.Main - sumBases(node.children)\n    for _, child := range node.children {\n        child.size = child.base + free*(child.grow/totalGrow)\n    }\n    // 3. Apply shrink when overflowing\n    // 4. Recurse with allocated sizes\n}\n```\n\ngo-tui uses a pure-Go implementation — no CGO, no WebAssembly.",

	"## Reactive State Model\n\nState management in go-tui follows the same unidirectional pattern as React:\n\n```\nState[T].Set(value)\n    └─► app.MarkDirty()\n            └─► renderFrame() on next tick\n                    └─► Component.Render(app) → new Element tree\n                            └─► layout + diff + flush\n```\n\n### Rules\n\n- **Never mutate the element tree directly** — mutate state, let the framework rebuild\n- **Reads during Render() subscribe automatically** — any `State.Get()` call registers a dependency\n- **Dirty propagation is coarse** — one dirty bit per app; any state change redraws everything\n\n### State types\n\n| Type | Use case |\n|------|----------|\n| `State[T]` | Single reactive value; triggers re-render on Set |\n| `Ref` | Mutable pointer to an Element; read in post-render hooks |\n| `RefMap` | Map of Refs keyed by ID; used for per-message element access |",
}

// toolScenario describes a tool call injected into a stream.
type toolScenario struct {
	name    string
	input   string
	summary string // collapsed one-liner
	result  string // expanded multi-line output
	isError bool
	// tokenOffset: inject the "running" token after this many stream tokens
	tokenOffset int
	// durationTokens: mark tool done after this many more tokens
	durationTokens int
}

// toolScenarios are paired with responseTemplates by index (mod len).
var toolScenarios = []toolScenario{
	{
		name:           "read_file",
		input:          `("src/renderer/buffer.ts")`,
		summary:        "148 lines read",
		result:         "// buffer.ts\nexport class Buffer {\n  private front: Cell[][];\n  private back:  Cell[][];\n\n  diff(): CellChange[] {\n    // compare front vs back, return only changed cells\n    const changes: CellChange[] = [];\n    for (let y = 0; y < this.back.length; y++)\n      for (let x = 0; x < this.back[y].length; x++)\n        if (!cellEqual(this.front[y][x], this.back[y][x]))\n          changes.push({ x, y, cell: this.back[y][x] });\n    return changes;\n  }\n  // ... 148 lines total\n}",
		tokenOffset:    3,
		durationTokens: 12,
	},
	{
		name:           "search_files",
		input:          `(pattern="pendingScrollDelta", path="src/")`,
		summary:        "3 matches in 2 files",
		result:         "src/components/ChatPane.tsx:112\n  const pendingScrollDelta = useRef(0);\n\nsrc/components/ChatPane.tsx:198\n  pendingScrollDelta.current += event.deltaY;\n\nsrc/hooks/useScroll.ts:44\n  const step = drainAdaptive(pendingScrollDelta.current);",
		tokenOffset:    5,
		durationTokens: 8,
	},
	{
		name:           "bash",
		input:          `("npm test -- --testPathPattern=scroll")`,
		summary:        "exit 1 — 2 tests failed",
		result:         "> jest --testPathPattern=scroll\n\n FAIL  src/hooks/useScroll.test.ts\n  ● drainAdaptive › clamps step to viewportHeight-1\n    Expected: 23  Received: 24\n\n  ● drainAdaptive › handles zero pending\n    TypeError: Cannot read property 'current' of undefined\n\nTests: 2 failed, 6 passed, 8 total\nTime:  1.842s",
		isError:        true,
		tokenOffset:    4,
		durationTokens: 10,
	},
	{
		name:           "list_directory",
		input:          `("src/hooks/")`,
		summary:        "8 files listed",
		result:         "src/hooks/\n  useScroll.ts       (44 lines)\n  useVirtualScroll.ts (120 lines)\n  useKeyboard.ts     (67 lines)\n  useMouse.ts        (38 lines)\n  useResize.ts       (22 lines)\n  useTheme.ts        (15 lines)\n  useFocus.ts        (31 lines)\n  index.ts           (12 lines)",
		tokenOffset:    6,
		durationTokens: 7,
	},
	{
		name:           "write_file",
		input:          `("src/hooks/useScroll.ts", <patch>)`,
		summary:        "file updated (3 hunks)",
		result:         "--- a/src/hooks/useScroll.ts\n+++ b/src/hooks/useScroll.ts\n@@ -41,7 +41,7 @@ export function drainAdaptive(pending: number, viewH: number) {\n-  const maxStep = viewH - 1;\n+  const maxStep = Math.max(1, viewH - 1);\n   return Math.min(step, maxStep);\n }\n\n 3 hunks applied successfully.",
		tokenOffset:    2,
		durationTokens: 9,
	},
}

// simulateStream sends a canned LLM response word by word into streamCh,
// optionally injecting a tool-use scenario mid-stream.
// toolID is the message ID to use for the injected tool message (0 = no tool).
func simulateStream(ch chan<- streamToken, msgID int, toolID int, _ string) {
	response := responseTemplates[msgID%len(responseTemplates)]
	words := tokenize(response)

	// Choose tool scenario for this stream (every other message gets one)
	var sc *toolScenario
	if toolID > 0 {
		s := toolScenarios[msgID%len(toolScenarios)]
		sc = &s
	}

	toolStartSent := false
	toolDoneSent := false

	for i, word := range words {
		delay := 30 * time.Millisecond
		if i < 5 {
			delay = 80 * time.Millisecond
		} else if rand.Intn(20) == 0 {
			delay = 150 * time.Millisecond
		} else if len(word) > 8 {
			delay = 40 * time.Millisecond
		}
		time.Sleep(delay)

		// Inject tool-running event
		if sc != nil && !toolStartSent && i >= sc.tokenOffset {
			status := ToolSuccess
			if sc.isError {
				status = ToolError
			}
			ch <- streamToken{
				toolMsg: &ChatMessage{
					ID:         toolID,
					Role:       RoleTool,
					ToolName:   sc.name,
					ToolInput:  sc.input,
					ToolStatus: ToolRunning,
					Done:       false,
				},
				// status/summary/result sent later when done
				toolStatus: status,
				toolSummary: sc.summary,
				toolResult:  sc.result,
			}
			toolStartSent = true
		}

		// Inject tool-done event
		if sc != nil && toolStartSent && !toolDoneSent &&
			i >= sc.tokenOffset+sc.durationTokens {
			ch <- streamToken{
				toolDoneID: toolID,
			}
			toolDoneSent = true
		}

		ch <- streamToken{msgID: msgID, chunk: word}
	}

	// Ensure tool is marked done before assistant message completes
	if sc != nil && toolStartSent && !toolDoneSent {
		ch <- streamToken{toolDoneID: toolID}
	}

	ch <- streamToken{msgID: msgID, done: true}
}

// tokenize splits text into chunks that preserve whitespace as separate tokens.
func tokenize(text string) []string {
	var tokens []string
	var buf strings.Builder
	for _, r := range text {
		if r == ' ' || r == '\n' || r == '\t' {
			if buf.Len() > 0 {
				tokens = append(tokens, buf.String())
				buf.Reset()
			}
			tokens = append(tokens, string(r))
		} else {
			buf.WriteRune(r)
		}
	}
	if buf.Len() > 0 {
		tokens = append(tokens, buf.String())
	}
	return tokens
}
