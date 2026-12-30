package main

import (
	"bytes"
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"image"
	_ "image/gif"
	_ "image/jpeg"
	_ "image/png"
	"io"
	"net"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/egoist/mygo"
	"github.com/egoist/mygo/ui"
	"go-harness/core/attachment"
	sessioncontroller "go-harness/host/typert/controllers/session-controller"
	"go-harness/tui/client"
)

type draftAttachment struct {
	Path  string     `json:"path"`
	Name  string     `json:"name"`
	Temp  bool       `json:"temp,omitempty"`
	Thumb *ui.Bitmap `json:"-"`
}

var uploadHTTP = &http.Client{
	Timeout:       3 * time.Minute,
	Transport:     &http.Transport{DisableKeepAlives: true},
	CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse },
}

func (a *desktop) addFiles(id string, paths []string) {
	if len(paths) == 0 || a.sending[id] {
		return
	}
	for _, path := range paths {
		if len(a.attachments[id]) >= attachment.DefaultMaxImagesPerMessage {
			a.status = tr("每条消息最多添加 20 个附件")
			break
		}
		if slices.ContainsFunc(a.attachments[id], func(item draftAttachment) bool { return samePath(item.Path, path) }) {
			continue
		}
		if info, err := os.Stat(path); err != nil || !info.Mode().IsRegular() {
			a.status = tr("无法添加 ") + filepath.Base(path) + tr("，请选择可用的普通文件")
			continue
		}
		a.attachments[id] = append(a.attachments[id], draftAttachment{Path: path, Name: filepath.Base(path)})
		if imageMedia(path) != "" {
			a.loadThumbnail(id, path, nil)
		}
	}
}

func (a *desktop) pickAttachments(id string) {
	paths, err := mygo.Dialog.Open(mygo.OpenDialogOptions{
		Parent: a.win, Title: tr("添加附件"), DefaultPath: a.focusPath, Multiple: true,
	})
	if err != nil {
		a.status = err.Error()
		return
	}
	a.addFiles(id, paths)
}

// Only consume a file-list paste when the whole selection is images.
// Keep normal text and bitmap paste precedence.
func clipboardImages(paths []string) bool {
	for _, path := range paths {
		if !filepath.IsAbs(path) || imageMedia(path) == "" {
			return false
		}
	}
	return len(paths) > 0
}

func (a *desktop) pasteImage(id, text string) bool {
	if text != "" || a.focusID != id || a.sending[id] {
		return false
	}
	data := mygo.Clipboard.ReadImage()
	if len(data) == 0 {
		paths, err := mygo.Clipboard.ReadFiles()
		if err != nil || !clipboardImages(paths) {
			return false
		}
		a.addFiles(id, paths)
		a.win.Invalidate()
		return true
	}
	if len(data) > attachment.DefaultMaxImageBytes || len(a.attachments[id]) >= attachment.DefaultMaxImagesPerMessage {
		a.status = tr("截图或附件数量超过限制")
		a.win.Invalidate()
		return true
	}
	path, err := writeScreenshot(filepath.Join(filepath.Dir(a.statePath), "desktop-drafts"), data)
	if err != nil {
		a.status = tr("保存截图草稿失败：") + err.Error()
		a.win.Invalidate()
		return true
	}
	a.attachments[id] = append(a.attachments[id], draftAttachment{Path: path, Name: fmt.Sprintf(tr("截图-%d.png"), len(a.attachments[id])+1), Temp: true})
	a.loadThumbnail(id, path, data)
	a.win.Invalidate()
	return true
}

func writeScreenshot(dir string, data []byte) (string, error) {
	if err := os.MkdirAll(dir, 0700); err != nil {
		return "", err
	}
	f, err := os.CreateTemp(dir, "screenshot-*.png")
	if err != nil {
		return "", err
	}
	_, writeErr := f.Write(data)
	if err := errors.Join(writeErr, f.Close()); err != nil {
		_ = os.Remove(f.Name())
		return "", err
	}
	return f.Name(), nil
}

func (a *desktop) discardAttachment(item draftAttachment) {
	dir := filepath.Join(filepath.Dir(a.statePath), "desktop-drafts")
	if item.Temp && samePath(filepath.Dir(item.Path), dir) && strings.HasPrefix(filepath.Base(item.Path), "screenshot-") {
		_ = os.Remove(item.Path)
	}
}

func (a *desktop) loadThumbnail(id, path string, data []byte) {
	go func() {
		if data == nil {
			var err error
			data, err = readDraftImage(path)
			if err != nil {
				return
			}
		}
		thumb := draftImageBitmap(data, 180)
		a.win.Update(func() {
			if a.closed {
				return
			}
			items := a.attachments[id]
			if i := slices.IndexFunc(items, func(item draftAttachment) bool { return item.Path == path }); i >= 0 {
				items[i].Thumb = thumb
			}
		})
	}()
}

type draftImagePreview struct {
	open   bool
	name   string
	bitmap *ui.Bitmap
	err    string
}

