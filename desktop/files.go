package main

import (
	"bytes"
	"crypto/sha256"
	"encoding/base64"
	"errors"
	"fmt"
	"image"
	"io"
	"net/url"
	"os"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"unicode"
	"unicode/utf8"

	"github.com/egoist/mygo"
	"github.com/egoist/mygo/ui"
	"github.com/egoist/mygo/ui/editor"
	"github.com/egoist/mygo/ui/markdown"
	workspacefiles "go-harness/host/typert/controllers/workspace-files-controller"
	"go-harness/tui/client"
)

type referenceMenu struct {
	query, dismissed, insert string
	start, end, selected     int
	open, composing, reveal  bool
	rows                     []client.FileCandidate
}

func referenceAt(text string, caret int) (int, string, bool) {
	runes := []rune(text)
	caret = min(max(caret, 0), len(runes))
	for i := caret - 1; i >= 0; i-- {
		if unicode.IsSpace(runes[i]) || runes[i] == '"' {
			break
		}
		if runes[i] == '@' && (i == 0 || unicode.IsSpace(runes[i-1])) {
			return i, string(runes[i+1 : caret]), true
		}
	}
	return 0, "", false
}

func (a *desktop) configureReferences(c *ui.Context, input ui.Element, id string) {
	m := &a.references
	m.composing = input.Composing()
	if m.insert != "" {
		replacement := m.insert
		m.insert = ""
		start, end := input.TextSelection()
		token, q, ok := referenceAt(a.input, end)
		if !m.composing && input.Focused() && id == a.focusID && !a.modalOpen() &&
			ok && start == end && token == m.start && end == m.end && q == m.query {
			input.ReplaceText(m.start, m.end, replacement)
		}
		return
	}
	if m.dismissed != a.input {
		m.dismissed = ""
	}
	if !input.Focused() || a.modalOpen() || a.slash.open || id != a.focusID {
		m.open = false
		return
	}
	// The editor's selection can refer to a temporary IME replacement.
	// Keep showing the last committed query until commit or cancellation.
	if !m.composing {
		start, end := input.TextSelection()
		token, q, ok := referenceAt(a.input, end)
		if start != end || !ok || a.input == m.dismissed || !a.store.Transport().Has("fileReferences.list") {
			m.open = false
			return
		}
		if m.query != q || m.start != token {
			m.query, m.selected, m.reveal = q, 0, true
		}
		m.start, m.end, m.open = token, end, true
	}
	if !m.open {
		return
	}
	rows, ready := a.store.Files(m.query)
	m.rows = rows
	m.selected = min(m.selected, max(0, len(m.rows)-1))
	width, _ := c.Size()
	bounds := input.Bounds()
	// Near the desktop edge the IME may put its candidate strip ABOVE
	// the caret. Reserve a line for it without moving the editor.
	gap := float32(5)
	if m.composing {
		gap = 60
	}
	const rowHeight = 32
	available := bounds.Y - gap - 20 // panel padding, border and window inset
	height := max(1, min(6, int(available)/rowHeight)) * rowHeight
	width = min(380, width-24)
	if bounds.W > 0 {
		width = min(width, bounds.W)
	}
	panel := ui.PopoverBase(c.Key("references"), input, &m.open, func(panel ui.Element) {
		panel.AttachTo(input, ui.AnchorTopStart, ui.AnchorBottomStart).Margin(0, 0, gap, 0).
			Width(width).Padding(5).Radius(12).Background(c.Theme().Background).
			Border(1, c.Theme().Border).Shadow(0, 4, 18, 0, ui.RGBA(0, 0, 0, 0.17))
		if len(m.rows) == 0 {
			label := tr("没有匹配的项目文件")
			if !ready {
				label = tr("正在查找项目文件…")
			}
			ui.Text(c, label).FontSize(13).Padding(7, 9).TextColor(c.Theme().TextMuted)
			return
		}
		ui.Scroll(c).FillWidth().MaxHeight(float32(height)).Children(func() {
			ui.Column(c).FillWidth().Children(func() {
				for i, row := range m.rows {
					label := row.Path
					if row.Kind == "directory" {
						label = strings.TrimSuffix(label, "/") + "/"
					}
					button := ui.ButtonBase(c.Key(label)).Label(label).Tooltip(label).FillWidth().Height(rowHeight).Radius(7).Padding(5, 8).KeepFocus()
					switch {
					case i == m.selected:
						button.Background(workbenchColors(c).selected)
						if m.reveal {
							button.ScrollIntoView()
						}
					case button.Hovered():
						button.Background(c.Theme().SurfaceHover)
					}
					button.Children(func() { ui.Text(c, label).FontSize(13).FillWidth().MaxLines(1).Ellipsis("…") })
					if button.Clicked() && !m.composing {
						a.insertReference(id, row)
					}
				}
			})
		})
	})
	m.reveal = !ready
	if panel.Dismissed() && !m.composing {
		m.dismissed = a.input
	}
}

