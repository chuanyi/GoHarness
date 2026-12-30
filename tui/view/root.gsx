package view

import (
	tui "github.com/grindlemire/go-tui"
)

// Welcome is the banner at the top of every transcript.
templ Welcome(cwd string, session string, width int) {
	<div class="flex-col shrink-0 border-rounded border-[#D77757] px-1 mb-1" width={width}>
		<span class="shrink-0" textStyle={styleAccent()}>{"✻ Welcome to go-harness!"}</span>
		<span class="shrink-0 h-1">{""}</span>
		<span class="shrink-0 pl-2 text-bright-black">{"/help for help · /clear for a new session"}</span>
		<span class="shrink-0 h-1">{""}</span>
		<span class="shrink-0 pl-2 text-bright-black">{"cwd: " + cwd}</span>
		<span class="shrink-0 pl-2 text-bright-black">{"session: " + session}</span>
	</div>
}

templ (r *Root) Render() {
	<div class="flex-col h-full">
		<div
			ref={r.scrollRef}
			class="flex-col overflow-y-scroll grow px-1"
			scrollOffset={0, r.beginFrame()}
			hideScrollbar={!r.showScrollbar}
		>
			@VirtualTranscript(r)
		</div>
		if r.running() {
			<div class="flex shrink-0 px-1">
				<span class="shrink-0" textStyle={styleAccent()}>{r.spinnerText()}</span>
			</div>
		}
		@Panel(r.todoLinesForPanel())
		if g := r.goalLine(); g != "" {
			<div class="flex shrink-0 px-1">
				<span class="grow min-w-0 text-cyan">{g}</span>
			</div>
		}
		for _, q := range r.queued() {
			<div class="flex shrink-0 px-1">
				<span class="shrink-0 pl-2 text-bright-black">{"⎿  queued: "}</span>
				<span class="grow min-w-0 text-bright-black">{q}</span>
			</div>
		}
		if r.showJump() {
			<div class="flex justify-center shrink-0">
				<span ref={r.jumpRef} class="shrink-0 bg-[#555555] text-white">{" Jump to bottom (ctrl+end) ↓ "}</span>
			</div>
		}
		if d, ok := r.dialogOnScreen(); ok {
			@Dialog(d, r.width())
		} else {
			<span class="shrink-0" textStyle={styleComposerRule()}>{r.composerRule()}</span>
			<div class="flex shrink-0">
				<span class="shrink-0 text-bright-black">{"❯ "}</span>
				@r.composer
			</div>
			<span class="shrink-0" textStyle={styleComposerRule()}>{r.composerRule()}</span>
			for _, ln := range r.menuRows() {
				<span class="shrink-0 px-2" textStyle={ln.Style}>{ln.Text}</span>
			}
		}
		<div class="flex shrink-0 px-2">
			<span class="grow min-w-0" textStyle={r.footerLeftStyle()}>{r.footerLeft()}</span>
			<span class="shrink-0 pl-2 text-bright-black">{r.footerRight()}</span>
		</div>
	</div>
}

// Panel is a ⎿-prefixed block of styled lines under the spinner.
templ Panel(lines []line) {
	<div class="flex shrink-0 px-1">
		if len(lines) > 0 {
			<span class="shrink-0 pl-2 text-bright-black">{"⎿  "}</span>
			<div class="grow min-w-0 flex-col">
				for _, ln := range lines {
					<span class="shrink-0" textStyle={ln.Style}>{ln.Text}</span>
				}
			</div>
		}
	</div>
}