func (item draftAttachment) tooltip(root string) string {
	if item.Temp || item.Path == "" {
		return item.Name
	}
	if rel, err := filepath.Rel(root, item.Path); err == nil && filepath.IsLocal(rel) {
		return rel
	}
	return item.Path
}

func (a *desktop) attachmentCards(c *ui.Context, id string) {
	items := a.attachments[id]
	if len(items) == 0 {
		return
	}
	remove := -1
	ui.ScrollHorizontal(c).FillWidth().Height(95).Children(func() {
		ui.Row(c).Gap(8).Padding(0, 0, 5).Children(func() {
			for i, item := range items {
				key := c.Key(item.Path)
				hint := item.tooltip(a.focusPath)
				ui.Box(key).Size(90, 90).Shrink(0).Radius(12).Clip().Background(c.Theme().Surface).Children(func() {
					if imageMedia(item.Name) != "" {
						button := ui.ButtonBase(c).Fill().Radius(12).KeepFocus().
							Label(tr("预览 ") + item.Name).Tooltip(hint).AlignItems(ui.Center).Justify(ui.Center)
						if button.Hovered() {
							button.Background(c.Theme().SurfaceHover)
						}
						button.Children(func() {
							if item.Thumb != nil {
								ui.Image(c, item.Thumb).Size(86, 82).Fit(ui.Contain)
							} else {
								ui.Icon(c, fileIcon).Size(22, 22).TextColor(c.Theme().TextMuted)
							}
						})
						if button.Clicked() {
							a.openAttachmentPreview(item)
						}
					} else {
						ext := strings.ToUpper(strings.TrimPrefix(filepath.Ext(item.Name), "."))
						if ext == "" {
							ext = tr("文件")
						}
						ui.Column(c).Fill().Padding(9, 8).Justify(ui.SpaceBetween).Tooltip(hint).Children(func() {
							ui.Text(c, ellipsis(ext, 7)).FontSize(11).TextColor(c.Theme().TextMuted)
							ui.Text(c, item.Name).FontSize(12).SingleLine()
						})
					}
					button := ui.ButtonBase(c).Label(tr("移除 ")+item.Name).Tooltip(tr("移除 ")+hint).
						Absolute().Top(4).Right(4).Size(20, 20).Radius(10).KeepFocus().
						AlignItems(ui.Center).Justify(ui.Center).Background(c.Theme().Surface).
						TextColor(c.Theme().Text).Disabled(a.sending[id])
					if button.Hovered() {
						button.Background(c.Theme().SurfaceHover)
					}
					button.Children(func() { ui.Icon(c, closeIcon).Size(13, 13) })
					if button.Clicked() {
						remove = i
					}
				})
			}
		})
	})
	if remove >= 0 {
		item := items[remove]
		delete(a.uploadReceipts[id], item.Path)
		a.discardAttachment(item)
		a.attachments[id] = slices.Delete(items, remove, remove+1)
	}
}

func (a *desktop) openAttachmentPreview(item draftAttachment) {
	p := &draftImagePreview{open: true, name: item.Name}
	a.attachmentPreview = p
	go func() {
		data, err := readDraftImage(item.Path)
		var bitmap *ui.Bitmap
		if err == nil {
			bitmap = draftImageBitmap(data, 1600)
			if bitmap == nil {
				err = errors.New(tr("无法解码图片或图片尺寸超过预览限制"))
			}
		}
		a.win.Update(func() {
			if a.closed || a.attachmentPreview != p || !p.open {
				return
			}
			p.bitmap = bitmap
			if err != nil {
				p.err = err.Error()
			}
		})
	}()
}

func (a *desktop) renderAttachmentPreview(c *ui.Context) {
	p := a.attachmentPreview
	if p == nil {
		return
	}
	width, height := c.Size()
	ui.Modal(c, &p.open, func() {
		ui.Column(c).Size(min(860, width-52), min(640, height-56)).Gap(8).Children(func() {
			ui.Row(c).FillWidth().AlignItems(ui.Center).Gap(8).Children(func() {
				ui.Text(c, p.name).FontSize(15).FontWeight(600).SingleLine().Grow(1).MinWidth(0)
				if desktopIconButton(c, closeIcon, tr("关闭图片预览"), 28, 28).Tooltip("").Clicked() {
					p.open = false
				}
			})
			ui.Box(c).FillWidth().Grow(1).MinHeight(0).Radius(9).Background(c.Theme().Surface).
				AlignItems(ui.Center).Justify(ui.Center).Children(func() {
				switch {
				case p.err != "":
					small(c, p.err)
				case p.bitmap != nil:
					ui.Image(c, p.bitmap).Label(tr("图片预览 ") + p.name).Fill().Fit(ui.Contain)
				default:
					small(c, tr("正在加载图片…"))
				}
			})
		})
	})
	if !p.open {
		a.attachmentPreview = nil
	}
}

