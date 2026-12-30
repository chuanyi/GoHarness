package main

import (
	"slices"
	"strings"
	"unicode"
	"unicode/utf8"

	"github.com/egoist/mygo"
	"github.com/egoist/mygo/ui"
	"go-harness/tui/client"
)

var (
	addAttachmentIcon   = lineIcon("M12 5v14M5 12h14")
	permissionIcon      = lineIcon("M12 3l7 3v6c0 4-3 7-7 9-4-2-7-5-7-9V6z")
	composerChevron     = lineIcon("m6 9 6 6 6-6")
	permissionMenuIcons = map[string]*mygo.MenuIcon{
		"read-only":          composerMenuIcon(lineIcon("M2 12s3.5-6 10-6 10 6 10 6-3.5 6-10 6-10-6-10-6zm10-2a2 2 0 1 0 0 4 2 2 0 0 0 0-4z")),
		"workspace-write":    composerMenuIcon(permissionIcon),
		"danger-full-access": composerMenuIcon(lineIcon("m13 2-8 12h6l-1 8 9-12h-6z")),
		"plan":               composerMenuIcon(lineIcon("M6 4h12v16H6zM9 8h6m-6 4h6m-6 4h4")),
	}
)

func composerMenuIcon(icon *ui.SVG) *mygo.MenuIcon {
	menuIcon, _ := mygo.NewMenuIconSVG(icon, true)
	return menuIcon
}

func composerMenuButton(c *ui.Context, label string, icon *ui.SVG) ui.Element {
	button := ui.ButtonBase(c).Label(label).Tooltip(label).Height(32).MinWidth(56).Shrink(1).
		Padding(0, 8).Radius(8).TextColor(c.Theme().Text).AlignItems(ui.Center).Justify(ui.Center)
	if button.Hovered() {
		button.Background(c.Theme().SurfaceHover)
	}
	button.Children(func() {
		ui.Row(c).MinWidth(0).MaxWidthPercent(100).AlignItems(ui.Center).Gap(5).Children(func() {
			if icon != nil {
				ui.Icon(c, icon).Size(16, 16).Shrink(0).TextColor(c.Theme().TextMuted)
			}
			ui.Text(c, label).FontSize(13).SingleLine().MinWidth(0).Shrink(1).MaxWidth(138).Ellipsis("…")
			ui.Icon(c, composerChevron).Size(12, 12).Shrink(0).TextColor(c.Theme().TextMuted)
		})
	})
	return button
}

func composerMenuStyle(at, self ui.Anchor) ui.PopoverMenuButtonOptions {
	return ui.PopoverMenuButtonOptions{
		At: at, Self: self,
		Panel: func(panel ui.Element) {
			panel.Radius(12).Padding(5).NoShadow().Shadow(0, 4, 18, 0, ui.RGBA(0, 0, 0, 0.15))
		},
		Item: func(item ui.Element) {
			item.Radius(7).Padding(6, 10)
		},
	}
}

func modelName(model client.ModelInfo) string {
	if model.Name != "" {
		return model.Name
	}
	return model.ID
}

func (a *desktop) composerModels(c *ui.Context, conv *client.Conversation) {
	current := conv.ModelOverride
	if current.Model == "" {
		current = conv.Model
	}
	if current.Model == "" {
		current = a.store.DefaultModel
	}
	label := current.Label()
	if label == "" {
		label = tr("选择模型")
	}
	composerMenuButton(c, label, nil).PopoverMenuButton(func(menu *ui.Menu) {
		if menu.Item(tr("连接模型")).Chosen() {
			a.openConnection()
		}
		if conv.ModelOverride.Model != "" && menu.Item(tr("恢复使用共享默认")).Chosen() {
			a.selectSessionModel(conv.ID, "", "")
		}
		a.menuOpen = true
		for _, model := range a.models {
			checked := model.ID == current.Model && model.Provider == current.Provider
			title := model.Provider + "/" + model.ID
			if name := modelName(model); name != model.ID {
				title += " · " + name
			}
			if menu.Item(title).Checked(checked).Chosen() {
				a.selectSessionModel(conv.ID, model.Provider, model.ID)
			}
		}
	}, composerMenuStyle(ui.AnchorTopEnd, ui.AnchorBottomEnd))
}

