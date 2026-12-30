package attachmentlocal

import (
	"bytes"
	"context"
	"encoding/binary"
	"image"
	"image/color"
	"image/jpeg"
	"image/png"
	"testing"

	"go-harness/core/attachment"
)

func pngBytes(t *testing.T, w, h int, alpha bool) []byte {
	t.Helper()
	img := image.NewNRGBA(image.Rect(0, 0, w, h))
	for y := 0; y < h; y++ {
		for x := 0; x < w; x++ {
			a := uint8(255)
			if alpha && x == 0 {
				a = 10
			}
			img.SetNRGBA(x, y, color.NRGBA{uint8(x), uint8(y), 99, a})
		}
	}
	var buf bytes.Buffer
	if err := png.Encode(&buf, img); err != nil {
		t.Fatal(err)
	}
	return buf.Bytes()
}

func jpegBytes(t *testing.T, w, h int) []byte {
	t.Helper()
	img := image.NewRGBA(image.Rect(0, 0, w, h))
	for y := 0; y < h; y++ {
		for x := 0; x < w; x++ {
			img.Set(x, y, color.RGBA{uint8(x), uint8(y), 50, 255})
		}
	}
	var buf bytes.Buffer
	if err := jpeg.Encode(&buf, img, &jpeg.Options{Quality: 90}); err != nil {
		t.Fatal(err)
	}
	return buf.Bytes()
}

// withOrientation splices an APP1 EXIF segment carrying orientation o
// right after the JPEG SOI marker.
func withOrientation(src []byte, o uint16) []byte {
	tiff := []byte("II*\x00\x08\x00\x00\x00")
	ifd := make([]byte, 2+12+4)
	binary.LittleEndian.PutUint16(ifd[0:], 1)
	binary.LittleEndian.PutUint16(ifd[2:], 0x0112)
	binary.LittleEndian.PutUint16(ifd[4:], 3) // SHORT
	binary.LittleEndian.PutUint32(ifd[6:], 1)
	binary.LittleEndian.PutUint16(ifd[10:], o)
	payload := append(append([]byte("Exif\x00\x00"), tiff...), ifd...)
	seg := []byte{0xFF, 0xE1, 0, 0}
	binary.BigEndian.PutUint16(seg[2:], uint16(len(payload)+2))
	out := append([]byte{}, src[:2]...)
	out = append(out, seg...)
	out = append(out, payload...)
	return append(out, src[2:]...)
}

func newStore(t *testing.T) *LocalStore {
	t.Helper()
	s, err := NewForTest(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	return s
}

func TestSaveImagePassesCleanImageThrough(t *testing.T) {
	s := newStore(t)
	src := pngBytes(t, 40, 30, false)
	ref, err := s.SaveImage(context.Background(), attachment.SaveImageInput{Data: src, MediaType: attachment.MimePNG, Name: "a.png"})
	if err != nil {
		t.Fatal(err)
	}
	if ref.Width != 40 || ref.Height != 30 || ref.Bytes != len(src) || ref.OriginalDimensions != nil || ref.Name != "a.png" {
		t.Fatalf("ref = %+v", ref)
	}
	got, mime, err := s.ReadBytes(context.Background(), attachment.AttachmentRef{Kind: attachment.KindImage, ID: ref.AttachmentID})
	if err != nil || mime != attachment.MimePNG || !bytes.Equal(got, src) {
		t.Fatalf("stored bytes differ (mime %s, err %v)", mime, err)
	}
}

func TestSaveImageDownscalesToPixelBudget(t *testing.T) {
	s := newStore(t)
	src := jpegBytes(t, 4096, 2048) // 8.4MP > 2048² budget
	ref, err := s.SaveImage(context.Background(), attachment.SaveImageInput{Data: src, MediaType: attachment.MimeJPEG})
	if err != nil {
		t.Fatal(err)
	}
	if ref.Width*ref.Height > defaultNormalizedMaxPixels || ref.Width != 2896 || ref.Height != 1448 {
		t.Fatalf("normalized to %dx%d", ref.Width, ref.Height)
	}
	if ref.OriginalDimensions == nil || ref.OriginalDimensions.Width != 4096 || ref.OriginalDimensions.Height != 2048 {
		t.Fatalf("originalDimensions = %+v", ref.OriginalDimensions)
	}
	if ref.MediaType != attachment.MimeJPEG {
		t.Fatalf("media type %s", ref.MediaType)
	}
}

func TestSaveImageAppliesExifOrientation(t *testing.T) {
	s := newStore(t)
	src := withOrientation(jpegBytes(t, 60, 20), 6) // rotate 90° CW: 20x60 displayed
	ref, err := s.SaveImage(context.Background(), attachment.SaveImageInput{Data: src, MediaType: attachment.MimeJPEG})
	if err != nil {
		t.Fatal(err)
	}
	if ref.Width != 20 || ref.Height != 60 || ref.OriginalDimensions != nil {
		t.Fatalf("oriented ref = %+v", ref)
	}
	raw, _, _ := s.ReadBytes(context.Background(), attachment.AttachmentRef{Kind: attachment.KindImage, ID: ref.AttachmentID})
	if bytes.Contains(raw, []byte("Exif\x00\x00")) {
		t.Fatal("EXIF metadata survived normalization")
	}
}

func TestSaveImageKeepsTransparencyAsPNG(t *testing.T) {
	s := newStore(t)
	src := pngBytes(t, 3000, 2000, true) // over budget, has alpha
	ref, err := s.SaveImage(context.Background(), attachment.SaveImageInput{Data: src, MediaType: attachment.MimePNG})
	if err != nil {
		t.Fatal(err)
	}
	if ref.MediaType != attachment.MimePNG || ref.OriginalDimensions == nil {
		t.Fatalf("ref = %+v", ref)
	}
}

func TestSaveImageRefusals(t *testing.T) {
	s := newStore(t)
	cases := []struct {
		name string
		in   attachment.SaveImageInput
		code string
	}{
		{"type mismatch", attachment.SaveImageInput{Data: pngBytes(t, 4, 4, false), MediaType: attachment.MimeJPEG}, attachment.CodeImageTypeMismatch},
		{"garbage", attachment.SaveImageInput{Data: []byte("not an image"), MediaType: attachment.MimePNG}, attachment.CodeInvalidImage},
		{"too wide", attachment.SaveImageInput{Data: pngBytes(t, 8193, 1, false), MediaType: attachment.MimePNG}, attachment.CodeImageDimensionTooLarge},
	}
	for _, c := range cases {
		_, err := s.SaveImage(context.Background(), c.in)
		if got := attachment.AttachmentErrorCode(err); got != c.code {
			t.Errorf("%s: code = %q (%v), want %s", c.name, got, err, c.code)
		}
	}
}

func TestBudgetDimensionsMatchesDsh(t *testing.T) {
	// dsh requestImageDimensions(4096, 2048, 2048*2048) = 2896x1448.
	if w, h := budgetDimensions(4096, 2048, 2048*2048); w != 2896 || h != 1448 {
		t.Fatalf("got %dx%d", w, h)
	}
	if w, h := budgetDimensions(100, 50, 2048*2048); w != 100 || h != 50 {
		t.Fatalf("under budget changed: %dx%d", w, h)
	}
}