func (a *desktop) insertReference(id string, row client.FileCandidate) {
	if a.focusID != id {
		return
	}
	p := filepath.ToSlash(row.Path)
	if row.Kind == "directory" && !strings.HasSuffix(p, "/") {
		p += "/"
	}
	if strings.IndexFunc(p, unicode.IsSpace) >= 0 {
		p = strconv.Quote(p)
	}
	a.references.insert = "@" + p + " "
	a.references.open = false
	a.win.Invalidate()
}

func (a *desktop) referenceKey(id string, e ui.TextKey) bool {
	m := &a.references
	if e.Mods != 0 || !m.open || a.focusID != id {
		return false
	}
	n := len(m.rows)
	switch e.Key {
	case ui.KeyEscape:
		m.dismissed, m.open = a.input, false
	case ui.KeyUp, ui.KeyDown:
		if n == 0 {
			return false
		}
		delta := 1
		if e.Key == ui.KeyUp {
			delta = -1
		}
		m.selected = (m.selected + delta + n) % n
		m.reveal = true
	case ui.KeyEnter, ui.KeyTab:
		if n == 0 {
			return e.Key == ui.KeyEnter
		}
		if e.Text() != a.input {
			return e.Key == ui.KeyEnter
		}
		a.insertReference(id, m.rows[m.selected])
	default:
		return false
	}
	a.win.Invalidate()
	return true
}

var fileReference = regexp.MustCompile(`(?:^|[[:space:]])@("(?:[^"\\]|\\.)+"|[^[:space:]@"]+)`)

func referencedPaths(text string) []string {
	var paths []string
	seen := map[string]bool{}
	for _, match := range fileReference.FindAllStringSubmatch(text, 8) {
		p := match[1]
		if strings.HasPrefix(p, "\"") {
			p, _ = strconv.Unquote(p)
		}
		if p != "" && !seen[p] {
			seen[p] = true
			paths = append(paths, p)
		}
	}
	return paths
}

type filePreview struct {
	path            string
	title           string
	status          string
	body            string
	directory       bool
	entries         []workspacefiles.WorkspaceDirEntry
	scroll          ui.ListState
	image           *ui.Bitmap
	parent          *filePreview
	code            *editor.State
	markdown        *markdown.Options
	offset          int
	next            int
	eof             bool
	loadRev         uint64
	version, notice string
	digest          [32]byte
	loading         bool
	checkedSeq      int64
	checkedFailure  int
	target          int
	loadedOffset    int
	position        ui.ScrollState
	back            inspectorTab
	closeOnBack     bool
	previous        *filePreview
}

func (a *desktop) showFile(id, path string, directory bool) {
	a.showFileAt(id, path, directory, 1)
}

