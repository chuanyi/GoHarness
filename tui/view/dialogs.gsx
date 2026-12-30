package view

import (
	tui "github.com/grindlemire/go-tui"
)

// Dialog is the panel that replaces the composer while an approval or
// ask_user question is pending (Claude Code permission prompt layout).
templ Dialog(d dialog, width int) {
	box := <div class="flex-col shrink-0"></div>
	more := attachBody(box, d, width)
	<div class="flex-col shrink-0 border-rounded border-[#D77757] px-1" width={width}>
		<span class="shrink-0 font-bold" textStyle={styleAccent()}>{d.Title}</span>
		if d.Tabs != "" {
			<span class="shrink-0 text-bright-black">{d.Tabs}</span>
		}
		<span class="shrink-0 h-1">{""}</span>
		if d.Intro != "" {
			<span class="shrink-0">{d.Intro}</span>
		}
		{box}
		if more != "" {
			<span class="shrink-0 pl-2 text-bright-black">{more}</span>
		}
		if d.hasBody() {
			<span class="shrink-0 h-1">{""}</span>
		}
		<span class="shrink-0">{d.Prompt}</span>
		for _, ch := range d.Choices {
			<div class="flex shrink-0">
				<span class="shrink-0 w-2" textStyle={choiceStyle(ch)}>{choiceMarker(ch)}</span>
				<span class="grow min-w-0" textStyle={choiceStyle(ch)}>{choiceText(ch)}</span>
			</div>
			if ch.Desc != "" {
				<span class="shrink-0 pl-5 text-bright-black">{ch.Desc}</span>
			}
		}
		if d.Typing {
			<span class="shrink-0 pl-2">{"> " + d.Custom + "▌"}</span>
		}
		<span class="shrink-0 h-1">{""}</span>
		<span class="shrink-0 text-bright-black">{d.Footer}</span>
	</div>
}
