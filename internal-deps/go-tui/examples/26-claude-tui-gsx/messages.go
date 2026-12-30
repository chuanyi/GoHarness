package main

import "fmt"

// Role distinguishes message types.
type Role int

const (
	RoleUser      Role = iota
	RoleAssistant
	RoleTool // tool-use call + result
)

// ToolStatus tracks the lifecycle of a tool call.
type ToolStatus int

const (
	ToolRunning ToolStatus = iota // still executing
	ToolSuccess                   // finished successfully
	ToolError                     // finished with error
)

// ChatMessage represents a single turn in the conversation.
type ChatMessage struct {
	ID      int
	Role    Role
	Content string
	Done    bool // false while streaming

	// Tool-only fields (set when Role == RoleTool)
	ToolName    string     // e.g. "read_file"
	ToolInput   string     // call-site summary, e.g. `("src/main.go")`
	ToolSummary string     // one-line summary shown when collapsed
	ToolResult  string     // full multi-line output shown when expanded
	ToolStatus  ToolStatus
	Collapsed   bool // true = show summary line only (default after Done)
}

func (m ChatMessage) Label() string {
	switch m.Role {
	case RoleUser:
		return "You"
	case RoleTool:
		return "Tool"
	default:
		return "Claude"
	}
}

// LineCount estimates how many terminal rows this message occupies.
func (m ChatMessage) LineCount(width int) int {
	if width <= 0 {
		width = 80
	}

	if m.Role == RoleTool {
		if !m.Done {
			// Running: only header + padding_bottom, no body yet
			return 2
		}
		if m.Collapsed {
			// Done+Collapsed: header + summary line + padding_bottom
			return 3
		}
		// Done+Expanded: header + result content + padding_bottom
		lines := 2
		col := 0
		for _, ch := range m.ToolResult {
			if ch == '\n' {
				lines++
				col = 0
				continue
			}
			col++
			if col >= width-2 { // -2 for left indent
				lines++
				col = 0
			}
		}
		if col > 0 {
			lines++
		}
		return lines
	}

	// User / Assistant
	lines := 1
	col := 0
	if m.Role == RoleAssistant {
		// Assistant messages are rendered as markdown. Blank lines (\n\n) are
		// absorbed by the parser (paragraphs are rendered adjacent), so only
		// the FIRST of consecutive newlines counts as a line break.
		prevNL := false
		for _, ch := range m.Content {
			if ch == '\n' {
				if !prevNL {
					lines++
					col = 0
				}
				prevNL = true
			} else {
				prevNL = false
				col++
				if col >= width {
					lines++
					col = 0
				}
			}
		}
	} else {
		for _, ch := range m.Content {
			if ch == '\n' {
				lines++
				col = 0
				continue
			}
			col++
			if col >= width {
				lines++
				col = 0
			}
		}
	}
	if col > 0 {
		lines++
	}
	lines++ // separator blank line
	return lines
}

