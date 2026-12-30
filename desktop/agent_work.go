package main

import (
	"crypto/rand"
	"fmt"
	"strconv"
	"strings"

	"github.com/egoist/mygo/ui"
	"go-harness/tui/client"
)

type childView struct {
	ref                                  client.ChildRef
	draft, requestID, delivery, lastBody string
	sending, stopping                    bool
}

func (v *childView) scope(parentID string) map[string]string {
	return map[string]string{"parentSessionId": parentID, "childSessionId": v.ref.ID, "mode": v.ref.Mode}
}

func (a *desktop) openChild(parent *client.Conversation, ref client.ChildRef) {
	a.rememberThread()
	a.hideShell()
	a.closeJobLog()
	a.schedules, a.goalEdit = nil, nil
	a.childParents[ref.ID] = parent.ID
	a.saveInspection()
	a.child = &childView{ref: ref}
	a.input = ""
	a.followChild()
}

func (a *desktop) followChild() {
	a.resetTranscript()
	_ = a.store.AttachChild(a.focusID, a.child.ref)
}

func (a *desktop) childThread(c *ui.Context, width float32) {
	v := a.child
	conv := a.conversation()
	if err := a.store.FollowError; err != nil || conv == nil || conv.Header.ID == "" {
		ui.Column(c).Grow(1).AlignItems(ui.Center).Justify(ui.Center).Gap(10).Children(func() {
			if err == nil {
				small(c, tr("正在打开子代理记录…"))
			} else {
				ui.Text(c, followErrorText(err)).Selectable()
				if ui.Button(c, tr("重试打开子代理")).Clicked() {
					a.followChild()
				}
			}
		})
		return
	}
	if !conv.Running {
		v.stopping = false
	}
	a.transcript(c, conv, width)
	ui.Column(c).FillWidth().MaxWidth(758).AlignSelf(ui.Center).Padding(5, 22, 14, 22).Gap(7).Children(func() {
		if ask := a.activeAsk(); ask != nil {
			a.interaction(c, ask)
		}
		if a.status != "" {
			ui.Text(c, a.status).Selectable().TextColor(c.Theme().Danger)
		}
		if v.ref.Mode != "continuable" {
			small(c, tr("一次性子代理记录"))
			return
		}
		if len(conv.Queued) > 0 {
			small(c, fmt.Sprintf(tr("队列 · %d 条  %s"), len(conv.Queued), ellipsis(conv.Queued[0], 64)))
		}
		ui.Column(c).FillWidth().Padding(9, 12).Gap(5).Radius(19).Border(1, c.Theme().Border).Children(func() {
			ui.TextArea(c.Key(v.ref.ID), &v.draft).Label(tr("子代理消息")).Placeholder(tr("告诉这个子代理接下来做什么")).
				Height(68).FillWidth().Background(ui.Transparent).BorderWidth(0).
				OnTextKey(func(k ui.TextKey) bool { return a.composerKey(k, conv, &v.draft) })
			ui.Row(c).AlignItems(ui.Center).Gap(8).Children(func() {
				if conv.Running {
					ui.PopoverMenuButton(c, tr("子代理操作"), func(m *ui.Menu) {
						a.menuOpen = true
						if m.Item(tr("停止子代理")).Disabled(v.stopping).Chosen() {
							a.stopChild()
						}
					})
				}
				ui.Spacer(c)
				a.composerAction(c, conv, strings.TrimSpace(v.draft) != "", v.sending, v.stopping, a.stopChild)
			})
		})
	})
}

func childName(ref client.ChildRef) string {
	if ref.Label != "" {
		return ref.Label
	}
	return ref.ID
}

func (a *desktop) promptChild(delivery string) {
	v, conv := a.child, a.conversation()
	if v == nil || v.ref.Mode != "continuable" || v.sending || v.stopping || conv == nil || conv.Header.ID == "" {
		return
	}
	source := v.draft
	body := strings.TrimSpace(source)
	if body == "" || (delivery == "steer" && !conv.Running) {
		return
	}
	if delivery == "" {
		delivery = "queue"
	}
	if v.requestID == "" || v.delivery != delivery || v.lastBody != body {
		v.requestID, v.delivery, v.lastBody = rand.Text(), delivery, body
	}
	scope := v.scope(a.focusID)
	req := map[string]any{
		"parentSessionId": scope["parentSessionId"], "childSessionId": scope["childSessionId"],
		"mode": scope["mode"], "delivery": delivery, "requestId": v.requestID,
		"content": []client.PromptPart{{Type: "text", Text: body}},
	}
	a.status, v.sending = "", true
	a.call("subagents/prompt", req, nil, func(err error) {
		v.sending = false
		if a.child != v {
			return
		}
		if err != nil {
			a.status = tr("子代理发送失败 · ") + err.Error()
			return
		}
		v.requestID = ""
		if v.draft == source {
			v.draft = ""
		}
	})
}

