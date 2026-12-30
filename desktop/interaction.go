package main

import (
	"bytes"
	"encoding/json"
	"slices"
	"strings"

	"github.com/egoist/mygo/ui"
	"github.com/egoist/mygo/ui/markdown"
	planmode "go-harness/core/plan-mode"
	"go-harness/tui/client"
)

func (a *desktop) interaction(c *ui.Context, ask *client.Ask) {
	t := c.Theme()
	ui.Column(c.Key(ask.EventID)).FillWidth().MaxHeight(285).Padding(9, 14).Gap(8).Radius(12).
		Border(1, t.Border).Background(t.Surface).Children(func() {
		if ask.Kind == client.AskApproval {
			a.approval(c, ask)
			return
		}
		a.questions(c, ask)
	})
}

func (a *desktop) approval(c *ui.Context, ask *client.Ask) {
	conv := a.conversation()
	raw := approvalArgs(conv, ask)
	cwd := a.focusPath
	if conv.ID != ask.AgentID {
		cwd = ""
	}
	preview := previewApproval(ask.Approval.ToolName, raw, cwd)
	ui.Row(c).FillWidth().Gap(6).Children(func() {
		ui.Text(c, preview.title).Grow(1).MinWidth(0).SingleLine().Ellipsis("…").Tooltip(preview.title).FontWeight(650).Selectable()
		if preview.detail != "" {
			label := tr("查看参数")
			if a.expandedApproval == ask {
				label = tr("收起参数")
			}
			if ghost(c, label).Clicked() {
				if a.expandedApproval == ask {
					a.expandedApproval = nil
				} else {
					a.expandedApproval = ask
				}
			}
		}
	})
	if conv.ID != ask.AgentID {
		label := ask.AgentID
		if i := slices.IndexFunc(conv.Children, func(ch client.ChildRef) bool { return ch.ID == ask.AgentID }); i >= 0 && conv.Children[i].Label != "" {
			label = conv.Children[i].Label
		}
		origin := tr("请求来自子代理 · ") + label
		if preview.location == "" {
			preview.location = origin
		} else {
			preview.location = origin + " · " + preview.location
		}
	}
	ui.Text(c, preview.location).FontSize(12).SingleLine().Ellipsis("…").Tooltip(preview.location)
	detail := preview.detail
	if detail == "" || a.expandedApproval == ask {
		detail = raw
	}
	if detail == "" {
		detail = tr("等待工具参数，或后端未提供参数")
	}
	ui.Scroll(c.Key(a.expandedApproval == ask)).FillWidth().MaxHeight(120).Children(func() {
		ui.Column(c).FillWidth().Gap(4).Children(func() {
			if reason := displayReason(ask.Approval); reason != "" && (reason != preview.escalationReason || a.expandedApproval == ask) {
				ui.Text(c, reason).Selectable()
			}
			ui.Text(c, detail).Selectable().Font("Consolas").FontSize(12)
		})
	})
	ui.Row(c).Gap(7).Justify(ui.End).Children(func() {
		small(c, approvalScope(ask.Approval.ToolName))
		ui.Spacer(c)
		disabled := a.answering != ""
		reject := ui.Button(c, tr("拒绝")).Disabled(disabled)
		allow := ui.PrimaryButton(c, tr("允许一次")).Disabled(disabled)
		// The approval row disappears after the decision. Preserve ongoing
		// text editing without forwarding subsequent keys to a shell.
		if c.FocusTakesText() && !a.shellInputFocused {
			reject.KeepFocus()
			allow.KeepFocus()
		}
		if reject.Clicked() {
			a.answer(ask, client.ApprovalReject)
		}
		if allow.Clicked() {
			a.answer(ask, client.ApprovalAllow)
		}
	})
}

func approvalScope(tool string) string {
	if tool == "permission_preset" {
		return tr("更改该会话权限，重启后仍生效")
	}
	return tr("授权仅用于这次工具请求")
}

func approvalArgs(conv *client.Conversation, ask *client.Ask) string {
	raw := ask.Approval.Arguments
	if len(raw) == 0 && conv.ID == ask.AgentID && ask.Approval.CallID != "" {
		if item := conv.ToolByCall(ask.Approval.CallID); item != nil && item.Tool != nil && item.Tool.Args != "" {
			raw = json.RawMessage(item.Tool.Args)
		}
	}
	var pretty bytes.Buffer
	if len(raw) <= 32<<10 && json.Indent(&pretty, raw, "", "  ") == nil {
		return pretty.String()
	}
	return string(raw)
}

// Store retains the same Ask across navigation and failed answers.
// Question IDs are local to that request.
type questionDraft struct {
	choices map[string][]string
	custom  map[string]*string
}

func (a *desktop) pruneQuestionDrafts() {
	if a.expandedApproval != nil && (a.store == nil || !slices.Contains(a.store.Asks, a.expandedApproval)) {
		a.expandedApproval = nil
	}
	for ask := range a.questionDrafts {
		if a.store == nil || !slices.Contains(a.store.Asks, ask) {
			delete(a.questionDrafts, ask)
		}
	}
}