func (a *desktop) permissions(c *ui.Context, conv *client.Conversation) {
	plan := conv.Plan.Active || conv.Plan.Pending
	label := tr("权限")
	if plan {
		label = tr("计划模式")
	} else {
		for _, opt := range conv.Permission.Options {
			if opt.Value == conv.Permission.CurrentValue {
				label = opt.Name
				break
			}
		}
	}
	composerMenuButton(c, label, permissionIcon).PopoverMenuButton(func(menu *ui.Menu) {
		a.menuOpen = true
		for _, opt := range conv.Permission.Options {
			item := menu.Item(opt.Name).Checked(!plan && opt.Value == conv.Permission.CurrentValue)
			if icon := permissionMenuIcons[opt.Value]; icon != nil {
				item.Icon(icon)
			}
			if item.Chosen() {
				a.store.Execute("/permission " + opt.Value)
			}
		}
		if len(conv.Permission.Options) != 0 {
			menu.Separator()
		}
		if plan {
			if menu.Item(tr("退出计划模式")).Icon(permissionMenuIcons["plan"]).Chosen() {
				a.store.Execute("/plan off")
			}
		} else if menu.Item(tr("进入计划模式")).Icon(permissionMenuIcons["plan"]).Chosen() {
			a.store.Execute("/plan")
		}
	}, composerMenuStyle(ui.AnchorTopStart, ui.AnchorBottomStart))
}

type slashCandidate struct {
	name, description, hint string
	skill                   bool
}

type composerSkillCatalog struct {
	Skills []struct {
		Name          string
		Description   string
		UserInvocable bool
	}
}

type slashMenu struct {
	skills                  []slashCandidate
	rows                    []slashCandidate
	request                 *composerSkillCatalog
	loaded                  bool
	open, reveal            bool
	query, dismissed, skill string
	insert                  *slashCandidate
	selected, end           int
}

func slashWord(text string) string {
	if !strings.HasPrefix(text, "/") {
		return ""
	}
	if i := strings.IndexAny(text, " \t\r\n"); i >= 0 {
		return text[1:i]
	}
	return text[1:]
}

func slashPrefix(text string, caret int) (string, bool) {
	// TextSelection counts runes, including localized search terms.
	if !strings.HasPrefix(text, "/") || caret != utf8.RuneCountInString(text) {
		return "", false
	}
	for _, ch := range text[1:] {
		if !unicode.IsLetter(ch) && !unicode.IsDigit(ch) && ch != '-' && ch != '_' {
			return "", false
		}
	}
	return text[1:], true
}

func (a *desktop) isComposerCommand(text string) bool {
	name := slashWord(text)
	return name != "" && name != a.slash.skill && slices.ContainsFunc(a.store.Commands, func(cmd client.CommandInfo) bool {
		return strings.TrimPrefix(cmd.Name, "/") == name
	})
}

func (a *desktop) loadComposerSkills(id string) {
	m := &a.slash
	if m.request != nil || m.loaded || a.win == nil || !a.hasCapability("skills.list") {
		return
	}
	result := &composerSkillCatalog{}
	m.request = result
	a.call("skills.list", map[string]string{"sessionId": id}, result, func(err error) {
		if a.focusID != id || a.child != nil || m.request != result {
			return
		}
		m.request, m.loaded = nil, true
		if err != nil {
			return
		}
		m.skills = m.skills[:0]
		for _, skill := range result.Skills {
			if skill.UserInvocable {
				m.skills = append(m.skills, slashCandidate{name: skill.Name, description: skill.Description, skill: true})
			}
		}
	})
}