func (a *desktop) showFileAt(id, path string, directory bool, line int) {
	if a.focusID != id {
		return
	}
	path = filepath.Clean(path)
	if filepath.IsAbs(path) {
		if rel, err := filepath.Rel(a.focusPath, path); err == nil && filepath.IsLocal(rel) {
			path = rel
		}
	}
	a.showInspector(inspectorFiles)
	p := &filePreview{path: path, title: filepath.Base(path), directory: directory, offset: max(1, line)}
	if current := a.preview; current != nil && current.directory && len(current.entries) > 0 &&
		samePath(current.path, filepath.Dir(path)) && !samePath(current.path, path) {
		p.parent = current
	}
	if path == "." {
		p.title = tr("项目文件")
	}
	if !directory && line > 1 && line <= 160 && editor.LanguageForText(path, "") != nil && !isMarkdownFile(path) {
		p.offset, p.target = 1, line
	}
	a.preview = p
	a.loadFile(id, p)
}

func (a *desktop) returnToDirectory(p *filePreview) {
	if p.parent != nil {
		a.preview = p.parent
		a.refreshFileDirectory()
		return
	}
	a.showFile(a.focusID, filepath.Dir(p.path), true)
}

func (a *desktop) refreshFileDirectory() {
	if p := a.preview; p != nil && p.directory && a.focusID != "" {
		a.loadFile(a.focusID, p)
	}
}

// previewLink resolves a Markdown URL using the current document's directory.
// Preview files still go through workspaceFiles' session-scoped RPCs.
func previewLink(base, dest string) (path, anchor string, directory bool) {
	if strings.HasPrefix(dest, "//") || strings.HasPrefix(dest, "\\\\") {
		return "", "", false
	}
	var u *url.URL
	var err error
	if filepath.IsAbs(dest) && filepath.VolumeName(dest) != "" {
		u, err = url.Parse("/" + filepath.ToSlash(dest))
	} else {
		u, err = url.Parse(dest)
	}
	if err != nil || u.Opaque != "" || (u.Scheme != "" && !strings.EqualFold(u.Scheme, "file")) ||
		(u.Host != "" && (!strings.EqualFold(u.Scheme, "file") || !strings.EqualFold(u.Host, "localhost"))) {
		return "", "", false
	}
	path = u.Path
	if path == "" {
		return "", u.Fragment, false
	}
	if strings.HasPrefix(path, "/") && filepath.VolumeName(path[1:]) != "" {
		path = path[1:]
	}
	if strings.ContainsRune(path, 0) || strings.HasPrefix(path, "//") || strings.HasPrefix(path, "\\\\") {
		return "", "", false
	}
	directory = strings.HasSuffix(path, "/")
	path = filepath.FromSlash(path)
	if !filepath.IsAbs(path) {
		path = filepath.Join(filepath.Dir(base), path)
	}
	return path, u.Fragment, directory
}

func (a *desktop) openPreviewLink(c *ui.Context, base, dest string) {
	if ui.SafeToOpen(dest) {
		c.OpenURL(dest)
		return
	}
	path, anchor, directory := previewLink(base, dest)
	if path != "" {
		a.showFile(a.focusID, path, directory)
	}
	if p := a.preview; p != nil && p.markdown != nil && anchor != "" &&
		(path != "" || strings.HasPrefix(dest, "#")) {
		p.markdown.Anchor = anchor
		p.markdown.AnchorVersion++
	}
}

func isMarkdownFile(path string) bool {
	switch strings.ToLower(filepath.Ext(path)) {
	case ".md", ".markdown", ".mdown", ".mkd":
		return true
	}
	return false
}

func readPreviewBytes(t client.Transport, req map[string]any) ([]byte, error) {
	var data struct{ Data string }
	if err := t.Call("workspaceFiles.readAll", req, &data); err != nil {
		return nil, err
	}
	return base64.StdEncoding.DecodeString(data.Data)
}

func loadPreviewImage(t client.Transport, req map[string]any, digest *[32]byte) (*ui.Bitmap, error) {
	var stat workspacefiles.WorkspaceFileStat
	if err := t.Call("workspaceFiles.stat", req, &stat); err != nil {
		return nil, err
	}
	if stat.Bytes == nil || *stat.Bytes > 8<<20 {
		return nil, errors.New(tr("图片较大，请通过系统应用打开"))
	}
	raw, err := readPreviewBytes(t, req)
	if err != nil {
		return nil, err
	}
	if ok, _, err := imageConfig(raw); !ok || err != nil {
		return nil, errors.New(tr("图片尺寸过大或格式无法预览"))
	}
	if digest != nil {
		*digest = sha256.Sum256(raw)
	}
	return ui.DecodeBitmap(raw)
}

