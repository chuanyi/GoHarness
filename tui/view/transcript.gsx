package view

import (
	tui "github.com/grindlemire/go-tui"

	"go-harness/tui/client"
)

// Transcript renders every conversation row (Claude Code layout: a ●
// bullet per assistant / tool row, ⎿ for tool output, > for the user).
templ Transcript(items []*client.Item, width int, expanded bool, rc *renderCtx) {
	<div class="flex-col shrink-0">
		for _, it := range visibleItems(items) {
			@ItemView(it, width, expanded, rc)
		}
	</div>
}

templ ItemView(it *client.Item, width int, expanded bool, rc *renderCtx) {
	body := <div class="grow min-w-0 flex-col"></div>
	bullet := rc.attach(body, it, inner(width, 2), expanded)
	if it.Kind == client.ItemUser {
		@UserRow(it.Text, width)
	} else if it.Kind == client.ItemAssistant {
		<div class="flex shrink-0 pb-1" width={width}>
			<span class="shrink-0">{bullet}</span>
			{body}
		</div>
	} else if it.Kind == client.ItemTool {
		<div class="flex-col shrink-0 pb-1" width={width}>
			<div class="flex shrink-0">
				<span class="shrink-0" textStyle={bulletStyle(it)}>{"● "}</span>
				<span class="grow min-w-0 font-bold">{toolTitle(it.Tool)}</span>
			</div>
			<div class="flex shrink-0">
				<span class="shrink-0 pl-2 text-bright-black">{"⎿  "}</span>
				{body}
			</div>
		</div>
	} else if it.Kind == client.ItemCommand {
		<div class="flex-col shrink-0 pb-1" width={width}>
			<div class="flex shrink-0" background={styleUserBg()}>
				<span class="shrink-0" textStyle={styleUserPrompt()}>{"❯ "}</span>
				<span class="grow min-w-0" textStyle={styleUserText()}>{it.Text}</span>
			</div>
			if it.Detail != "" {
				<div class="flex shrink-0">
					<span class="shrink-0 pl-2 text-bright-black">{"⎿  "}</span>
					<span class="grow min-w-0" textStyle={commandStyle(it)}>{it.Detail}</span>
				</div>
			}
		</div>
	} else if it.Kind == client.ItemError {
		<div class="flex shrink-0 pb-1" width={width}>
			<span class="shrink-0 pl-2 text-bright-black">{"⎿  "}</span>
			<span class="grow min-w-0 text-red">{requestHint(it.Text)}</span>
		</div>
	} else {
		<div class="flex shrink-0 pb-1" width={width}>
			<span class="shrink-0 pl-2 text-bright-black">{"⎿  "}</span>
			<span class="grow min-w-0 text-bright-black">{it.Text}</span>
		</div>
	}
}

// UserRow is a user prompt in the transcript: Claude Code's gray band
// across the row, a dim ❯ and bright text.
templ UserRow(text string, width int) {
	<div class="flex shrink-0 mb-1" width={width} background={styleUserBg()}>
		<span class="shrink-0" textStyle={styleUserPrompt()}>{"❯ "}</span>
		<span class="grow min-w-0" textStyle={styleUserText()}>{text}</span>
	</div>
}
