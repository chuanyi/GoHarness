package main

import (
	"errors"
	"fmt"
	"os"
	"slices"
	"strings"

	"github.com/egoist/mygo"
	"github.com/egoist/mygo/ui"
	"go-harness/tui/client"
)

type projectPreference struct {
	Pinned    bool `json:"pinned,omitempty"`
	Collapsed bool `json:"collapsed,omitempty"`
	Hidden    bool `json:"hidden,omitempty"`
}

type projectAction int

const (
	editProject projectAction = iota
	removeProject
	archiveProject
	projectDirectoryError
)

type projectDialog struct {
	open       bool
	busy       bool
	action     projectAction
	project    workspace
	name       string
	note       string
	sessionIDs []string
}

func (a *desktop) saveProjectPreference(path string, pref projectPreference) {
	key := pathKey(path)
	if a.projectPrefs[key].Hidden != pref.Hidden {
		a.projectHints = nil
	}
	if pref == (projectPreference{}) {
		delete(a.projectPrefs, key)
	} else {
		a.projectPrefs[key] = pref
	}
}

func (a *desktop) upsertProject(w workspace) {
	a.projectHints = nil
	i := slices.IndexFunc(a.projects.Items, func(candidate workspace) bool { return samePath(candidate.Path, w.Path) })
	if i >= 0 {
		a.projects.Items[i] = w
	} else {
		a.projects.Items = append(a.projects.Items, w)
	}
}

func (a *desktop) projectTitle(path string) string {
	for _, w := range a.projects.Items {
		if samePath(w.Path, path) && w.Title != "" {
			return w.Title
		}
	}
	return labelPath(path)
}

func (a *desktop) newChatPath() string {
	if a.projectPrefs[pathKey(a.focusPath)].Hidden {
		return ""
	}
	return a.focusPath
}

// Only the welcome page has an independent project selection. While reading,
// the session's cwd remains authoritative, even when another group is folded.
func (a *desktop) selectProject(path string) {
	if a.focusID == "" && !a.creating && path != "" && !a.projectPrefs[pathKey(path)].Hidden {
		a.focusPath = path
		a.projectHints = nil
		a.writeWorkbench()
	}
}

func (a *desktop) projectMenu(m *ui.Menu, group *projectGroup) {
	a.menuOpen = true
	w := group.project
	pref := a.projectPrefs[pathKey(w.Path)]
	pin := tr("置顶")
	if pref.Pinned {
		pin = tr("取消置顶")
	}
	if m.Item(pin).Chosen() {
		pref.Pinned = !pref.Pinned
		a.saveProjectPreference(w.Path, pref)
		a.writeWorkbench()
	}
	if m.Item(tr("编辑项目")).Chosen() {
		a.showProjectDialog(editProject, w, nil)
	}
	m.Separator()
	if m.Item(tr("在资源管理器打开")).Chosen() {
		a.openProjectDirectory(w.Path)
	}
	ids := make([]string, 0, len(group.sessions))
	for _, s := range group.sessions {
		if !slices.Contains(a.projects.Archived, s.SessionID) {
			ids = append(ids, s.SessionID)
		}
	}
	if m.Item(tr("归档聊天")).Disabled(len(ids) == 0).Chosen() {
		a.showProjectDialog(archiveProject, w, ids)
	}
	if m.Item(tr("移除项目")).Danger().Chosen() {
		a.showProjectDialog(removeProject, w, nil)
	}
}

func (a *desktop) openProjectDirectory(path string) {
	go func() {
		info, err := os.Stat(path)
		if err == nil && !info.IsDir() {
			err = fmt.Errorf(tr("路径已不是文件夹：%s"), path)
		}
		a.win.Update(func() {
			if a.closed {
				return
			}
			if err == nil {
				err = mygo.Shell.OpenPath(path)
			}
			if err != nil {
				a.projectDialog = &projectDialog{open: true, action: projectDirectoryError,
					note: err.Error()}
			}
		})
	}()
}

func (a *desktop) showProjectDialog(action projectAction, w workspace, ids []string) {
	a.projectDialog = &projectDialog{open: true, action: action, project: w,
		name: a.projectTitle(w.Path), sessionIDs: ids}
}

func (a *desktop) renderProjectDialog(c *ui.Context) {
	d := a.projectDialog
	if d == nil {
		return
	}
	ui.Modal(c, &d.open, func() {
		ui.Column(c).Width(435).MaxWidth(435).Gap(13).Children(func() {
			if d.action == projectDirectoryError {
				ui.Text(c, tr("无法打开项目目录")).FontSize(19).Bold()
				ui.Text(c, d.note).Selectable()
				if ui.Button(c, tr("关闭")).Clicked() {
					d.open = false
				}
				return
			}
			switch d.action {
			case editProject:
				a.renderProjectEdit(c, d)
			case removeProject:
				a.renderProjectConfirmation(c, d, tr("移除项目"), tr("从侧栏移除「")+a.projectLabel(d.project.Path)+tr("」。重新打开文件夹可找回会话。"), tr("确认移除"), a.removeProject)
			case archiveProject:
				a.renderProjectConfirmation(c, d, tr("归档聊天"),
					fmt.Sprintf(tr("归档「%s」中的 %d 条聊天。运行中或仍有待处理任务的会话会保留。"), a.projectLabel(d.project.Path), len(d.sessionIDs)),
					tr("确认归档"), a.archiveProjectChats)
			}
		})
	})
}