func (a *desktop) loadFile(id string, p *filePreview) {
	a.readFile(id, p, false)
}

func (a *desktop) readFile(id string, p *filePreview, check bool) {
	if p.loadedOffset == 0 || p.status != "" || p.loadedOffset != p.offset {
		check = false
	}
	if !check {
		p.loading = true
		p.status = tr("正在读取…")
		p.notice = ""
	}

	p.loadRev++
	rev := p.loadRev
	t := a.store.Transport()
	path, offset, directory := p.path, p.offset, p.directory
	md := !directory && isMarkdownFile(path)
	if md && p.markdown == nil {
		p.markdown = &markdown.Options{WrapCode: true, LoadImage: func(dest string) (ui.ImageSource, error) {
			imagePath, _, _ := previewLink(path, dest)
			if imagePath == "" {
				return nil, errors.New(tr("图片需要位于工作区内"))
			}
			return loadPreviewImage(t, map[string]any{"workspaceFileScopeId": id, "path": imagePath}, nil)
		}}
	}
	go func() {
		req := map[string]any{"workspaceFileScopeId": id, "path": path}
		var listing workspacefiles.WorkspaceDirectoryListing
		var page workspacefiles.WorkspaceFileText
		var img *ui.Bitmap
		var digest [32]byte
		var err error
		switch {
		case directory:
			err = t.Call("workspaceFiles.list", req, &listing)
		case imageMedia(path) != "":
			img, err = loadPreviewImage(t, req, &digest)
		default:
			req["range"] = map[string]int{"offset": offset, "limit": 160}
			err = t.Call("workspaceFiles.read", req, &page)
			// Read short Markdown documents whole, including single-line files
			// without a final newline that the line endpoint reports as empty.
			if err == nil && page.Bytes != nil && *page.Bytes > 0 && *page.Bytes <= 512<<10 &&
				(page.Text == "" || offset == 1 && md && !page.Eof) {
				delete(req, "range")
				if data, readErr := readPreviewBytes(t, req); readErr == nil && utf8.Valid(data) && !bytes.ContainsRune(data, 0) {
					for i := 1; i < offset && len(data) > 0; i++ {
						_, data, _ = bytes.Cut(data, []byte("\n"))
					}
					page.Text, page.Eof = string(data), true
				}
			}
		}
		var code *editor.State
		if !check && err == nil && !directory && !md && img == nil {
			if lang := editor.LanguageForText(path, page.Text); lang != nil {
				buffer := editor.NewBuffer(page.Text)
				buffer.SetLanguage(lang)
				code = &editor.State{Buffer: buffer, ReadOnly: true, NoScrollPastEnd: true}
			}
		}
		a.win.Update(func() {
			// A switched-out session still owns its preview. Only its newest request may publish.
			if a.closed || p.loadRev != rev {
				return
			}
			p.loading = false
			if img != nil && a.focusID != id {
				p.image = nil
				p.loadedOffset = 0
				return
			}
			p.status, p.notice = "", ""
			if err != nil {
				p.status = tr("无法读取，请检查文件是否已删除、改名或无权访问。") + err.Error()
				p.image = nil
				return
			}
			if check {
				if p.changed(page, digest) {
					p.notice = tr("磁盘已变化 · 下方为旧预览")
				} else if offset > 1 && page.Text == "" {
					p.notice = tr("该行已不存在，请回首页")
				}
				return
			}
			if code != nil && offset > 1 {
				code.LineNumbers = editor.LineNumbersOff
			}
			if p.target > 0 && code != nil && offset == 1 {
				if p.target <= page.Lines {
					code.ScrollTo(p.target - 1)
				} else {
					p.notice = tr("目标行已不存在")
				}
				p.target = 0
			} else if p.loadedOffset == offset {
				if code != nil && p.code != nil {
					code.SetScrollY(p.code.ScrollY())
				}
			} else {
				p.position = ui.ScrollState{}
			}
			p.loadedOffset, p.version, p.digest = offset, page.Version, digest
			if offset > 1 && page.Text == "" {
				p.notice = tr("该行已不存在，请回首页")
			}

			p.body, p.entries, p.image, p.eof = page.Text, listing.Entries, img, page.Eof
			p.code = code
			p.next = page.Offset + page.Lines
			if listing.Truncated {
				p.status = tr("目录结果已截断")
			}
		})
	}()
}