func (a *desktop) draftForAsk(ask *client.Ask) *questionDraft {
	if d := a.questionDrafts[ask]; d != nil {
		return d
	}
	if a.questionDrafts == nil {
		a.questionDrafts = make(map[*client.Ask]*questionDraft)
	}
	d := &questionDraft{choices: make(map[string][]string), custom: make(map[string]*string)}
	for _, q := range ask.Questions {
		d.custom[q.ID] = new(string)
	}
	a.questionDrafts[ask] = d
	return d
}

func (a *desktop) questions(c *ui.Context, ask *client.Ask) {
	d := a.draftForAsk(ask)
	if len(ask.Questions) == 1 {
		q := ask.Questions[0]
		if q.Intent != nil && q.Intent.Kind == "plan-review" && q.Intent.Approve != "" {
			a.planReview(c, ask, q, d.custom[q.ID])
			return
		}
	}
	ui.Text(c, tr("需要你的回答")).FontWeight(650)
	ui.Scroll(c).MaxHeight(178).FillWidth().Children(func() {
		ui.Column(c).FillWidth().Gap(9).Children(func() {
			for _, q := range ask.Questions {
				ui.Column(c.Key(q.ID)).Gap(5).Children(func() { d.question(c, q) })
			}
		})
	})
	answers := make([]client.QuestionAnswer, 0, len(ask.Questions))
	for _, q := range ask.Questions {
		selected, custom := d.choices[q.ID], strings.TrimSpace(*d.custom[q.ID])
		if len(selected) != 0 || custom != "" {
			answers = append(answers, client.QuestionAnswer{ID: q.ID, Selected: selected, Custom: custom})
		}
	}
	ui.Row(c).Gap(7).Justify(ui.End).Children(func() {
		if ui.Button(c, tr("跳过")).Disabled(a.answering != "").Clicked() {
			a.answer(ask, map[string]any{"answers": []client.QuestionAnswer{}})
		}
		if ui.PrimaryButton(c, tr("提交回答")).Disabled(a.answering != "" || len(answers) != len(ask.Questions)).Clicked() {
			a.answer(ask, map[string]any{"answers": answers})
		}
	})
}

func (a *desktop) planReview(c *ui.Context, ask *client.Ask, q client.Question, feedback *string) {
	if ask.AgentID != a.focusID {
		small(c, tr("计划来自子代理"))
	}
	ui.Text(c, tr("审阅执行计划")).FontWeight(650)
	ui.Scroll(c.Key(ask.EventID)).MaxHeight(145).FillWidth().Children(func() {
		markdown.View(c, q.Detail, nil)
	})
	ui.TextArea(c, feedback).Height(49).FillWidth().Label(tr("计划反馈")).Placeholder(tr("指出需要调整的内容")).Disabled(a.answering != "")
	ui.Row(c).Justify(ui.End).Gap(8).Children(func() {
		send := func(label, custom string) {
			a.answer(ask, map[string]any{"answers": []client.QuestionAnswer{
				{ID: q.ID, Selected: []string{label}, Custom: custom},
			}})
		}
		if ui.Button(c, tr("反馈后继续规划")).Disabled(a.answering != "").Clicked() {
			send(planmode.KeepPlanningLabel, strings.TrimSpace(*feedback))
		}
		if ui.PrimaryButton(c, tr("批准并执行")).Disabled(a.answering != "").Clicked() {
			send(q.Intent.Approve, "")
		}
	})
}

func (d *questionDraft) question(c *ui.Context, q client.Question) {
	off, on := "○  ", "●  "
	hint := tr("单选")
	if q.MultiSelect {
		hint = tr("多选")
		off, on = "□  ", "■  "
	}
	ui.Text(c, q.Question+"  ·  "+hint).FontWeight(600).Selectable()
	if q.Detail != "" {
		markdown.View(c, q.Detail, nil)
	}
	for _, option := range q.Options {
		choices := d.choices[q.ID]
		i := slices.Index(choices, option.Label)
		label := off + option.Label
		if i >= 0 {
			label = on + option.Label
		}
		if ghost(c, label).Tooltip(questionOptionHint(option)).Clicked() {
			switch {
			case i >= 0:
				d.choices[q.ID] = slices.Delete(slices.Clone(choices), i, i+1)
			case q.MultiSelect:
				d.choices[q.ID] = append(slices.Clone(choices), option.Label)
			default:
				d.choices[q.ID] = []string{option.Label}
			}
		}
	}
	ui.TextInput(c, d.custom[q.ID]).Placeholder(tr("填写其他回答")).FillWidth()
}

func questionOptionHint(option client.QuestionOption) string {
	if option.Description == "" || option.Description == option.Label {
		return option.Label
	}
	return option.Label + "\n" + option.Description
}