func (a *desktop) renderProjectEdit(c *ui.Context, d *projectDialog) {
	ui.Text(c, tr("编辑项目")).FontSize(20).FontWeight(650)
	input := ui.TextInput(c, &d.name).Label(tr("项目名称")).Placeholder(tr("项目名称")).FillWidth().AutoFocus().Disabled(d.busy)
	small(c, tr("源文件夹"))
	ui.Row(c).Gap(8).Padding(10).AlignItems(ui.Center).Radius(8).Background(c.Theme().Surface).Children(func() {
		sidebarIcon(c, folderIcon)
		ui.Text(c, d.project.Path).Selectable().Grow(1).MinWidth(0)
	})
	if d.note != "" {
		ui.Text(c, d.note).TextColor(c.Theme().Danger)
	}
	ui.Row(c).Gap(7).AlignItems(ui.Center).Children(func() {
		if ghost(c, tr("移除本地项目")).TextColor(c.Theme().Danger).Disabled(d.busy).Clicked() {
			a.showProjectDialog(removeProject, d.project, nil)
		}
		ui.Spacer(c)
		if ui.Button(c, tr("取消")).Disabled(d.busy).Clicked() {
			d.open = false
		}
		canSave := !d.busy && strings.TrimSpace(d.name) != ""
		if pressed := ui.PrimaryButton(c, tr("保存项目")).Disabled(!canSave).Clicked(); canSave && (pressed || input.Submitted()) {
			a.renameProject(d)
		}
	})
}

func (a *desktop) renderProjectConfirmation(c *ui.Context, d *projectDialog, heading, description, action string, run func(*projectDialog)) {
	ui.Text(c, heading).FontSize(20).FontWeight(650)
	ui.Text(c, description)
	if d.note != "" {
		ui.Text(c, d.note).TextColor(c.Theme().Danger)
	}
	ui.Row(c).Gap(8).Justify(ui.End).Children(func() {
		if ui.Button(c, tr("取消")).Disabled(d.busy).Clicked() {
			d.open = false
		}
		if ui.PrimaryButton(c, action).Disabled(d.busy).Clicked() {
			run(d)
		}
	})
}

func (a *desktop) renameProject(d *projectDialog) {
	d.busy, d.note = true, ""
	name := strings.TrimSpace(d.name)
	rename := func(w workspace) {
		var res struct {
			Workspace workspace `json:"workspace"`
		}
		a.call("workspace.rename", map[string]string{"workspaceId": w.ID, "title": name}, &res, func(err error) {
			d.busy = false
			if err != nil {
				d.note = err.Error()
				return
			}
			a.upsertProject(res.Workspace)
			d.open = false
		})
	}
	if d.project.ID != "" {
		rename(d.project)
		return
	}
	var res struct {
		Workspace workspace `json:"workspace"`
	}
	a.call("workspace.create", map[string]string{"path": d.project.Path}, &res, func(err error) {
		if err != nil {
			d.busy, d.note = false, err.Error()
			return
		}
		a.upsertProject(res.Workspace)
		d.project = res.Workspace
		rename(res.Workspace)
	})
}

func (a *desktop) removeProject(d *projectDialog) {
	finish := func(err error) {
		d.busy = false
		if err != nil {
			d.note = err.Error()
			return
		}
		w := d.project
		a.projects.Items = slices.DeleteFunc(a.projects.Items, func(candidate workspace) bool { return samePath(candidate.Path, w.Path) })
		a.saveProjectPreference(w.Path, projectPreference{Hidden: true})
		delete(a.projectLimits, pathKey(w.Path))
		for id, pos := range a.positions {
			if samePath(pos.path, w.Path) {
				a.forgetComposer(id)
			}
		}
		if samePath(a.focusPath, w.Path) {
			// Do not silently redirect new chats to an unrelated project.
			a.showProjectWelcome("")
		} else {
			a.writeWorkbench()
		}
		d.open = false
	}
	if d.project.ID == "" {
		finish(nil)
		return
	}
	d.busy, d.note = true, ""
	a.call("workspace.delete", map[string]string{"workspaceId": d.project.ID}, nil, finish)
}

func (a *desktop) archiveProjectChats(d *projectDialog) {
	d.busy, d.note = true, ""
	t := a.store.Transport()
	ids := slices.Clone(d.sessionIDs)
	go func() {
		var archived []string
		var failed []string
		var firstErr error
		active := 0
		for _, id := range ids {
			var res struct {
				Archived []string `json:"archivedSessionIds"`
			}
			if err := t.Call("workspace.archiveSession", map[string]string{"sessionId": id}, &res); err != nil {
				var remote *client.RemoteError
				if errors.As(err, &remote) && remote.Code == "workspace/session-active" {
					active++
				} else if firstErr == nil {
					firstErr = err
				}
				failed = append(failed, id)
				continue
			}
			archived = res.Archived
		}
		a.win.Update(func() {
			if a.closed {
				return
			}
			if archived != nil {
				a.projects.Archived = archived
				for _, id := range archived {
					a.forgetComposer(id)
				}
				if slices.Contains(archived, a.focusID) {
					a.store.Detach()
					a.changeFocus(a.focusPath)
				}
			}
			d.busy, d.sessionIDs = false, failed
			if len(failed) == 0 {
				d.open = false
				return
			}
			d.note = fmt.Sprintf(tr("已归档 %d 条，保留 %d 条。其中 %d 条仍在运行或有待处理工作。"), len(ids)-len(failed), len(failed), active)
			if firstErr != nil {
				d.note += " " + firstErr.Error()
			}
		})
	}()
}