// File versions can collide on filesystems with coarse timestamps.
// Compare the displayed window too, even for an equal byte count.
func (p *filePreview) changed(page workspacefiles.WorkspaceFileText, digest [32]byte) bool {
	return p.version != page.Version || p.body != page.Text || p.digest != digest || p.eof != page.Eof
}

func (a *desktop) filePanel(c *ui.Context, p *filePreview) {
	ui.Column(c).Grow(1).MinHeight(0).FillWidth().Padding(10).Gap(8).Children(func() {
		ui.Row(c).AlignItems(ui.Center).Gap(5).Children(func() {
			if p.directory {
				ui.Icon(c, folderIcon).Size(15, 15).Shrink(0).TextColor(c.Theme().TextMuted)
				title := p.path
				if title == "." {
					title = a.projectTitle(a.focusPath)
				}
				ui.Text(c, title).Label(p.title).Grow(1).MinWidth(0).MaxLines(1).Ellipsis("…").Tooltip(p.path).FontWeight(650)
				if p.path != "." && ghost(c, tr("上一级")).Clicked() {
					a.returnToDirectory(p)
				}
				return
			}
			if p.previous != nil {
				if ghost(c, tr("‹ 返回文件")).Clicked() {
					a.preview = p.previous
				}
			} else if p.back != "" || p.closeOnBack {
				label := tr("‹ 返回")
				if p.back == inspectorChanges {
					label = tr("‹ 返回变更")
				}
				if ghost(c, label).Clicked() {
					if p.closeOnBack {
						a.closeInspector()
					} else {
						a.showInspector(p.back)
					}
				}
			} else if ghost(c, tr("‹ 返回目录")).Label(tr("返回目录")).Clicked() {
				a.returnToDirectory(p)
			}
			if (p.previous != nil || p.back != "" || p.closeOnBack) && ghost(c, tr("目录")).Clicked() {
				a.returnToDirectory(p)
			}
			ui.Spacer(c)
			if ghost(c, tr("刷新")).Clicked() {
				a.loadFile(a.focusID, p)
			}
			if ghost(c, tr("打开")).Disabled(p.status != "").Label(tr("打开文件")).Clicked() {
				a.fileAction(a.focusID, p.path, "open")
			}
		})
		if !p.directory {
			if p.notice != "" {
				small(c, p.notice)
			}
			ui.Text(c, tr("磁盘文件 · ")+p.title).FillWidth().MaxLines(2).Ellipsis("…").Tooltip(p.path).FontWeight(650)
		}
		if p.status != "" {
			small(c, p.status)
		}
		if p.directory {
			ui.List(c, &p.scroll, len(p.entries), func(i int) {
				row := p.entries[i]
				label := row.Name
				if row.Type == "directory" {
					label += "/"
				}
				button := sidebarButton(c.Key(row.Name), label).FillWidth().Radius(0).
					BorderWidth(0, 0, 1, 0).BorderColor(c.Theme().Border).
					Disabled(row.Type != "directory" && row.Type != "file")
				button.Children(func() {
					icon := fileIcon
					if row.Type == "directory" {
						icon = folderIcon
					}
					sidebarIcon(c, icon)
					ui.Text(c, row.Name).Grow(1).MinWidth(0).MaxLines(1).Ellipsis("…").Tooltip(label)
				})
				if button.Clicked() {
					a.showFile(a.focusID, filepath.Join(p.path, row.Name), row.Type == "directory")
				}
			}).Grow(1)
			return
		}
		if p.image != nil && p.status == "" {
			ui.Image(c, p.image).FillWidth().Grow(1).MinHeight(0).Fit(ui.Contain)
		} else if p.status == "" {
			switch {
			case p.markdown != nil:
				p.markdown.OnLink = func(dest string) { a.openPreviewLink(c, p.path, dest) }
				ui.Scroll(c.Key(p.offset)).TrackScroll(&p.position).Grow(1).MinHeight(0).FillWidth().Children(func() {
					markdown.View(c, p.body, p.markdown).FillWidth()
				})
			case p.code != nil:
				editor.View(c.Key(p.offset), p.code).Label(tr("代码预览")).Grow(1).MinHeight(0).FillWidth()
			default:
				ui.Scroll(c.Key(p.offset)).TrackScroll(&p.position).Grow(1).MinHeight(0).FillWidth().Children(func() {
					ui.Text(c, p.body).Selectable().FillWidth().Font("Consolas").FontSize(12)
				})
			}
			ui.Row(c).Gap(6).Children(func() {
				small(c, fmt.Sprintf(tr("第 %d 行起"), p.offset))
				if ghost(c, tr("首页")).Disabled(p.offset == 1).Clicked() {
					p.offset = 1
					a.loadFile(a.focusID, p)
				}
				if ghost(c, tr("下一页")).Disabled(p.eof || p.next <= p.offset).Clicked() {
					p.offset = p.next
					a.loadFile(a.focusID, p)
				}
			})
		}
	})
}