func (a *desktop) configureSlash(c *ui.Context, input ui.Element, id string) {
	m := &a.slash
	if m.insert != nil {
		row := *m.insert
		m.insert = nil
		m.skill = ""
		if row.skill {
			m.skill = row.name
		}
		input.ReplaceText(0, m.end, "/"+row.name+" ").Focus()
		return
	}
	if m.skill != "" && slashWord(strings.TrimSpace(a.input)) != m.skill {
		m.skill = ""
	}
	start, end := input.TextSelection()
	query, ok := slashPrefix(a.input, end)
	if !ok {
		m.loaded = false
	}
	if a.input != m.dismissed {
		m.dismissed = ""
	}
	wasOpen := m.open
	m.open = ok && start == end && input.Focused() && !a.modalOpen() && a.input != m.dismissed
	if !m.open {
		return
	}
	a.loadComposerSkills(id)
	if !wasOpen || m.query != query {
		m.query, m.selected, m.reveal = query, 0, true
	}
	m.end = end
	// Preserve catalog order within each rank, including command/skill ties.
	var ranks [4][]slashCandidate
	term := strings.ToLower(query)
	add := func(row slashCandidate) {
		name := strings.ToLower(row.name)
		switch {
		case name == term:
			ranks[0] = append(ranks[0], row)
		case strings.HasPrefix(name, term):
			ranks[1] = append(ranks[1], row)
		case strings.Contains(name, term):
			ranks[2] = append(ranks[2], row)
		case strings.Contains(strings.ToLower(row.description+" "+row.hint), term):
			ranks[3] = append(ranks[3], row)
		}
	}
	for _, cmd := range a.store.Commands {
		row := slashCandidate{name: strings.TrimPrefix(cmd.Name, "/"), description: cmd.Description}
		if cmd.Input != nil {
			row.hint = cmd.Input.Hint
		}
		add(row)
	}
	for _, skill := range m.skills {
		add(skill)
	}
	m.rows = m.rows[:0]
	for _, rank := range ranks {
		m.rows = append(m.rows, rank...)
	}
	m.selected = min(m.selected, max(0, len(m.rows)-1))
	width, _ := c.Size()
	bounds := input.Bounds()
	width = min(380, width-24)
	if bounds.W > 0 {
		width = min(width, bounds.W)
	}
	// Match the reference picker inset when Windows positions candidates above the caret.
	gap := float32(5)
	if input.Composing() {
		gap = 60
	}
	height := max(36, min(246, bounds.Y-gap-20))
	panel := ui.PopoverBase(c, input, &m.open, func(panel ui.Element) {
		panel.AttachTo(input, ui.AnchorTopStart, ui.AnchorBottomStart).Margin(0, 0, gap, 0).
			Width(width).Padding(5).Radius(12).Background(c.Theme().Background).
			Border(1, c.Theme().Border).Shadow(0, 4, 18, 0, ui.RGBA(0, 0, 0, 0.17))
		if len(m.rows) == 0 {
			label := tr("没有匹配的命令或技能")
			if m.request != nil {
				label = tr("正在加载技能…")
			}
			ui.Text(c, label).FontSize(13).Padding(7, 9).TextColor(c.Theme().TextMuted)
			return
		}
		ui.Scroll(c).FillWidth().MaxHeight(height).Children(func() {
			ui.Column(c).FillWidth().Children(func() {
				for i, row := range m.rows {
					a.slashRow(c.Key(i), i, row)
				}
			})
		})
	})
	m.reveal = false
	if panel.Dismissed() {
		m.dismissed = a.input
	}
}

func (a *desktop) slashRow(c *ui.Context, i int, row slashCandidate) {
	m := &a.slash
	kind := tr("命令")
	if row.skill {
		kind = tr("技能")
	}
	b := ui.ButtonBase(c).Label("/"+row.name+" "+kind).FillWidth().Radius(7).
		MinHeight(36).Padding(5, 8).KeepFocus()
	if row.hint != "" || row.description != "" {
		b.Tooltip(strings.TrimSpace("/" + row.name + " " + row.hint + "\n" + row.description))
	}
	switch {
	case i == m.selected:
		b.Background(workbenchColors(c).selected)
		if m.reveal {
			b.ScrollIntoView()
		}
	case b.Hovered():
		b.Background(c.Theme().SurfaceHover)
	}
	b.Children(func() {
		ui.Column(c).FillWidth().Gap(2).Children(func() {
			ui.Row(c).FillWidth().AlignItems(ui.Center).Gap(6).Children(func() {
				title := ui.Text(c, "/"+row.name).FontSize(13).FontWeight(600).SingleLine()
				if row.hint != "" {
					title.Shrink(0).MaxWidth(150)
					ui.Text(c, row.hint).FontSize(12).TextColor(c.Theme().TextMuted).SingleLine().Shrink(1).MinWidth(0)
				}
				ui.Spacer(c)
				ui.Text(c, kind).FontSize(11).Shrink(0).TextColor(c.Theme().TextMuted)
			})
			if row.description != "" {
				ui.Text(c, row.description).FontSize(12).TextColor(c.Theme().TextMuted).SingleLine()
			}
		})
	})
	if b.Clicked() {
		m.insert, m.open = &row, false
	}
}

func (a *desktop) slashKey(id string, k ui.TextKey) bool {
	m := &a.slash
	if a.focusID != id {
		return false
	}
	if m.insert != nil && k.Key == ui.KeyEnter {
		// The picker hasn't applied its replacement to the editor yet.
		return true
	}
	if !m.open {
		return false
	}
	n := len(m.rows)
	switch {
	case k.Key == ui.KeyEnter && k.Mods == ui.Ctrl:
		return true
	case k.Mods != 0:
		return false
	case k.Key == ui.KeyEscape:
		m.dismissed, m.open = a.input, false
	case k.Key == ui.KeyUp || k.Key == ui.KeyDown:
		if n == 0 {
			return false
		}
		if k.Key == ui.KeyUp {
			m.selected = (m.selected - 1 + n) % n
		} else {
			m.selected = (m.selected + 1) % n
		}
		m.reveal = true
	case k.Key == ui.KeyTab || k.Key == ui.KeyEnter:
		if n == 0 || k.Text() != a.input {
			return k.Key == ui.KeyEnter
		}
		row := m.rows[m.selected]
		m.insert, m.open = &row, false
	default:
		return false
	}
	return true
}