func (a *desktop) stopChild() {
	v := a.child
	v.stopping, a.status = true, ""
	a.call("subagents/interruptByParent", v.scope(a.focusID), nil, func(err error) {
		if err != nil && a.child == v {
			v.stopping = false
			a.status = tr("子代理停止失败 · ") + err.Error()
		}
	})
}

type goalRef struct {
	ID       string `json:"id"`
	Revision int    `json:"revision"`
}

type goalEditor struct {
	open, busy                   bool
	objective, rounds, errorText string
	ref                          goalRef
	sessionID                    string
}

func (a *desktop) goalDetails(c *ui.Context, conv *client.Conversation) {
	if !a.store.Transport().Has("goals/create") {
		return
	}
	busy := a.goalBusy[conv.ID]
	goal := conv.Goal.Goal
	ui.Row(c).FillWidth().AlignItems(ui.Center).Gap(4).Children(func() {
		ui.Text(c, tr("目标")).Grow(1).FontWeight(650)
		if goal == nil {
			if ghost(c, tr("设置目标")).Disabled(busy).Clicked() {
				a.goalEdit = &goalEditor{open: true, sessionID: conv.ID}
			}
		} else if ghost(c, tr("编辑")).Label(tr("编辑目标")).Disabled(busy).Clicked() {
			ref := goalRef{goal.Ref.ID, goal.Ref.Revision}
			a.goalEdit = &goalEditor{open: true, sessionID: conv.ID, ref: ref, objective: goal.Objective, rounds: strconv.Itoa(goal.MaxGoalRounds)}
		}
	})
	if goal == nil {
		small(c, tr("此会话尚未设置目标"))
		return
	}
	ref := goalRef{goal.Ref.ID, goal.Ref.Revision}
	phase, color := goal.Phase, c.Theme().TextMuted
	switch phase {
	case "active":
		phase, color = tr("进行中"), workbenchColors(c).accent
	case "paused":
		phase = tr("已暂停")
	case "blocked":
		phase, color = tr("受阻"), c.Theme().Warning
	case "complete":
		phase, color = tr("已完成"), c.Theme().Success
	}
	ui.Column(c).FillWidth().Padding(10).Gap(6).Radius(9).
		Background(c.Theme().Surface).Border(1, c.Theme().Border).Children(func() {
		ui.Text(c, phase).AlignSelf(ui.Start).Padding(2, 6).Radius(5).
			FontSize(11).FontWeight(650).TextColor(color).Background(workbenchColors(c).canvas)
		ui.Text(c, goal.Objective).Selectable().FillWidth().FontWeight(620)
		if goal.BlockedReason != nil {
			small(c, goal.BlockedReason.Message)
		}
		small(c, fmt.Sprintf(tr("继续轮数 %d / %d"), conv.Goal.RoundsStarted, goal.MaxGoalRounds))
	})
	ui.Row(c).Wrap().Gap(5).Children(func() {
		if goal.Phase == "active" && ghost(c, tr("暂停目标")).Disabled(busy).Clicked() {
			a.mutateGoal(conv.ID, "pause", ref, nil)
		}
		if (goal.Phase == "paused" || goal.Phase == "blocked") && ghost(c, tr("恢复目标")).Disabled(busy).Clicked() {
			a.mutateGoal(conv.ID, "resume", ref, nil)
		}
		if goal.Phase == "active" && ghost(c, tr("完成目标")).Disabled(busy).Clicked() {
			a.mutateGoal(conv.ID, "complete", ref, nil)
		}
		if goal.Phase == "complete" && ghost(c, tr("设置新目标")).Disabled(busy).Clicked() {
			a.goalEdit = &goalEditor{open: true, sessionID: conv.ID}
		}
	})
}