func imageMedia(path string) string {
	switch strings.ToLower(filepath.Ext(path)) {
	case ".png":
		return "image/png"
	case ".jpg", ".jpeg":
		return "image/jpeg"
	case ".webp":
		return "image/webp"
	case ".gif":
		return "image/gif"
	}
	return ""
}

func readDraftImage(path string) ([]byte, error) {
	f, err := os.Open(path)
	if err != nil {
		return nil, err
	}
	defer func() { _ = f.Close() }()
	info, err := f.Stat()
	if err != nil {
		return nil, err
	}
	if !info.Mode().IsRegular() {
		return nil, errors.New(tr("需要普通文件"))
	}
	data, err := io.ReadAll(io.LimitReader(f, attachment.DefaultMaxImageBytes+1))
	if len(data) > attachment.DefaultMaxImageBytes {
		return nil, errors.New(tr("图片超过 Harness 大小限制"))
	}
	return data, err
}

// Decode and resize off the GUI thread for thumbnails and the open preview.
func draftImageBitmap(data []byte, maxSide int) *ui.Bitmap {
	cfg, _, err := image.DecodeConfig(bytes.NewReader(data))
	if err != nil || cfg.Width <= 0 || cfg.Height <= 0 || int64(cfg.Width)*int64(cfg.Height) > 16_000_000 {
		return nil
	}
	img, _, err := image.Decode(bytes.NewReader(data))
	if err != nil {
		return nil
	}
	longSide := max(cfg.Width, cfg.Height)
	if longSide <= maxSide {
		return ui.NewBitmap(img)
	}
	w, h := max(1, cfg.Width*maxSide/longSide), max(1, cfg.Height*maxSide/longSide)
	out := image.NewRGBA(image.Rect(0, 0, w, h))
	bounds := img.Bounds()
	for y := range h {
		for x := range w {
			out.Set(x, y, img.At(bounds.Min.X+x*cfg.Width/w, bounds.Min.Y+y*cfg.Height/h))
		}
	}
	return ui.NewBitmap(out)
}

func preparePrompt(ctx context.Context, port int, id, text string, items []draftAttachment, receipts map[string]string) ([]client.PromptPart, error) {
	parts := make([]client.PromptPart, 0, len(items)+1)
	if text != "" {
		parts = append(parts, client.PromptPart{Type: "text", Text: text})
	}
	var imageBytes int
	for _, item := range items {
		media := imageMedia(item.Name)
		if media != "" {
			data, err := readDraftImage(item.Path)
			if err != nil {
				return nil, fmt.Errorf("%s: %w", item.Name, err)
			}
			imageBytes += len(data)
			if imageBytes > attachment.DefaultMaxMessageImageBytes {
				return nil, errors.New(tr("图片总大小超过 Harness 限制"))
			}
			parts = append(parts, client.PromptPart{Type: "image", MediaType: media, Data: base64.StdEncoding.EncodeToString(data)})
			continue
		}
		receipt := receipts[item.Path]
		if receipt == "" {
			var err error
			receipt, err = uploadDraftFile(ctx, port, id, item)
			if err != nil {
				return nil, fmt.Errorf("%s: %w", item.Name, err)
			}
			receipts[item.Path] = receipt
		}
		parts = append(parts, client.PromptPart{Type: "file", ReceiptID: receipt})
	}
	return parts, nil
}

func uploadDraftFile(ctx context.Context, port int, id string, item draftAttachment) (string, error) {
	if port <= 0 {
		return "", errors.New(tr("本机文件上传服务未启动"))
	}
	f, err := os.Open(item.Path)
	if err != nil {
		return "", err
	}
	defer func() { _ = f.Close() }()
	info, err := f.Stat()
	if err != nil {
		return "", err
	}
	if !info.Mode().IsRegular() {
		return "", errors.New(tr("需要普通文件"))
	}
	u := url.URL{Scheme: "http", Host: net.JoinHostPort("127.0.0.1", strconv.Itoa(port)), Path: sessioncontroller.FileUploadPath}
	u.RawQuery = url.Values{"sessionId": {id}, "name": {item.Name}}.Encode()
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, u.String(), f)
	if err != nil {
		return "", err
	}
	req.Header.Set("Content-Type", "application/octet-stream")
	resp, err := uploadHTTP.Do(req)
	if err != nil {
		return "", err
	}
	defer func() { _ = resp.Body.Close() }()
	if resp.StatusCode != http.StatusOK {
		return "", fmt.Errorf(tr("文件上传服务返回 %s"), resp.Status)
	}
	var result struct {
		OK    bool
		Value struct{ ReceiptID string }
		Error struct{ Message string }
	}
	if err := json.NewDecoder(io.LimitReader(resp.Body, 64<<10)).Decode(&result); err != nil {
		return "", err
	}
	if !result.OK || result.Value.ReceiptID == "" {
		if result.Error.Message == "" {
			result.Error.Message = tr("附件回执为空")
		}
		return "", errors.New(result.Error.Message)
	}
	return result.Value.ReceiptID, nil
}