func (a *desktop) fileAction(id, path, action string) {
	if a.focusID != id {
		return
	}
	var stat workspacefiles.WorkspaceFileStat
	req := map[string]string{"workspaceFileScopeId": id, "path": path}
	a.call("workspaceFiles.stat", req, &stat, func(err error) {
		if a.focusID != id {
			return
		}
		if err != nil {
			a.status = err.Error()
			return
		}
		switch action {
		case "open":
			if err := mygo.Shell.OpenPath(stat.AbsolutePath); err != nil {
				a.status = err.Error()
			}
		case "reveal":
			mygo.Shell.ShowItemInFolder(stat.AbsolutePath)
		case "save":
			dst, err := mygo.Dialog.Save(mygo.SaveDialogOptions{Parent: a.win, Title: tr("另存交付物"), DefaultPath: filepath.Base(stat.AbsolutePath)})
			if err != nil {
				a.status = err.Error()
				return
			}
			if dst == "" {
				return
			}
			go func() {
				err := exportFile(stat.AbsolutePath, dst)
				a.win.Update(func() {
					if a.closed || a.focusID != id {
						return
					}
					if err != nil {
						a.status = err.Error()
					} else {
						a.status = tr("已保存 ") + dst
					}
				})
			}()
		}
	})
}

func exportFile(src, dst string) error {
	if samePath(src, dst) {
		return nil
	}
	in, err := os.Open(src)
	if err != nil {
		return err
	}
	defer func() { _ = in.Close() }()
	info, err := in.Stat()
	if err != nil {
		return err
	}
	if !info.Mode().IsRegular() {
		return errors.New(tr("交付物需要是普通文件"))
	}
	out, err := os.CreateTemp(filepath.Dir(dst), ".harness-export-*")
	if err != nil {
		return err
	}
	defer func() { _ = os.Remove(out.Name()) }()
	_, copyErr := io.Copy(out, in)
	closeErr := out.Close()
	if err := errors.Join(copyErr, closeErr); err != nil {
		return err
	}
	return os.Rename(out.Name(), dst)
}

// Limit image cache entries to one bounded preview per visible session.
func imageConfig(data []byte) (bool, string, error) {
	cfg, format, err := image.DecodeConfig(bytes.NewReader(data))
	return cfg.Width > 0 && cfg.Height > 0 && int64(cfg.Width)*int64(cfg.Height) <= 16_000_000, format, err
}
