package main

import tui "github.com/grindlemire/go-tui"

// Render builds the two-panel explorer overlay.
// The outer <modal> handles backdrop, Escape, and focus trapping.
// ExplorerModal.KeyMap() (OnPreemptStop bindings) intercepts navigation keys
// before the modal's AnyKey catch-all fires.
templ (e *ExplorerModal) Render() {
	<modal open={e.show} backdrop="dim" trapFocus={true} closeOnEscape={true}>
		<div class="flex flex-col border-rounded border-cyan bg-black"
			width={e.explorerWidth()}
			height={e.explorerHeight()}
			borderTitle={"Explorer"}
		>
			// ── Main area: tree + divider + preview ───────────────────────────
			<div class="flex grow">
				// ── Left: File Tree ───────────────────────────────────────────
				<div class="flex-col shrink-0" width={e.treeWidth()}>
					<div class="h-1 shrink-0 bg-[#0a0a2a] px-1">
						<span class="text-cyan font-bold">{"  Files"}</span>
					</div>
					<div
						ref={e.treeScrollRef}
						class="flex-col overflow-y-scroll grow"
						scrollOffset={0, e.treeScrollY.Get()}
					>
						for i, vn := range e.flatNodes.Get() {
							<div ref={e.nodeRefs} key={i} class="shrink-0">
								<span class="truncate nowrap" textStyle={e.nodeStyle(i, vn)}>{e.nodeLabel(vn)}</span>
							</div>
						}
					</div>
				</div>
				// ── Vertical divider ─────────────────────────────────────────
				<div class="w-1 bg-[#1a1a3a] shrink-0" />
				// ── Right: Preview ────────────────────────────────────────────
				<div class="flex-col grow">
					<div class="h-1 shrink-0 bg-[#0a0a2a] px-1">
						<span class="text-yellow font-bold">{" " + e.previewTitle()}</span>
					</div>
					<div
						ref={e.previewScrollRef}
						class="grow overflow-y-scroll"
						scrollOffset={0, e.previewScrollY.Get()}
					>
						<markdown source={e.previewContent.Get()} width={e.previewWidth()-2} theme={e.mdTheme()} />
					</div>
				</div>
			</div>
			// ── Status bar ────────────────────────────────────────────────────
			<div class="h-1 shrink-0 bg-[#0a0a2a] px-1">
				<span class="font-dim text-white">{e.helpLine()}</span>
			</div>
		</div>
	</modal>
}
