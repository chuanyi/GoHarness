package main

import workspacechanges "go-harness/deliverables/workspace-changes"

type inspection struct {
	tab     inspectorTab
	preview *filePreview
	review  *changeReview
}

func (a *desktop) saveInspection() {
	a.visiblePreview = nil
	if a.focusID == "" || a.child != nil {
		return
	}
	if a.inspections == nil {
		a.inspections = make(map[string]inspection)
	}
	// Do not retain large decoded images while another session is active.
	for p := a.preview; p != nil; p = p.previous {
		if p.image != nil {
			p.image = nil
			p.loadedOffset = 0
		}
	}
	a.inspections[a.focusID] = inspection{a.activeInspectorTab(), a.preview, a.review}
}

func (a *desktop) restoreInspection(id string) {
	if s, ok := a.inspections[id]; ok {
		delete(a.inspections, id)
		a.inspectorTab, a.preview, a.review = s.tab, s.preview, s.review
		if s.review != nil {
			a.changeCards = map[changeKey]*changeCard{s.review.changeKey: s.review.card}
		}
	}
}

func (a *desktop) inspectPath(path string, line int) {
	tab, open, prev := a.activeInspectorTab(), a.inspector, a.preview
	if a.focusID == "" || path == "" {
		return
	}
	a.showFileAt(a.focusID, path, false, line)
	p := a.preview
	switch {
	case !open:
		p.closeOnBack = true
	case tab != inspectorFiles:
		p.back = tab
	case prev != nil:
		if prev.previous != nil {
			prev = prev.previous
		}
		p.previous = prev
	}
}

func firstChangeLine(diff *workspacechanges.FileDiff) int {
	if diff.Coarse || !diff.After {
		return 1
	}
	for _, h := range diff.Hunks {
		n := h.NewStart
		for _, s := range h.Lines {
			if len(s) > 0 && s[0] == '+' {
				return max(1, n)
			}
			if len(s) == 0 || s[0] != '-' {
				n++
			}
		}
	}
	return 1
}
