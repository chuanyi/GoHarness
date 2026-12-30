package fs

import (
	"bytes"
	"context"
	"encoding/json"
	"image"
	"image/png"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"gocordis/cordis"

	"go-harness/core/attachment"
	"go-harness/core/tools"
	"go-harness/llm/llm"
)

// fakeSaver records commits; it reports a downscale for wide images.
type fakeSaver struct{ saved []attachment.SaveImageInput }

func (f *fakeSaver) ImageLimits() attachment.ImageLimits { return attachment.DefaultImageLimits() }
func (f *fakeSaver) SaveImage(_ context.Context, in attachment.SaveImageInput) (attachment.ImageAttachmentRef, error) {
	f.saved = append(f.saved, in)
	cfg, _, err := image.DecodeConfig(bytes.NewReader(in.Data))
	if err != nil {
		return attachment.ImageAttachmentRef{}, attachment.NewAttachmentError(attachment.CodeInvalidImage, "bad", err)
	}
	ref := attachment.ImageAttachmentRef{AttachmentID: "abc123", MediaType: in.MediaType, Bytes: len(in.Data), Width: cfg.Width, Height: cfg.Height, Name: in.Name}
	if cfg.Width > 100 {
		ref.OriginalDimensions = &struct {
			Width  int `json:"width"`
			Height int `json:"height"`
		}{cfg.Width, cfg.Height}
		ref.Width, ref.Height = cfg.Width/2, cfg.Height/2
	}
	return ref, nil
}

func imageRuntime(t *testing.T, root string, modalities []string, saver *fakeSaver) *tools.ToolRuntime {
	t.Helper()
	rt := tools.NewRuntime(cordis.New())
	l := NewLocal(root)
	hooks := imageRouteHooks{
		images: func() attachment.ImageSaver {
			if saver == nil {
				return nil
			}
			return saver
		},
		route: func(string) (string, string, bool) { return "p", "m1", true },
		modelInfo: func(context.Context, string, string) (llm.ResolvedModelInfo, error) {
			return llm.ResolvedModelInfo{ModelInfo: llm.ModelInfo{Provider: "p", ID: "m1", Name: "m1", InputModalities: modalities}}, nil
		},
	}
	if _, err := rt.Register(readImageTool(l, fileToolHooks{emitObserved: func(FsTarget, FsObservation, string) {}}, hooks)); err != nil {
		t.Fatal(err)
	}
	return rt
}

func writePNG(t *testing.T, path string, w, h int) {
	t.Helper()
	var buf bytes.Buffer
	if err := png.Encode(&buf, image.NewNRGBA(image.Rect(0, 0, w, h))); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, buf.Bytes(), 0o644); err != nil {
		t.Fatal(err)
	}
}

func TestReadImageReturnsEnvelopeAndImageBlock(t *testing.T) {
	root := t.TempDir()
	writePNG(t, filepath.Join(root, "shot.png"), 200, 50)
	saver := &fakeSaver{}
	rt := imageRuntime(t, root, []string{"text", "image"}, saver)
	res := exec(t, rt, "read_image", `{"file_path":"shot.png"}`)
	if res.IsError {
		t.Fatalf("read_image: %+v", res)
	}
	want := "<path>shot.png</path>\n<type>image</type>\n<content>\nimage/png image, 100x25 px, " +
		itoa(len(saver.saved[0].Data)) + " bytes (downscaled from 200x50 px; multiply coordinates by 2.00 to locate features in the original file)\n</content>"
	if res.Content[0].Text != want {
		t.Fatalf("envelope:\n%q\nwant\n%q", res.Content[0].Text, want)
	}
	img := res.Content[1]
	if img.Type != llm.BlockImage || img.AttachmentID != "abc123" || img.OriginalDimensions == nil || img.OriginalDimensions.Width != 200 {
		t.Fatalf("image block = %+v", img)
	}
	raw, _ := json.Marshal(img)
	if !strings.Contains(string(raw), `"attachment":{"attachmentId":"abc123"`) || !strings.Contains(string(raw), `"originalDimensions":{"width":200,"height":50}`) {
		t.Fatalf("image wire = %s", raw)
	}
	if got := metaJSON(t, res.Meta); got != `{"path":"shot.png"}` {
		t.Fatalf("meta = %s", got)
	}
	if saver.saved[0].Name != "shot.png" || saver.saved[0].MediaType != attachment.MimePNG {
		t.Fatalf("saved = %+v", saver.saved[0])
	}
}

func TestReadImageSniffsExtensionlessFile(t *testing.T) {
	root := t.TempDir()
	writePNG(t, filepath.Join(root, "blob"), 10, 10)
	saver := &fakeSaver{}
	rt := imageRuntime(t, root, []string{"image"}, saver)
	if res := exec(t, rt, "read_image", `{"file_path":"blob"}`); res.IsError || saver.saved[0].MediaType != attachment.MimePNG {
		t.Fatalf("extension-less read: %+v", res)
	}
	if err := os.WriteFile(filepath.Join(root, "notes"), []byte("plain text"), 0o644); err != nil {
		t.Fatal(err)
	}
	if res := exec(t, rt, "read_image", `{"file_path":"notes"}`); !res.IsError || !strings.Contains(res.Error, "not a supported image format") {
		t.Fatalf("text file: %+v", res)
	}
}

// Every pre-read gate refuses before any attachment write.
func TestReadImageGatesRefuseBeforeWriting(t *testing.T) {
	root := t.TempDir()
	writePNG(t, filepath.Join(root, "a.png"), 10, 10)
	saver := &fakeSaver{}
	cases := []struct {
		name, args, want string
		rt               *tools.ToolRuntime
	}{
		{"text-only route", `{"file_path":"a.png"}`, `model "m1" does not declare image input`, imageRuntime(t, root, []string{"text"}, saver)},
		{"unknown modalities", `{"file_path":"a.png"}`, `does not declare image input`, imageRuntime(t, root, nil, saver)},
		{"bad extension", `{"file_path":"a.bmp"}`, "the .bmp extension does not declare a supported image format", imageRuntime(t, root, []string{"image"}, saver)},
		{"no store", `{"file_path":"a.png"}`, "no attachment service is mounted", imageRuntime(t, root, []string{"image"}, nil)},
		{"missing file", `{"file_path":"gone.png"}`, CodeFsNotFound, imageRuntime(t, root, []string{"image"}, saver)},
	}
	for _, c := range cases {
		res := exec(t, c.rt, "read_image", c.args)
		if !res.IsError || !strings.Contains(res.Error, c.want) {
			t.Errorf("%s: %+v, want error containing %q", c.name, res, c.want)
		}
	}
	if len(saver.saved) != 0 {
		t.Fatalf("a refused call wrote %d attachments", len(saver.saved))
	}
}

func itoa(n int) string { b, _ := json.Marshal(n); return string(b) }