// sampleConversation returns a pre-built conversation that includes
// user, assistant, and tool-use messages for demo purposes.
func sampleConversation() []ChatMessage {
	msgs := []ChatMessage{
		{
			ID:      1,
			Role:    RoleUser,
			Content: "Can you explain how Claude Code's TUI works internally?",
			Done:    true,
		},
		{
			ID:   2,
			Role: RoleAssistant,
			Content: `Sure! Let me check the source first.`,
			Done: true,
		},
		// tool call: read a file
		{
			ID:          3,
			Role:        RoleTool,
			ToolName:    "read_file",
			ToolInput:   `("src/renderer/buffer.ts")`,
			ToolSummary: "148 lines read",
			ToolResult: `// buffer.ts — double-buffered cell array
export class Buffer {
  private front: Cell[][];
  private back:  Cell[][];

  constructor(width: number, height: number) {
    this.front = makeGrid(width, height);
    this.back  = makeGrid(width, height);
  }

  diff(): CellChange[] {
    const changes: CellChange[] = [];
    for (let y = 0; y < this.back.length; y++) {
      for (let x = 0; x < this.back[y].length; x++) {
        if (!cellEqual(this.front[y][x], this.back[y][x])) {
          changes.push({ x, y, cell: this.back[y][x] });
        }
      }
    }
    return changes;
  }
  // ... 148 lines total
}`,
			ToolStatus: ToolSuccess,
			Done:       true,
			Collapsed:  true,
		},
		{
			ID:   4,
			Role: RoleAssistant,
			Content: "## Claude Code TUI Architecture\n\nClaude Code's TUI is built on a custom fork of the Ink framework. Here's how the pieces fit together:\n\n### Core subsystems\n\n| Subsystem | Technology | Purpose |\n|-----------|-----------|----------|\n| Renderer | Double-buffer diff | Write only changed cells to stdout |\n| Layout | Yoga Flexbox (WASM) | CSS-identical box model in the terminal |\n| Screen | DEC 1049 alt-screen | Clean fullscreen canvas, no scrollback |\n| Input | Raw mode + VT parsing | Keyboard, mouse, resize events |\n\n### Rendering pipeline\n\nEvery frame runs three stages:\n\n1. **Layout pass** — Flexbox constraints resolve to concrete `(x, y, w, h)` rects\n2. **Render pass** — Each element writes into the back cell buffer\n3. **Diff + flush** — Only changed cells are emitted to stdout\n\nThe diff algorithm:\n\n```typescript\ndiff(): CellChange[] {\n  const changes: CellChange[] = [];\n  for (let y = 0; y < this.back.length; y++)\n    for (let x = 0; x < this.back[y].length; x++)\n      if (!cellEqual(this.front[y][x], this.back[y][x]))\n        changes.push({ x, y, cell: this.back[y][x] });\n  return changes;\n}\n```\n\n> **Key insight**: if nothing changed since the last frame, the dirty flag stays clear and the entire pipeline is skipped — zero stdout writes at idle.",
			Done: true,
		},
		{
			ID:      5,
			Role:    RoleUser,
			Content: "How does the smooth scrolling work?",
			Done:    true,
		},
		// tool call: search codebase
		{
			ID:          6,
			Role:        RoleTool,
			ToolName:    "search_files",
			ToolInput:   `(pattern="pendingScrollDelta", path="src/")`,
			ToolSummary: "3 matches in 2 files",
			ToolResult: `src/components/ChatPane.tsx:112
  const pendingScrollDelta = useRef(0);

src/components/ChatPane.tsx:198
  pendingScrollDelta.current += event.deltaY;

src/hooks/useScroll.ts:44
  const step = drainAdaptive(pendingScrollDelta.current);`,
			ToolStatus: ToolSuccess,
			Done:       true,
			Collapsed:  true,
		},
		{
			ID:   7,
			Role: RoleAssistant,
			Content: "## Smooth Scrolling Implementation\n\nSmooth scrolling bypasses React state entirely. Scroll events write directly to a **mutable ref** so no reconciler pass is triggered:\n\n```typescript\n// ChatPane.tsx — wheel handler\nconst pendingScrollDelta = useRef(0);\n\nfunction onWheel(e: WheelEvent) {\n  pendingScrollDelta.current += e.deltaY; // direct mutation, no setState\n}\n```\n\nA drain loop running every ~4 ms reads the pending delta and applies it in adaptive steps:\n\n```typescript\n// useScroll.ts — drain algorithm\nexport function drainAdaptive(pending: number, viewH: number): number {\n  const abs  = Math.abs(pending);\n  const step = Math.max(4, Math.floor(abs * 0.75));\n  return Math.min(step, viewH - 1); // clamp to viewport\n}\n```\n\n### Why it feels smooth\n\n- **Large queue** → large step → content jumps to destination quickly\n- **Small queue** → small step → gentle ease-out as momentum drains\n- **Zero queue** → no render triggered at all\n\n> This is the same *spring-decay* pattern used by iOS UIScrollView, just implemented in ~20 lines of TypeScript.",
			Done: true,
		},
		{
			ID:      8,
			Role:    RoleUser,
			Content: "Can you run the test suite to make sure nothing is broken?",
			Done:    true,
		},
		// tool call: run tests (failure example)
		{
			ID:          9,
			Role:        RoleTool,
			ToolName:    "bash",
			ToolInput:   `("npm test -- --testPathPattern=scroll")`,
			ToolSummary: "exit 1 — 2 tests failed",
			ToolResult: `> claude-code@1.0.0 test
> jest --testPathPattern=scroll

 FAIL  src/hooks/useScroll.test.ts
  ● drainAdaptive › clamps step to viewportHeight-1
    Expected: 23
    Received: 24

  ● drainAdaptive › handles zero pending
    TypeError: Cannot read property 'current' of undefined

Test Suites: 1 failed, 1 passed, 2 total
Tests:       2 failed, 6 passed, 8 total
Time:        1.842s`,
			ToolStatus: ToolError,
			Done:       true,
			Collapsed:  true,
		},
		{
			ID:   10,
			Role: RoleAssistant,
			Content: "Two test failures — both are straightforward to fix.\n\n### Fix 1: off-by-one in `drainAdaptive`\n\n```diff\n-  const maxStep = viewH - 1;\n+  const maxStep = Math.max(1, viewH - 1);\n```\n\nThe original code returned `0` when `viewH === 1`, causing an infinite drain loop.\n\n### Fix 2: missing ref mock in test setup\n\nThe test was calling `drainAdaptive(pendingScrollDelta.current, ...)` but `pendingScrollDelta` was `undefined` — the `useRef` mock wasn't returning a `{ current }` object:\n\n```typescript\n// Before (broken)\njest.mock('react', () => ({ useRef: jest.fn() }));\n\n// After (fixed)\njest.mock('react', () => ({\n  useRef: jest.fn(() => ({ current: 0 })),\n}));\n```\n\n### Summary\n\n| Failure | Root cause | Fix |\n|---------|-----------|-----|\n| `clamps step to viewportHeight-1` | Missing `Math.max(1,…)` guard | Add guard |\n| `handles zero pending` | `useRef` mock missing `current` | Return `{ current: 0 }` |\n\nApplying both patches now.",
			Done: true,
		},
	}

	// Add filler Q&A pairs (with occasional tool calls) to make the list scrollable.
	for i := 11; i <= 24; i += 3 {
		qNum := (i - 8) / 3
		msgs = append(msgs, ChatMessage{
			ID:      i,
			Role:    RoleUser,
			Content: fmt.Sprintf("Question #%d: What are best practices for terminal UI performance?", qNum),
			Done:    true,
		})
		// Insert a tool call every other cycle
		if qNum%2 == 0 {
			msgs = append(msgs, ChatMessage{
				ID:          i + 1,
				Role:        RoleTool,
				ToolName:    "read_file",
				ToolInput:   fmt.Sprintf(`("docs/perf-tip-%d.md")`, qNum),
				ToolSummary: fmt.Sprintf("%d lines read", 20+qNum*3),
				ToolResult:  fmt.Sprintf("# Perf Tip #%d\n\nMinimize terminal writes. Batch updates. Use differential rendering.\n\nTarget under 4 KB per frame at 60 fps.", qNum),
				ToolStatus:  ToolSuccess,
				Done:        true,
				Collapsed:   true,
			})
		}
		msgs = append(msgs, ChatMessage{
			ID:   i + 2,
			Role: RoleAssistant,
			Content: fmt.Sprintf(`Answer #%d: Minimize terminal writes. Every byte written to stdout has overhead. Use differential rendering (only write changed cells), batch updates, and avoid full-screen redraws when a partial update suffices.

For scrolling specifically, prefer ANSI hardware scroll (CSI r + CSI S/T) when only the viewport is shifting — this moves memory on the GPU rather than repainting every cell.

Tip: Profile your frame budget. At 60 fps you have ~16 ms per frame. The bottleneck is almost always terminal I/O.`, qNum),
			Done: true,
		})
	}

	return msgs
}