func (a *desktop) workChildren(c *ui.Context, conv *client.Conversation) {
	ui.Text(c, tr("子代理")).FontWeight(650)
	if len(conv.Children) == 0 {
		small(c, tr("暂无子代理"))
	}
	for _, child := range conv.Children {
		name, mode := childName(child), tr("一次性")
		if child.Mode == "continuable" {
			mode = tr("可继续")
		}
		state := a.activity[child.ID]
		status, color := "", c.Theme().TextMuted
		switch {
		case state.running:
			status, color = tr("运行中"), c.Theme().Success
		case state.failure != "":
			status, color = tr("失败"), c.Theme().Danger
		case state.known && child.Mode == "continuable":
			status = tr("空闲")
		case state.known:
			status = tr("已结束")
		}
		button := sidebarButton(c.Key(child.ID), name+" · "+mode).FillWidth().Padding(5, 4)
		button.Children(func() {
			ui.Box(c).Size(25, 25).Shrink(0).Radius(7).AlignItems(ui.Center).Justify(ui.Center).
				Background(workbenchColors(c).selected).Children(func() {
				ui.Icon(c, childAvatarIcon).Size(15, 15).TextColor(workbenchColors(c).accent)
			})
			ui.Column(c).Grow(1).MinWidth(0).Children(func() {
				ui.Text(c, name).FillWidth().MaxLines(1).Ellipsis("…").Tooltip(name).FontWeight(600)
				small(c, mode)
			})
			if status != "" {
				ui.Text(c, status).FontSize(11).Shrink(0).TextColor(color)
			}
			ui.Icon(c, backIcon).Rotate(180).Size(12, 12).Shrink(0).TextColor(c.Theme().TextMuted)
		})
		if button.Clicked() {
			a.openChild(conv, child)
		}
	}
}

func (a *desktop) mutateGoal(sessionID, method string, ref goalRef, editor *goalEditor) {
	if a.goalBusy[sessionID] {
		return
	}
	req := map[string]any{"agentId": sessionID}
	if ref.ID != "" {
		req["ref"] = ref
	}
	if editor != nil {
		req["objective"] = strings.TrimSpace(editor.objective)
		if value := strings.TrimSpace(editor.rounds); value != "" {
			n, err := strconv.Atoi(value)
			if err != nil || n < 1 {
				editor.errorText = tr("最大轮数须为正整数")
				return
			}
			req["maxGoalRounds"] = n
		}
		editor.busy, editor.errorText = true, ""
	}
	a.goalBusy[sessionID], a.status = true, ""
	a.call("goals/"+method, req, nil, func(err error) {
		delete(a.goalBusy, sessionID)
		if editor != nil {
			editor.busy = false
			if err != nil {
				editor.errorText = err.Error()
			} else {
				editor.open = false
			}
		} else if err != nil && a.focusID == sessionID && a.child == nil {
			a.status = tr("目标操作失败 · ") + err.Error()
		}
	})
}

func (a *desktop) renderGoalEditor(c *ui.Context) {
	d := a.goalEdit
	if d == nil {
		return
	}
	ui.Modal(c, &d.open, func() {
		ui.Column(c).Width(460).Gap(10).Children(func() {
			title, method := tr("设置会话目标"), "create"
			if d.ref.ID != "" {
				title, method = tr("编辑会话目标"), "edit"
			}
			ui.Text(c, title).FontSize(19).Bold()
			ui.TextArea(c, &d.objective).Label(tr("目标说明")).Height(96).FillWidth().AutoFocus().Disabled(d.busy)
			small(c, tr("最大继续轮数"))
			ui.TextInput(c, &d.rounds).Label(tr("最大继续轮数")).Placeholder(tr("留空使用默认值")).FillWidth().Disabled(d.busy)
			if d.errorText != "" {
				ui.Text(c, d.errorText).Selectable().TextColor(c.Theme().Danger)
			}
			ui.Row(c).Gap(7).Justify(ui.End).Children(func() {
				if ui.Button(c, tr("取消")).Disabled(d.busy).Clicked() {
					d.open = false
				}
				if ui.PrimaryButton(c, tr("保存目标")).Disabled(d.busy || strings.TrimSpace(d.objective) == "").Clicked() {
					a.mutateGoal(d.sessionID, method, d.ref, d)
				}
			})
		})
	})
}
